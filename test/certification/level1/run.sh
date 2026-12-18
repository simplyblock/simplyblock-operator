#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Runs the Level 1 certification suite (openshift-tests run openshift/csi) inside
# the cluster KUBECONFIG points at, as a Pod running the `tests` image of that
# cluster's own release payload, so the test binary always matches the
# OpenShift version under test.
#
# It runs in the cluster rather than in a local container because
# openshift-tests only runs on the cluster's architecture: it extracts further
# test binaries from the release payload and refuses ones of another
# architecture, and an amd64 binary emulated on an ARM64 workstation crashes.
# A Pod works the same from a laptop and from a CI runner, and needs only oc.
#
# Three profiles, one per manifest (see manifest.yaml for why main and
# block-multinode are two):
#   main              every test pattern, manifest.yaml
#   block-multinode   ReadWriteMany and ReadOnlyMany, block patterns only,
#                     manifest-block-multinode.yaml
#   performance       the provisioning and deletion performance tests,
#                     manifest-performance.yaml, against a copy of the class
#                     with Immediate binding, which those tests require; the
#                     copy is removed on exit
#
# For the length of a run the script keeps a namespace with a ServiceAccount
# bound to cluster-admin, which openshift-tests needs; both are removed on exit,
# including on an interrupt. The one exception is a run whose results could not
# be copied: the binding goes, and the namespace stays with the test pod and its
# results until someone deletes it. Results land in
# $RESULTS_DIR/level1-<profile>-<UTC time>/: the rendered manifests,
# run-info.txt, the full log, the JUnit files under junit/, the monitor output,
# and the suite's exit code.
#
# Usage:
#   KUBECONFIG=/abs/path ./run.sh [main|block-multinode|performance] [-- <openshift-tests args>]
#   for example, ./run.sh main -- --dry-run
#
# Environment:
#   KUBECONFIG       required; a cluster-admin kubeconfig
#   STORAGE_CLASS    the StorageClass under test (default: the one class whose
#                    provisioner is csi.simplyblock.io)
#   SNAPSHOT_CLASS   its VolumeSnapshotClass (default: the one class whose driver
#                    is csi.simplyblock.io)
#   GROUP_SNAPSHOT   auto, on, or off: whether volume group snapshots are tested
#                    (default auto: on when the cluster serves
#                    groupsnapshot.storage.k8s.io/v1)
#   GROUP_SNAPSHOT_CLASS
#                    the VolumeGroupSnapshotClass to test with (default: the one
#                    class whose driver is csi.simplyblock.io, or one the suite
#                    generates for the driver when there is none)
#   TESTS_IMAGE      override the tests image (default: oc adm release info --image-for=tests)
#   RESULTS_DIR      where run directories go (default: results/ next to this script)
#   LUN_STRESS_PODS  lower the LUN stress test's pod count (ocp-manifest.yaml) for
#                    a rehearsal on a cluster that cannot hold the full count; a
#                    run with it set is recorded as such and is not a submission
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NAMESPACE="simplyblock-cert-level1"
BINDING="simplyblock-cert-level1"
POLL_SECONDS=30

PROFILE="${1:-main}"
shift || true
if [[ "${1:-}" == "--" ]]; then
  shift
fi
EXTRA_ARGS=("$@")

case "$PROFILE" in
  main)
    MANIFEST="$SCRIPT_DIR/manifest.yaml"
    RUN_FILTER=""
    LEAVE_OUT=""
    ;;
  block-multinode)
    MANIFEST="$SCRIPT_DIR/manifest-block-multinode.yaml"
    RUN_FILTER='--run=\(block volmode\)'
    # A block pattern whose test also claims a filesystem volume, which this
    # profile asks for ReadWriteMany like every claim. simplyblock serves that
    # only from a pNFS class, so the claim is refused by design; the main
    # profile runs the same test with ReadWriteOnce.
    LEAVE_OUT='should access to two volumes with different volume mode'
    LEAVE_OUT_WHY='claims a ReadWriteMany filesystem volume, served only by a pNFS class; runs in the main profile'
    ;;
  performance)
    MANIFEST="$SCRIPT_DIR/manifest-performance.yaml"
    RUN_FILTER='--run=-performance '
    LEAVE_OUT=""
    ;;
  *)
    echo "unknown profile '$PROFILE'; use main, block-multinode, or performance" >&2
    exit 2
    ;;
esac

if [[ -z "${KUBECONFIG:-}" || ! -r "$KUBECONFIG" ]]; then
  echo "KUBECONFIG must name a readable kubeconfig" >&2
  exit 2
fi
command -v oc >/dev/null || { echo "oc is not on PATH" >&2; exit 2; }

# shellcheck source=../lib/classes.sh
source "$SCRIPT_DIR/../lib/classes.sh"
# shellcheck source=../lib/environment.sh
source "$SCRIPT_DIR/../lib/environment.sh"
# shellcheck source=../lib/namespace.sh
source "$SCRIPT_DIR/../lib/namespace.sh"
# shellcheck source=../lib/results.sh
source "$SCRIPT_DIR/../lib/results.sh"
if [[ -z "${STORAGE_CLASS:-}" ]]; then
  STORAGE_CLASS="$(find_class storageclass provisioner)" || {
    echo "set STORAGE_CLASS" >&2
    exit 2
  }
fi
if [[ -z "${SNAPSHOT_CLASS:-}" ]]; then
  SNAPSHOT_CLASS="$(find_class volumesnapshotclass driver)" || {
    echo "set SNAPSHOT_CLASS" >&2
    exit 2
  }
fi

# Volume group snapshots are tested where the API is generally available, which
# is also where the suite can be told which class to use: before Kubernetes 1.35
# its manifest has no GroupSnapshotClass section, and it ignores one it does not
# know. A class of the driver's own is used when there is one; otherwise the
# suite generates one for the driver (FromName).
case "${GROUP_SNAPSHOT:-auto}" in
  auto)
    if oc api-versions | grep -qx 'groupsnapshot.storage.k8s.io/v1'; then
      GROUP_SNAPSHOT=true GROUP_SNAPSHOT_WHY="the cluster serves groupsnapshot.storage.k8s.io/v1"
    else
      GROUP_SNAPSHOT=false GROUP_SNAPSHOT_WHY="the cluster does not serve groupsnapshot.storage.k8s.io/v1"
    fi
    ;;
  on | true) GROUP_SNAPSHOT=true GROUP_SNAPSHOT_WHY="GROUP_SNAPSHOT=on" ;;
  off | false) GROUP_SNAPSHOT=false GROUP_SNAPSHOT_WHY="GROUP_SNAPSHOT=off" ;;
  *)
    echo "GROUP_SNAPSHOT must be auto, on, or off" >&2
    exit 2
    ;;
esac
GROUP_SNAPSHOT_CLASS_SOURCE="FromName: false"
if [[ "$GROUP_SNAPSHOT" == true ]]; then
  if [[ -z "${GROUP_SNAPSHOT_CLASS:-}" ]]; then
    candidates="$(oc get volumegroupsnapshotclass \
      -o jsonpath="{range .items[?(@.driver==\"$DRIVER\")]}{.metadata.name}{\"\\n\"}{end}" | grep -v '^e2e-' || true)"
    case "$(grep -c . <<<"$candidates" || true)" in
      0) GROUP_SNAPSHOT_CLASS="" ;;
      1) GROUP_SNAPSHOT_CLASS="$candidates" ;;
      *)
        echo "several volumegroupsnapshotclass objects use $DRIVER; set GROUP_SNAPSHOT_CLASS:" >&2
        echo "$candidates" | sed 's/^/  /' >&2
        exit 2
        ;;
    esac
  fi
  if [[ -n "$GROUP_SNAPSHOT_CLASS" ]]; then
    GROUP_SNAPSHOT_CLASS_SOURCE="FromExistingClassName: $GROUP_SNAPSHOT_CLASS"
  else
    GROUP_SNAPSHOT_CLASS_SOURCE="FromName: true"
  fi
fi

# What is under test has to exist before an hour of tests finds out it does not.
oc get storageclass "$STORAGE_CLASS" >/dev/null
oc get volumesnapshotclass "$SNAPSHOT_CLASS" >/dev/null
if [[ -n "${GROUP_SNAPSHOT_CLASS:-}" ]]; then
  oc get volumegroupsnapshotclass "$GROUP_SNAPSHOT_CLASS" >/dev/null
fi
# A manifest that declares volume limits fails the suite's check that every
# CSINode carries one, so a worker reporting none stops the run here.
if grep -q '^    volumeLimits: true' "$MANIFEST"; then
  unlimited="$(oc get csinodes -o json | python3 -I -c '
import json, sys
for node in json.load(sys.stdin)["items"]:
    for d in node["spec"].get("drivers") or []:
        if d["name"] == "csi.simplyblock.io" and not (d.get("allocatable") or {}).get("count"):
            print(node["metadata"]["name"])')"
  if [[ -n "$unlimited" ]]; then
    echo "the manifest declares volumeLimits, and these workers report no volume limit for" >&2
    echo "csi.simplyblock.io: $unlimited. Set the SimplyblockDriver's maxAttachedVolumesPerWorker." >&2
    exit 2
  fi
fi
# One run at a time: the LUN stress test expects nothing else beside it.
claim_run_namespace "$NAMESPACE" || exit 2

# The performance tests refuse a WaitForFirstConsumer class, so that profile
# runs against a copy of the class under test with Immediate binding, created
# once the run's cleanup is in place.
CLASS_UNDER_TEST="$STORAGE_CLASS"
IMMEDIATE_CLASS=""
if [[ "$PROFILE" == performance ]]; then
  IMMEDIATE_CLASS="${STORAGE_CLASS:0:243}-immediate"
  STORAGE_CLASS="$IMMEDIATE_CLASS"
fi

TESTS_IMAGE="${TESTS_IMAGE:-$(oc adm release info --image-for=tests)}"

# Red Hat's procedure runs registry.redhat.io/openshift<major>/
# ose-tests-rhel9:v<minor> and asks for its identity. Its tag follows the newest
# z-stream, so whether it is the image this run uses is recorded now, with the
# cluster's own pull secret, rather than looked up when the results are packaged.
redhat_tests_image() {
  local minor ref secret digest
  minor="$(oc get clusterversion version -o jsonpath='{.status.desired.version}' | cut -d. -f1,2)"
  ref="registry.redhat.io/openshift${minor%%.*}/ose-tests-rhel9:v$minor"
  secret="$(mktemp)"
  oc get secret pull-secret -n openshift-config -o jsonpath='{.data.\.dockerconfigjson}' | base64 -d >"$secret" 2>/dev/null
  digest="$(oc image info --filter-by-os=linux/amd64 -a "$secret" -o json "$ref" 2>/dev/null |
    python3 -I -c 'import json, sys; print(json.load(sys.stdin)["digest"])' 2>/dev/null || true)"
  rm -f "$secret"
  if [[ -z "$digest" ]]; then
    echo "$ref (not resolved)"
  elif [[ "$digest" == "${TESTS_IMAGE##*@}" ]]; then
    echo "$ref@$digest, the image this run uses"
  else
    echo "$ref@$digest, not the image this run uses"
  fi
}
REDHAT_TESTS_IMAGE="$(redhat_tests_image)"
VERSION="$(oc get clusterversion version -o jsonpath='{.status.desired.version}')"

RUN_DIR="${RESULTS_DIR:-$SCRIPT_DIR/results}/level1-$PROFILE-$(date -u +%Y%m%dT%H%M%SZ)"
mkdir -p "$RUN_DIR"
sed -e "s|\${STORAGE_CLASS}|$STORAGE_CLASS|g" -e "s|\${SNAPSHOT_CLASS}|$SNAPSHOT_CLASS|g" \
  -e "s|\${GROUP_SNAPSHOT_CLASS_SOURCE}|$GROUP_SNAPSHOT_CLASS_SOURCE|g" -e "s|\${GROUP_SNAPSHOT}|$GROUP_SNAPSHOT|g" \
  "$MANIFEST" >"$RUN_DIR/manifest.yaml"
if [[ -n "${LUN_STRESS_PODS:-}" ]]; then
  [[ "$LUN_STRESS_PODS" =~ ^[1-9][0-9]*$ ]] || { echo "LUN_STRESS_PODS must be a positive number" >&2; exit 2; }
  sed -e "s|^\(  PodsTotal:\).*|\1 $LUN_STRESS_PODS|" "$SCRIPT_DIR/ocp-manifest.yaml" >"$RUN_DIR/ocp-manifest.yaml"
else
  cp "$SCRIPT_DIR/ocp-manifest.yaml" "$RUN_DIR/ocp-manifest.yaml"
fi

{
  echo "OpenShift:      $VERSION"
  echo "workers:        $(worker_os | paste -sd';' -)"
  echo "THP:            $(worker_thp)"
  echo "SMT:            $(worker_smt)"
  echo "simplyblock:    $(simplyblock_install)"
  echo "tests image:    $TESTS_IMAGE"
  echo "Red Hat image:  $REDHAT_TESTS_IMAGE"
  echo "profile:        $PROFILE"
  echo "storage class:  $STORAGE_CLASS${IMMEDIATE_CLASS:+ (a copy of $CLASS_UNDER_TEST with Immediate binding)}"
  echo "snapshot class: $SNAPSHOT_CLASS"
  echo "group snapshot: $GROUP_SNAPSHOT ($GROUP_SNAPSHOT_WHY)${GROUP_SNAPSHOT_CLASS:+, class $GROUP_SNAPSHOT_CLASS}"
  echo "extra args:     ${EXTRA_ARGS[*]-}"
  if [[ -n "$LEAVE_OUT" ]]; then
    echo "left out:       tests matching \"$LEAVE_OUT\" ($LEAVE_OUT_WHY)"
  fi
  echo "LUN stress:     $(sed -n 's/^  PodsTotal: //p' "$RUN_DIR/ocp-manifest.yaml") pods${LUN_STRESS_PODS:+ (lowered: rehearsal, not a submission)}"
} | tee "$RUN_DIR/run-info.txt"
# A submission carries the cluster's version object beside the results.
oc get clusterversion -o yaml >"$RUN_DIR/clusterversion.yaml"

LOG_PID=""
KEEP_NAMESPACE=""
cleanup() {
  [[ -n "$LOG_PID" ]] && kill "$LOG_PID" 2>/dev/null || true
  oc delete clusterrolebinding "$BINDING" --ignore-not-found >/dev/null || true
  if [[ -n "$IMMEDIATE_CLASS" ]]; then
    oc delete storageclass "$IMMEDIATE_CLASS" --ignore-not-found >/dev/null || true
  fi
  if [[ -z "$KEEP_NAMESPACE" ]]; then
    oc delete namespace "$NAMESPACE" --ignore-not-found --wait=false >/dev/null || true
  fi
  # openshift-tests removes its test namespaces as each test ends, so any left
  # are from a run that was interrupted: the suite's tests (labeled
  # e2e-framework), with claims and pods on the class under test, and the
  # namespaces its monitors create. The next run would find them in its way.
  {
    oc get namespaces -l e2e-framework -o name
    oc get namespaces -o name | grep -E '^namespace/e2e-(disruption-monitor|pod-network-disruption-test|service-lb-test)-'
  } 2>/dev/null | xargs -r oc delete --wait=false >/dev/null 2>&1 || true
  # The suite's classes are cluster-scoped, so deleting its namespaces leaves
  # them: the copies of the classes under test it names e2e-<namespace>-….
  {
    oc get storageclass -o jsonpath='{range .items[?(@.provisioner=="csi.simplyblock.io")]}storageclass/{.metadata.name}{"\n"}{end}'
    oc get volumesnapshotclass -o jsonpath='{range .items[?(@.driver=="csi.simplyblock.io")]}volumesnapshotclass/{.metadata.name}{"\n"}{end}'
    oc get volumegroupsnapshotclass -o jsonpath='{range .items[?(@.driver=="csi.simplyblock.io")]}volumegroupsnapshotclass/{.metadata.name}{"\n"}{end}'
  } 2>/dev/null | grep '/e2e-' | xargs -r oc delete >/dev/null 2>&1 || true
}
trap cleanup EXIT

if [[ -n "$IMMEDIATE_CLASS" ]]; then
  # Everything of the class but its name, its binding mode, the annotations
  # that would make the copy a default class, and the operator's labels, which
  # would make the copy one of the classes the operator reconciles.
  oc get storageclass "$CLASS_UNDER_TEST" -o json | IMMEDIATE_CLASS="$IMMEDIATE_CLASS" python3 -I -c '
import json, os, sys
sc = json.load(sys.stdin)
notes = {k: v for k, v in sc["metadata"].get("annotations", {}).items()
         if k not in ("storageclass.kubernetes.io/is-default-class",
                      "storageclass.kubevirt.io/is-default-virt-class",
                      "kubectl.kubernetes.io/last-applied-configuration")}
labels = {k: v for k, v in sc["metadata"].get("labels", {}).items()
          if not k.startswith("storage.simplyblock.io/")}
sc["metadata"] = {"name": os.environ["IMMEDIATE_CLASS"], "labels": labels, "annotations": notes}
sc["volumeBindingMode"] = "Immediate"
print(json.dumps(sc))' >"$RUN_DIR/immediate-class.json"
  oc delete storageclass "$IMMEDIATE_CLASS" --ignore-not-found >/dev/null
  oc create -f "$RUN_DIR/immediate-class.json" >/dev/null
fi

oc create namespace "$NAMESPACE" >/dev/null
oc -n "$NAMESPACE" create serviceaccount openshift-tests >/dev/null
oc create clusterrolebinding "$BINDING" --clusterrole=cluster-admin \
  --serviceaccount="$NAMESPACE:openshift-tests" >/dev/null
oc -n "$NAMESPACE" create configmap manifests \
  --from-file=manifest.yaml="$RUN_DIR/manifest.yaml" \
  --from-file=ocp-manifest.yaml="$RUN_DIR/ocp-manifest.yaml" >/dev/null

# The suite's arguments, quoted for the container's shell.
FILTER=""
[[ -n "$RUN_FILTER" ]] && FILTER=" $(printf '%q' "$RUN_FILTER")"
EXTRA=""
for a in ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"}; do
  EXTRA+=" $(printf '%q' "$a")"
done

# A profile that leaves tests out runs from a list instead of the suite: the
# suite's own dry run under the same filter, less the tests left out, which
# matches a name in every pattern it appears in. The list lands in the results,
# so a run shows exactly what it covered.
if [[ -n "$LEAVE_OUT" ]]; then
  SUITE="openshift-tests run openshift/csi --dry-run$FILTER >/scratch/suite-tests.txt"
  # The dry run prints its log on the same stream; a test name is a quoted line.
  SUITE+=" && grep '^\"' /scratch/suite-tests.txt | grep -v -F $(printf '%q' "$LEAVE_OUT") >/results/tests.txt"
  SUITE+=" && openshift-tests run --junit-dir /results/junit -f /results/tests.txt$EXTRA"
else
  SUITE="openshift-tests run openshift/csi --junit-dir /results/junit$FILTER$EXTRA"
fi

# The Pod builds a kubeconfig from its ServiceAccount token, runs the suite in
# /results (openshift-tests writes its monitor output into its working
# directory), records the exit code, and stays up until the results are
# collected.
oc -n "$NAMESPACE" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: openshift-tests
spec:
  serviceAccountName: openshift-tests
  restartPolicy: Never
  containers:
  - name: tests
    image: $TESTS_IMAGE
    env:
    - {name: HOME, value: /scratch}
    - {name: TMPDIR, value: /scratch}
    - {name: KUBECONFIG, value: /scratch/kubeconfig}
    - {name: TEST_CSI_DRIVER_FILES, value: /manifests/manifest.yaml}
    - {name: TEST_OCP_CSI_DRIVER_FILES, value: /manifests/ocp-manifest.yaml}
    command:
    - /bin/bash
    - -c
    - |
      sa=/var/run/secrets/kubernetes.io/serviceaccount
      cat >/scratch/kubeconfig <<KC
      apiVersion: v1
      kind: Config
      clusters:
      - name: in-cluster
        cluster: {server: https://kubernetes.default.svc, certificate-authority: \$sa/ca.crt}
      users:
      - name: openshift-tests
        user: {tokenFile: \$sa/token}
      contexts:
      - name: in-cluster
        context: {cluster: in-cluster, user: openshift-tests}
      current-context: in-cluster
      KC
      cd /results
      $SUITE
      echo \$? >/results/exit-code
      sleep 86400
    volumeMounts:
    - {name: results, mountPath: /results}
    - {name: scratch, mountPath: /scratch}
    - {name: manifests, mountPath: /manifests}
  volumes:
  - {name: results, emptyDir: {}}
  - {name: scratch, emptyDir: {}}
  - name: manifests
    configMap: {name: manifests}
EOF

oc -n "$NAMESPACE" wait pod/openshift-tests --for=condition=Ready --timeout=15m >/dev/null
oc -n "$NAMESPACE" logs -f pod/openshift-tests >"$RUN_DIR/openshift-tests.log" 2>&1 &
LOG_PID=$!
echo "running; log: $RUN_DIR/openshift-tests.log"

until oc -n "$NAMESPACE" exec openshift-tests -- test -f /results/exit-code 2>/dev/null; do
  if [[ "$(oc -n "$NAMESPACE" get pod openshift-tests -o jsonpath='{.status.phase}')" != Running ]]; then
    echo "the test pod stopped before the suite finished" >&2
    exit 1
  fi
  sleep "$POLL_SECONDS"
done

status="$(oc -n "$NAMESPACE" exec openshift-tests -- cat /results/exit-code)"

if ! fetch_results "$NAMESPACE" openshift-tests tests /results /scratch "$RUN_DIR"; then
  KEEP_NAMESPACE=yes
  echo "the results could not be copied; the test pod is kept in namespace $NAMESPACE," >&2
  echo "with the archive at /scratch/results.tar.gz. Delete the namespace when done." >&2
  echo "openshift-tests exit $status" >&2
  exit 1
fi
echo "results: $RUN_DIR (openshift-tests exit $status)"
exit "$status"
