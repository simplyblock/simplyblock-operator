#!/usr/bin/env bash
# Asserts that a rendered chart contains the objects the operator needs to work.
#
# `helm template` exits zero for a template that renders to nothing, so a guard
# reading a value that no longer exists drops its objects silently. This lists
# what each profile must produce and fails when one of them is missing.
set -uo pipefail

CHART="$(cd "$(dirname "${BASH_SOURCE[0]}")/../charts/simplyblock-operator" && pwd)"
fail=0

# The capabilities a cluster-less render has to be told about.
#
# TLS is on by default and the chart refuses a cluster that does not serve
# cert-manager's API, which is the right refusal at install time and an
# impossible one here: `helm template` asks no cluster anything, so the guard
# fires on every render. Stating the capability is what a renderer with a
# cluster behind it does, and without it every profile below reads as a render
# failure rather than as the objects it is meant to check.
CAPABILITIES=(--api-versions cert-manager.io/v1)

# Objects every profile renders, as `Kind/name`: the operator and what a CSI
# driver needs from it, whether the chart or an administrator writes the driver.
OPERATOR=(
  "Deployment/simplyblock-operator"
  "Service/simplyblock-operator-webhook-service"
  "MutatingWebhookConfiguration/simplyblock-operator-mutating-webhook-configuration"
  "ValidatingWebhookConfiguration/simplyblock-operator-validating-webhook-configuration"
  "ServiceAccount/simplyblock-operator"
  "Service/simplyblock-csi-link"
  "ConfigMap/simplyblock-bootstrap-objects"
)

# Objects the standalone and managed profiles render on top of OPERATOR.
COMMON=(
  "${OPERATOR[@]}"
  "ControlPlane/simplyblock"
  # Both profiles run workloads that mount simplyblock volumes, so both need a
  # CSI driver, and nothing but this object produces one: the chart stopped
  # rendering the plugins when the operator took them over.
  "SimplyblockDriver/simplyblock"
)

# The kinds the chart hands the operator in the simplyblock-bootstrap-objects
# ConfigMap instead of rendering them. Rendered as release resources they fail a
# fresh install: Helm maps them before the API server lists the CRDs the same
# release creates.
BOOTSTRAP_KINDS=(ControlPlane SimplyblockDriver OperatorOps)

# unwrapBootstrap passes a rendered manifest through and appends each object of
# the simplyblock-bootstrap-objects ConfigMap as a document of its own, so the
# checks below read those objects as they read any other.
unwrapBootstrap() {
  awk '
    { print }
    /^---/                                            { cm = 0; data = 0; key = 0; next }
    /^kind: ConfigMap$/                               { cm = 1; next }
    cm == 1 && /^  name: simplyblock-bootstrap-objects$/ { cm = 2; next }
    cm == 2 && /^data:/                               { data = 1; next }
    data && /^  [^ ].*: [|]-?$/                       { key = 1; extra = extra "---\n"; next }
    data && key && /^    /                            { extra = extra substr($0, 5) "\n"; next }
    data && /^[^ ]/                                   { data = 0; key = 0 }
    END { printf "%s", extra }
  '
}

# chart_template renders the chart with the bootstrap objects unwrapped. Its exit
# status is the render's.
chart_template() {
  helm template sb "$CHART" "$@" | unwrapBootstrap
  return "${PIPESTATUS[0]}"
}

# checkBootstrapNotRendered asserts that no profile renders a bootstrap kind as a
# release resource, and that the ConfigMap carries them instead.
checkBootstrapNotRendered() {
  local profile out kind ok=1
  for profile in standalone managed empty; do
    if ! out="$(helm template sb "$CHART" --namespace simplyblock "${CAPABILITIES[@]}" \
      --set deployment.profile="$profile" \
      --set controlplane.managed.endpoint=https://cp.example.com 2>/dev/null)"; then
      echo "  bootstrap: ${profile}: RENDER FAILED"
      fail=1
      return
    fi
    for kind in "${BOOTSTRAP_KINDS[@]}"; do
      if grep -qx "kind: ${kind}" <<<"$out"; then
        echo "  bootstrap: ${profile} renders a ${kind} as a release resource"
        ok=0
        fail=1
      fi
    done
  done
  [ "$ok" -eq 1 ] && echo "  bootstrap: no profile renders a ControlPlane, SimplyblockDriver, or OperatorOps directly"
}

# objects prints `Kind/name` for every document in a rendered manifest. The name
# is taken from the first `  name:` under a top-level `metadata:`, so a name
# nested in a pod template or a webhook entry is not mistaken for the object's.
objects() {
  awk '
    /^---/                  { kind=""; name=""; depth=0; next }
    /^kind: /               { kind=$2; next }
    /^metadata:/            { depth=1; next }
    depth==1 && /^  name: / { depth=0; if (kind != "") print kind "/" $2; next }
    /^[a-zA-Z]/             { depth=0 }
  '
}

check() {
  local profile="$1"
  shift
  local -a required=("$@")
  local out present missing=0

  out="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile="$profile" \
    --set controlplane.managed.endpoint=https://cp.example.com 2>/dev/null)"
  if [ -z "$out" ]; then
    echo "  ${profile}: RENDER FAILED"
    fail=1
    return
  fi

  present="$(printf '%s\n' "$out" | objects)"
  # Every membership test below reads the list from a here-string. "pipefail" is
  # set, and grep -q closes the pipe as soon as it matches, so feeding it from a
  # pipe reports the SIGPIPE of the writer and turns a present object into a
  # missing one whenever the list is long enough for the write to be unfinished.
  for want in "${required[@]}"; do
    if ! grep -qxF "$want" <<<"$present"; then
      echo "  ${profile}: MISSING ${want}"
      missing=1
      fail=1
    fi
  done
  if [ "$missing" -eq 0 ]; then
    echo "  ${profile}: all ${#required[@]} required objects present"
  fi
}

# render prints the objects a profile produces, with the extra settings given.
render() {
  local profile="$1"
  shift
  chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile="$profile" \
    --set controlplane.managed.endpoint=https://cp.example.com \
    "$@" 2>/dev/null | objects
}

# checkVendoredCRDs asserts that the CRDs the chart carries for FoundationDB and
# for MongoDB are rendered by default, and that each one's value drops its own
# and leaves the other alone.
#
# They are templates rather than crds/ entries so that a deployment can decline
# them, and crds/ is applied whatever a value says. A guard that read a path
# values.yaml does not define would render nothing at all, and one written
# against the wrong value would go on installing a CRD a cluster asked the chart
# to leave to its own operator.
checkVendoredCRDs() {
  local present want
  local -a fdb=(
    "CustomResourceDefinition/foundationdbclusters.apps.foundationdb.org"
    "CustomResourceDefinition/foundationdbbackups.apps.foundationdb.org"
    "CustomResourceDefinition/foundationdbrestores.apps.foundationdb.org"
  )
  local mongo="CustomResourceDefinition/mongodbcommunity.mongodbcommunity.mongodb.com"
  local missing=0

  present="$(render standalone)"
  for want in "${fdb[@]}" "$mongo"; do
    if ! grep -qxF "$want" <<<"$present"; then
      echo "  crds: MISSING ${want} by default"
      missing=1
      fail=1
    fi
  done

  present="$(render standalone --set controlplane.foundationdb.installCRDs=false)"
  for want in "${fdb[@]}"; do
    if grep -qxF "$want" <<<"$present"; then
      echo "  crds: ${want} is rendered with controlplane.foundationdb.installCRDs=false"
      missing=1
      fail=1
    fi
  done
  if ! grep -qxF "$mongo" <<<"$present"; then
    echo "  crds: controlplane.foundationdb.installCRDs=false also dropped ${mongo}"
    missing=1
    fail=1
  fi

  present="$(render standalone --set controlplane.observability.mongodb.installCRDs=false)"
  if grep -qxF "$mongo" <<<"$present"; then
    echo "  crds: ${mongo} is rendered with controlplane.observability.mongodb.installCRDs=false"
    missing=1
    fail=1
  fi
  for want in "${fdb[@]}"; do
    if ! grep -qxF "$want" <<<"$present"; then
      echo "  crds: controlplane.observability.mongodb.installCRDs=false also dropped ${want}"
      missing=1
      fail=1
    fi
  done

  if [ "$missing" -eq 0 ]; then
    echo "  crds: the 4 vendored CRDs render by default, and each value drops its own"
  fi
}

# expectGroupSnapshots renders the standalone profile with the settings given
# and asserts whether the three group snapshot CRDs are rendered and what the
# snapshot controller's CSIVolumeGroupSnapshot gate is.
#
#   expectGroupSnapshots <label> <crds: yes|no> <gate: true|false|none> [helm args]
#
# "none" is a render with no snapshot controller in it. A failure is reported
# and recorded in groupSnapshotsOK, which the caller reads.
groupSnapshotsOK=1
expectGroupSnapshots() {
  local label="$1" crds="$2" gate="$3"
  shift 3
  local group="groupsnapshot.storage.k8s.io"
  local out count got want
  if ! out="$(chart_template --namespace simplyblock "${CAPABILITIES[@]}" \
    --set deployment.profile=standalone "$@" 2>/dev/null)"; then
    echo "  group snapshots: ${label}: RENDER FAILED"
    groupSnapshotsOK=0
    return
  fi
  count="$(objects <<<"$out" | grep -c "^CustomResourceDefinition/volumegroupsnapshot.*\.${group}\$")"
  if [ "$crds" = yes ] && [ "$count" -ne 3 ]; then
    echo "  group snapshots: ${label}: ${count} of the 3 CRDs rendered"
    groupSnapshotsOK=0
  fi
  if [ "$crds" = no ] && [ "$count" -ne 0 ]; then
    echo "  group snapshots: ${label}: ${count} CRDs rendered, want none"
    groupSnapshotsOK=0
  fi
  got="$(grep -o 'CSIVolumeGroupSnapshot=[a-z]*' <<<"$out" | sort -u | tr '\n' ' ')"
  want="CSIVolumeGroupSnapshot=${gate} "
  [ "$gate" = none ] && want=""
  if [ "$got" != "$want" ]; then
    echo "  group snapshots: ${label}: the controller runs with [${got}], want [${want}]"
    groupSnapshotsOK=0
  fi
}

# checkGroupSnapshotCRDs asserts where the chart installs its own group snapshot
# CRDs and where its snapshot controller reconciles group snapshots.
#
# The CRDs are v1beta1, and the controller release watches v1beta1 only. A
# cluster that serves the group already keeps its own CRDs. OpenShift is left
# alone even while it serves none: it applies the group at v1 from 5.0 and
# cannot replace CRDs whose stored version is v1beta1, so chart-installed ones
# stop the platform upgrade (OpenShift 4.22 to 5.0.1, 2026-11-30).
# snapshotcontroller.groupSnapshotCRDs overrides the choice either way.
checkGroupSnapshotCRDs() {
  local group="groupsnapshot.storage.k8s.io"
  local openshift="config.openshift.io/v1/ClusterVersion"
  local mode="snapshotcontroller.groupSnapshotCRDs"
  groupSnapshotsOK=1

  expectGroupSnapshots "a cluster serving none" yes true
  expectGroupSnapshots "a cluster serving v1beta1" no true \
    --api-versions "${group}/v1beta1/VolumeGroupSnapshotClass"
  expectGroupSnapshots "a cluster serving v1beta2" no false \
    --api-versions "${group}/v1beta2/VolumeGroupSnapshotClass"
  expectGroupSnapshots "a cluster serving v1" no false \
    --api-versions "${group}/v1/VolumeGroupSnapshotClass"
  expectGroupSnapshots "OpenShift serving none" no false --api-versions "$openshift"
  expectGroupSnapshots "OpenShift serving v1beta1" no true --api-versions "$openshift" \
    --api-versions "${group}/v1beta1/VolumeGroupSnapshotClass"
  expectGroupSnapshots "OpenShift serving v1" no false --api-versions "$openshift" \
    --api-versions "${group}/v1/VolumeGroupSnapshotClass"

  expectGroupSnapshots "no snapshot controller" no none --set snapshotcontroller.create=false
  expectGroupSnapshots "no snapshot controller, CRDs asked for" no none \
    --set snapshotcontroller.create=false --set "${mode}=true"
  expectGroupSnapshots "${mode}=false on a cluster serving none" no false --set "${mode}=false"
  expectGroupSnapshots "${mode}=true on OpenShift serving none" yes true \
    --set "${mode}=true" --api-versions "$openshift"
  # helm upgrade --reuse-values carries none of the defaults a newer chart
  # added, so a release installed from an earlier chart renders without the
  # value. That is "auto", not a refused render.
  expectGroupSnapshots "no ${mode} at all" yes true --set "${mode}=null"
  expectGroupSnapshots "no ${mode} at all, on OpenShift" no false     --set "${mode}=null" --api-versions "$openshift"
  # The controller watches v1beta1 only, so CRDs forced onto a cluster that
  # serves another version do not turn its gate on.
  expectGroupSnapshots "${mode}=true on a cluster serving v1" yes false \
    --set "${mode}=true" --api-versions "${group}/v1/VolumeGroupSnapshotClass"

  if chart_template --namespace simplyblock "${CAPABILITIES[@]}" \
    --set deployment.profile=standalone --set "${mode}=sometimes" >/dev/null 2>&1; then
    echo "  group snapshots: ${mode}=sometimes rendered, want it refused"
    groupSnapshotsOK=0
  fi

  if [ "$groupSnapshotsOK" -eq 1 ]; then
    echo "  group snapshots: CRDs only where none is served and the platform is not OpenShift, or as asked"
  else
    fail=1
  fi
}

# checkEmpty asserts that the empty profile renders the operator and nothing it
# would act on.
#
# The profile exists for an administrator who writes the ControlPlane and the
# SimplyblockDriver by hand after the install. A chart-rendered one beside theirs
# is a second CSI deployment, or a control plane they did not ask for, and the
# discovery run is a draft cluster proposed from workers they did not choose.
checkEmpty() {
  local present unwanted
  local clean=1

  present="$(render empty)"
  if [ -z "$present" ]; then
    # Absence is what this asserts, and nothing rendered is absent from.
    echo "  empty: RENDER FAILED"
    fail=1
    return
  fi
  for unwanted in "ControlPlane/simplyblock" "SimplyblockDriver/simplyblock"; do
    if grep -qxF "$unwanted" <<<"$present"; then
      echo "  empty: ${unwanted} is rendered"
      clean=0
      fail=1
    fi
  done

  if grep -qxF "OperatorOps/initial-discovery" <<<"$present"; then
    echo "  empty: the discovery run is rendered"
    clean=0
    fail=1
  fi

  if [ "$clean" -eq 1 ]; then
    echo "  empty: no ControlPlane, no SimplyblockDriver, no discovery run"
  fi
}

# checkLogCollector asserts that every workload the chart renders is marked for
# the log collector, with every optional workload switched on.
#
# fluent-bit ships only pods annotated log-collector/enabled=true, so a workload
# left unmarked never reaches Graylog. The observability stack itself is exempt:
# Graylog shipping its own logs into itself is a loop that fails with it.
checkLogCollector() {
  local yq="${YQ:-yq}"
  local unmarked
  local -a exempt=(
    "Deployment/simplyblock-graylog"
    "Deployment/simplyblock-grafana"
    "StatefulSet/simplyblock-opensearch"
    "Deployment/mongodb-kubernetes-operator"
    "DaemonSet/simplyblock-fluent-bit"
  )

  # The render and the query each report their own failure. Read through one
  # pipeline with only pipefail set, a failed step leaves the list empty, and an
  # empty list is exactly what a fully marked chart produces.
  local rendered
  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=standalone \
    --set controlplane.observability.enabled=true \
    --set snapshotcontroller.create=true)"; then
    echo "  log collector: RENDER FAILED"
    fail=1
    return
  fi
  if ! unmarked="$("$yq" -N 'select(.kind == "Deployment" or .kind == "DaemonSet" or
      .kind == "StatefulSet" or .kind == "Job" or .kind == "CronJob") |
      select(.spec.template.metadata.annotations["log-collector/enabled"] != "true") |
      .kind + "/" + .metadata.name' <<<"$rendered")"; then
    echo "  log collector: QUERY FAILED (${yq})"
    fail=1
    return
  fi
  for want in "${exempt[@]}"; do
    unmarked="$(grep -vxF "$want" <<<"$unmarked")"
  done

  if [ -n "$unmarked" ]; then
    while read -r workload; do
      echo "  log collector: ${workload} is not marked log-collector/enabled=true"
    done <<<"$unmarked"
    fail=1
  else
    echo "  log collector: every workload outside the observability stack is marked"
  fi
}

# driverDocument prints the rendered SimplyblockDriver, with the extra settings given.
driverDocument() {
  chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=standalone \
    "$@" 2>/dev/null |
    awk '/^---/ { if (doc ~ /\nkind: SimplyblockDriver\n/) print doc; doc = ""; next }
         { doc = doc "\n" $0 }
         END { if (doc ~ /\nkind: SimplyblockDriver\n/) print doc }'
}

# checkDriverPNFS asserts that the chart's SimplyblockDriver configures the pNFS
# metadata server by default, so a ReadWriteMany volume needs no patch of the
# driver after the install, that the value declining it removes it, and that a
# data network set in the values reaches the driver.
checkDriverPNFS() {
  local doc
  doc="$(driverDocument)"
  # A bare "mds:" is YAML for null, which leaves the metadata server off as
  # surely as no key at all, so the value has to be {} or an indented child.
  if ! awk '/^    mds:/ { if ($0 ~ /^    mds: \{\}$/) ok = 1; else want = 1; next }
            want { if ($0 ~ /^      [^ #]/) ok = 1; want = 0 }
            END { exit !ok }' <<<"$doc"; then
    echo "  pnfs: the SimplyblockDriver renders no spec.pnfs.mds object by default"
    fail=1
  fi
  doc="$(driverDocument --set driver.pnfs.mds.enabled=false)"
  if grep -qE '^  pnfs:' <<<"$doc"; then
    echo "  pnfs: spec.pnfs is rendered with driver.pnfs.mds.enabled=false"
    fail=1
  fi
  doc="$(driverDocument --set driver.pnfs.mds.dataNetwork.subnet=10.10.10.0/24 \
    --set driver.pnfs.mds.dataNetwork.rangeStart=10.10.10.100 \
    --set driver.pnfs.mds.dataNetwork.rangeEnd=10.10.10.109)"
  if ! grep -qE '^        subnet: "?10\.10\.10\.0/24"?$' <<<"$doc" ||
     ! grep -qE '^        rangeStart: "?10\.10\.10\.100"?$' <<<"$doc"; then
    echo "  pnfs: driver.pnfs.mds.dataNetwork does not reach spec.pnfs.mds.dataNetwork"
    fail=1
  fi
  [ "$fail" -eq 0 ] && echo "  pnfs: the metadata server is configured by default"
}

# checkClusterStorageClasses asserts that a storage cluster given at install time,
# with a pool, gets a block StorageClass naming that cluster and pool.
#
# A cluster given this way has no StorageCluster or StoragePool object here, so
# no reconciler writes a class for it. Without one nothing can provision from
# it, and the pNFS metadata server finds no class of the cluster to derive its
# state disk's class from (nfsexport_mds.go, clusterBlockClass).
#
# Regression: #726 — with a managed control plane and the cluster given through
# csiConfig.simplybk, every pNFS export stayed Pending on MDSStateUnavailable,
# because no StorageClass of the cluster existed to derive the state disk's from.
checkClusterStorageClasses() {
  local yq="${YQ:-yq}"
  local uuid1="11111111-2222-3333-4444-555555555555"
  local uuid2="66666666-7777-8888-9999-000000000000"
  local rendered got want
  local ok=1

  # classes prints `name provisioner cluster_id pool_name` per simplyblock class.
  classes() {
    "$yq" -N 'select(.kind == "StorageClass" and .provisioner == "csi.simplyblock.io") |
      .metadata.name + " " + .provisioner + " " + .parameters.cluster_id + " " + .parameters.pool_name' <<<"$1"
  }

  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=managed \
    --set controlplane.managed.endpoint=https://cp.example.com \
    --set csiConfig.simplybk.uuid="$uuid1" \
    --set csiConfig.simplybk.ip=https://cp.example.com \
    --set csiSecret.simplybk.secret=s3cret \
    --set csiConfig.simplybk.pool=pool1)"; then
    echo "  storage classes: RENDER FAILED (single cluster)"
    fail=1
    return
  fi
  got="$(classes "$rendered")"
  want="simplyblock-pool1 csi.simplyblock.io ${uuid1} pool1"
  if [ "$got" != "$want" ]; then
    echo "  storage classes: single cluster rendered [${got}], want [${want}]"
    ok=0
  fi

  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=managed \
    --set controlplane.managed.endpoint=https://cp.example.com \
    --set csiConfig.simplybk.uuid="$uuid1" \
    --set csiSecret.simplybk.secret=s3cret \
    --set multiCluster.enable=true \
    --set multiCluster.clusters[0].cluster_id="$uuid1" \
    --set multiCluster.clusters[0].secret=s1 \
    --set multiCluster.clusters[0].pool=pool1 \
    --set multiCluster.clusters[1].cluster_id="$uuid2" \
    --set multiCluster.clusters[1].secret=s2 \
    --set multiCluster.clusters[1].pool=pool2 \
    --set multiCluster.clusters[1].storageClassName=fast)"; then
    echo "  storage classes: RENDER FAILED (two clusters)"
    fail=1
    return
  fi
  got="$(classes "$rendered" | sort)"
  want="$(printf '%s\n' "fast csi.simplyblock.io ${uuid2} pool2" "simplyblock-pool1 csi.simplyblock.io ${uuid1} pool1" | sort)"
  if [ "$got" != "$want" ]; then
    echo "  storage classes: two clusters rendered [${got}], want [${want}]"
    ok=0
  fi

  # No pool is no class: a class without pool_name provisions into no pool.
  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=managed \
    --set controlplane.managed.endpoint=https://cp.example.com \
    --set csiConfig.simplybk.uuid="$uuid1" \
    --set csiSecret.simplybk.secret=s3cret)"; then
    echo "  storage classes: RENDER FAILED (no pool)"
    fail=1
    return
  fi
  got="$(classes "$rendered")"
  if [ -n "$got" ]; then
    echo "  storage classes: a cluster without a pool rendered [${got}]"
    ok=0
  fi

  # A Secret supplied outside the chart is still a cluster the driver reaches,
  # so who writes the Secret does not decide whether the class is rendered.
  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=managed \
    --set controlplane.managed.endpoint=https://cp.example.com \
    --set externallyManagedSecret.create=false \
    --set csiConfig.simplybk.uuid="$uuid1" \
    --set csiConfig.simplybk.pool=pool1)"; then
    echo "  storage classes: RENDER FAILED (externally managed Secret)"
    fail=1
    return
  fi
  got="$(classes "$rendered")"
  want="simplyblock-pool1 csi.simplyblock.io ${uuid1} pool1"
  if [ "$got" != "$want" ]; then
    echo "  storage classes: externally managed Secret rendered [${got}], want [${want}]"
    ok=0
  fi

  # A name YAML would read as another type stays a string.
  if ! rendered="$(chart_template --namespace simplyblock \
    "${CAPABILITIES[@]}" \
    --set deployment.profile=managed \
    --set controlplane.managed.endpoint=https://cp.example.com \
    --set csiConfig.simplybk.uuid="$uuid1" \
    --set csiSecret.simplybk.secret=s3cret \
    --set csiConfig.simplybk.pool=pool1 \
    --set csiConfig.simplybk.storageClassName=123)"; then
    echo "  storage classes: RENDER FAILED (numeric name)"
    fail=1
    return
  fi
  got="$("$yq" -N 'select(.kind == "StorageClass") | .metadata.name | type' <<<"$rendered")"
  if [ "$got" != "!!str" ]; then
    echo "  storage classes: storageClassName=123 rendered as [${got}], want [!!str]"
    ok=0
  fi

  # Two clusters resolving to one class name, and a cluster ID that is not a
  # UUID, are refused rather than rendered.
  refused() {
    local label="$1" message="$2"
    shift 2
    local out
    if out="$(chart_template --namespace simplyblock \
      "${CAPABILITIES[@]}" \
      --set deployment.profile=managed \
      --set controlplane.managed.endpoint=https://cp.example.com \
      --set csiConfig.simplybk.uuid="$uuid1" \
      --set csiSecret.simplybk.secret=s3cret "$@" 2>&1)"; then
      echo "  storage classes: ${label} rendered"
      ok=0
    elif ! grep -qF "$message" <<<"$out"; then
      echo "  storage classes: ${label} failed without [${message}]: ${out}"
      ok=0
    fi
  }
  refused "two clusters with one class name" "rendered for two clusters" \
    --set multiCluster.enable=true \
    --set multiCluster.clusters[0].cluster_id="$uuid1" \
    --set multiCluster.clusters[0].secret=s1 \
    --set multiCluster.clusters[0].pool=pool1 \
    --set multiCluster.clusters[1].cluster_id="$uuid2" \
    --set multiCluster.clusters[1].secret=s2 \
    --set multiCluster.clusters[1].pool=pool1
  refused "a cluster ID that is not a UUID" "is not a UUID" \
    --set csiConfig.simplybk.uuid=my-cluster \
    --set csiConfig.simplybk.pool=pool1

  if [ "$ok" -eq 1 ]; then
    echo "  storage classes: one per install-time cluster with a pool, none without"
  else
    fail=1
  fi
}

# checkDiscovery asserts that a standalone install renders the discovery run, that
# the values reach its spec.discover, and that the profiles that raise no run
# render none.
#
# The chart is the only thing that creates the run. Nothing in the operator
# raises one, so an install that drops it here has no draft waiting.
checkDiscovery() {
  local yq="${YQ:-yq}"
  local ok=1 doc got

  # operatorOps prints the rendered OperatorOps, with the extra settings given.
  operatorOps() {
    local profile="$1"
    shift
    chart_template --namespace simplyblock \
      "${CAPABILITIES[@]}" \
      --set deployment.profile="$profile" \
      --set controlplane.managed.endpoint=https://cp.example.com \
      "$@" 2>/dev/null | "$yq" -N 'select(.kind == "OperatorOps")'
  }

  # An install stating nothing runs discovery with nothing narrowed, and waives a
  # partition table because a machine that held data before carries one.
  doc="$(operatorOps standalone)"
  got="$("$yq" '.metadata.name + " " + .metadata.namespace + " " + .spec.action + " " +
    (.spec.discover | to_entries | map(.key + "=" + (.value | tostring)) | join(","))' <<<"$doc")"
  if [ "$got" != "initial-discovery simplyblock Discover enablePartitionedDevices=true" ]; then
    echo "  discovery: the default run rendered [${got}]"
    ok=0
  fi

  doc="$(operatorOps standalone \
    --set discovery.nodeSelector.node-role\\.kubernetes\\.io/simplyblock-storage="" \
    --set discovery.enableControlPlaneNodes=true \
    --set 'discovery.deviceFilter.pcieDenyList={0000:00:1f.2}')"
  got="$("$yq" '.spec.action + " " + (.spec.discover.enableControlPlaneNodes | tostring) + " " +
    .spec.discover.deviceFilter.pcieDenyList[0] + " " +
    (.spec.discover.enablePartitionedDevices | tostring) + " " + .metadata.name' <<<"$doc")"
  if [ "$got" != "Discover true 0000:00:1f.2 true initial-discovery" ]; then
    echo "  discovery: values rendered [${got}], want [Discover true 0000:00:1f.2 true initial-discovery]"
    ok=0
  fi

  doc="$(operatorOps standalone --set discovery.name=mine --set discovery.namespace=other \
    --set discovery.enablePartitionedDevices=false)"
  got="$("$yq" '.metadata.name + " " + .metadata.namespace + " " +
    (.spec.discover.enablePartitionedDevices | tostring)' <<<"$doc")"
  if [ "$got" != "mine other false" ]; then
    echo "  discovery: name, namespace, and the partition waiver rendered [${got}], want [mine other false]"
    ok=0
  fi

  # A logical-block-device run refuses PCI filters, even empty ones, so the empty
  # lists of the defaults must not reach the spec.
  doc="$(operatorOps standalone --set discovery.enableLogicalBlockDevices=true \
    --set 'discovery.deviceFilter.blockDenyList={/dev/sda}')"
  got="$("$yq" '.spec.discover.deviceFilter | keys | join(",")' <<<"$doc")"
  if [ "$got" != "blockDenyList" ]; then
    echo "  discovery: the device filter rendered [${got}], want [blockDenyList]"
    ok=0
  fi

  # The draft's images are the one draft value the run carries: the operator
  # copies spec.discover.images into the draft it writes. #780 dropped them with
  # the bootstrap ConfigMap, and an install pinning an SPDK build got the
  # default one without a word.
  doc="$(operatorOps standalone \
    --set discovery.draft.images.spdk=registry.example.com/spdk:test \
    --set discovery.draft.images.spdkProxy=registry.example.com/proxy:test)"
  got="$("$yq" '.spec.discover.images.spdk.image + " " + .spec.discover.images.spdkProxy.image' <<<"$doc")"
  if [ "$got" != "registry.example.com/spdk:test registry.example.com/proxy:test" ]; then
    echo "  discovery: the draft images rendered [${got}], want both in spec.discover.images"
    ok=0
  fi
  doc="$(operatorOps standalone --set discovery.draft.images.spdk=registry.example.com/spdk:test)"
  got="$("$yq" '.spec.discover.images | keys | join(",")' <<<"$doc")"
  if [ "$got" != "spdk" ]; then
    echo "  discovery: one pinned image rendered [${got}], want [spdk] alone"
    ok=0
  fi

  # The other draft values are accepted and unused, so they change nothing in
  # the run.
  doc="$(operatorOps standalone --set discovery.draft.name=mine)"
  got="$("$yq" '.spec.discover | keys | join(",")' <<<"$doc")"
  if [ "$got" != "enablePartitionedDevices" ]; then
    echo "  discovery: a draft value reached spec.discover [${got}]"
    ok=0
  fi

  # The profiles that raise no run render none, whatever the values say.
  for profile in managed empty; do
    doc="$(operatorOps "$profile" --set discovery.enableControlPlaneNodes=true)"
    if [ -n "$doc" ]; then
      echo "  discovery: the ${profile} profile renders an OperatorOps"
      ok=0
    fi
  done
  doc="$(operatorOps standalone --set discovery.enabled=false)"
  if [ -n "$doc" ]; then
    echo "  discovery: discovery.enabled=false renders an OperatorOps"
    ok=0
  fi

  if [ "$ok" -eq 1 ]; then
    echo "  discovery: standalone renders the run, and nothing else does"
  else
    fail=1
  fi
}

# checkOperatorOpsWebhook asserts that the OperatorOps webhook admits a write when
# it cannot be reached.
#
# The chart renders the discovery run in the same pass as the operator, before
# the operator's pod serves the webhook, so a policy that rejects an unreachable
# webhook fails every fresh install. A rejection the webhook gives is still
# enforced, and the controller refuses the one thing it checks again.
checkOperatorOpsWebhook() {
  local yq="${YQ:-yq}"
  local got

  got="$(chart_template --namespace simplyblock "${CAPABILITIES[@]}" \
    --set deployment.profile=standalone 2>/dev/null |
    "$yq" -N 'select(.kind == "ValidatingWebhookConfiguration") | .webhooks[] |
      select(.name == "voperatorops.simplyblock.io") | .failurePolicy')"
  if [ "$got" != "Ignore" ]; then
    echo "  webhook: voperatorops.simplyblock.io has failurePolicy [${got}], want [Ignore]"
    fail=1
  else
    echo "  webhook: voperatorops.simplyblock.io admits a write when it cannot be reached"
  fi
}

# checkNUMAPlugin asserts that the chart does not render the NUMA device plugin.
#
# The operator runs it, owned by the ControlPlane. A chart-rendered copy beside it
# is a second plugin on every worker, registering the same resource.
checkNUMAPlugin() {
  local present
  present="$(render standalone)"
  if grep -qxF "DaemonSet/simplyblock-numa-resource-plugin" <<<"$present"; then
    echo "  numa plugin: the chart renders a DaemonSet the ControlPlane already owns"
    fail=1
  else
    echo "  numa plugin: left to the operator"
  fi
}

checkBootstrapNotRendered
check standalone "${COMMON[@]}"
check managed "${COMMON[@]}"
check empty "${OPERATOR[@]}"
checkEmpty
checkVendoredCRDs
checkGroupSnapshotCRDs
checkLogCollector
checkDriverPNFS
checkClusterStorageClasses
checkDiscovery
checkOperatorOpsWebhook
checkNUMAPlugin

exit "$fail"
