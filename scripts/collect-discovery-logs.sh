#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Collects everything needed to debug a failed cluster discovery, from the
# OperatorOps discover run through ClusterDeploymentConfig to cluster creation,
# into one zip. Lives in scripts/ because it is a support tool, not a build step.
#
# It runs kubectl, or oc where kubectl is not installed, which is common on an
# OpenShift bastion. Both read the same kubeconfig, so an `oc login` is enough
# either way. KUBECTL names the CLI explicitly and wins over the detection.
#
# Usage: [KUBECTL=oc] scripts/collect-discovery-logs.sh <operator-namespace> [output-dir]
set -uo pipefail

NS="${1:?usage: $0 <operator-namespace> [output-dir]}"
OUT_PARENT="${2:-.}"

if [ -z "${KUBECTL:-}" ]; then
  for cli in kubectl oc; do
    if command -v "${cli}" >/dev/null 2>&1; then KUBECTL="${cli}"; break; fi
  done
fi
if [ -z "${KUBECTL:-}" ]; then
  echo "neither kubectl nor oc is installed" >&2
  exit 1
fi
if ! command -v "${KUBECTL}" >/dev/null 2>&1; then
  echo "KUBECTL=${KUBECTL} is not installed" >&2
  exit 1
fi

# A mistyped namespace otherwise yields a bundle of empty files and no logs.
if ! "${KUBECTL}" get namespace "${NS}" >/dev/null 2>&1; then
  echo "namespace ${NS} not found in context $("${KUBECTL}" config current-context 2>/dev/null)" >&2
  exit 1
fi
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
NAME="simplyblock-discovery-${NS}-${STAMP}"
DIR="${OUT_PARENT}/${NAME}"
mkdir -p "${DIR}"/{crs,nodes,configmaps,logs,pods,jobs}

# Probe objects carry these labels (operator/internal/nodeprobe/configmap.go).
PROBE_SEL="storage.simplyblock.io/component=nodeprobe"

run() { # run <outfile> <cmd...>: never abort the collection on one failure
  local out="$1" rc; shift
  printf '  %-60s ' "${out#"${DIR}"/}"
  { echo "# $*"; "$@"; } >"${out}" 2>&1
  rc=$?
  if [ "${rc}" -eq 0 ]; then echo ok; else echo "# exit ${rc}" >>"${out}"; echo "failed (exit ${rc})"; fi
}

echo "collecting into ${DIR} with ${KUBECTL}"

# Cluster context.
run "${DIR}/version.txt" "${KUBECTL}" version
run "${DIR}/api-resources-simplyblock.txt" "${KUBECTL}" api-resources --api-group=storage.simplyblock.io

# Discovery and deployment CRs. Missing kinds just produce an error line.
# Fully qualified, so a same-named CRD from another vendor is never picked up.
for kind in operatorops clusterdeploymentconfigs controlplanes storageclusters storageclusterops \
    storagenodesets storagenodes storagenodeops storagedevices storagepools simplyblockdrivers tasks; do
  res="${kind}.storage.simplyblock.io"
  run "${DIR}/crs/${kind}.txt"  "${KUBECTL}" -n "${NS}" get "${res}" -o wide
  run "${DIR}/crs/${kind}.yaml" "${KUBECTL}" -n "${NS}" get "${res}" -o yaml
  run "${DIR}/crs/${kind}-describe.txt" "${KUBECTL}" -n "${NS}" describe "${res}"
done

# Nodes: labels, taints, and capacity drive what discovery proposes.
run "${DIR}/nodes/nodes.txt"      "${KUBECTL}" get nodes -o wide --show-labels
run "${DIR}/nodes/nodes.yaml"     "${KUBECTL}" get nodes -o yaml
run "${DIR}/nodes/describe.txt"   "${KUBECTL}" describe nodes

# ConfigMaps: the full list, then every probe report in full.
run "${DIR}/configmaps/list.txt" "${KUBECTL}" -n "${NS}" get configmap --show-labels
run "${DIR}/configmaps/probe-reports.yaml" "${KUBECTL}" -n "${NS}" get configmap -l "${PROBE_SEL}" -o yaml
for cm in $("${KUBECTL}" -n "${NS}" get configmap -l "${PROBE_SEL}" -o name 2>/dev/null); do
  run "${DIR}/configmaps/${cm#configmap/}.yaml" "${KUBECTL}" -n "${NS}" get "${cm}" -o yaml
done

# Probe Jobs and their pods; failed probes are the usual cause.
run "${DIR}/jobs/jobs.txt"  "${KUBECTL}" -n "${NS}" get jobs -o wide
run "${DIR}/jobs/jobs.yaml" "${KUBECTL}" -n "${NS}" get jobs -o yaml
run "${DIR}/jobs/describe.txt" "${KUBECTL}" -n "${NS}" describe jobs

# Namespace-wide state.
run "${DIR}/pods/pods.txt"     "${KUBECTL}" -n "${NS}" get pods -o wide
run "${DIR}/pods/describe.txt" "${KUBECTL}" -n "${NS}" describe pods
run "${DIR}/all.txt"           "${KUBECTL}" -n "${NS}" get all -o wide
run "${DIR}/events.txt"        "${KUBECTL}" -n "${NS}" get events --sort-by=.lastTimestamp
run "${DIR}/events-cluster.txt" "${KUBECTL}" get events -A --field-selector type=Warning --sort-by=.lastTimestamp
run "${DIR}/pvc.txt"           "${KUBECTL}" -n "${NS}" get pvc -o wide
run "${DIR}/storageclass.txt"  "${KUBECTL}" get storageclass
# Only clusters running Multus have this kind.
if "${KUBECTL}" api-resources -o name 2>/dev/null | grep -q '^network-attachment-definitions\.'; then
  run "${DIR}/network-attachment-definitions.yaml" "${KUBECTL}" -n "${NS}" get network-attachment-definitions -o yaml
fi
run "${DIR}/webhooks.txt" "${KUBECTL}" get validatingwebhookconfigurations,mutatingwebhookconfigurations
run "${DIR}/helm.txt" helm -n "${NS}" list --deployed --failed --pending --superseded --uninstalled --uninstalling

# Logs: every container of every pod, current and previous. This covers the
# operator, simplyblock-webappapi, each simplyblock-tasks container, and probe pods.
# One "<pod> <container>" pair per line, so nothing depends on word splitting.
"${KUBECTL}" -n "${NS}" get pods -o go-template='{{range .items}}{{$p := .metadata.name}}{{range .spec.initContainers}}{{$p}} {{.name}}{{"\n"}}{{end}}{{range .spec.containers}}{{$p}} {{.name}}{{"\n"}}{{end}}{{end}}' 2>/dev/null \
| while read -r pod c; do
    [ -n "${c}" ] || continue
    run "${DIR}/logs/${pod}__${c}.log" "${KUBECTL}" -n "${NS}" logs "${pod}" -c "${c}" --timestamps
    if "${KUBECTL}" -n "${NS}" logs "${pod}" -c "${c}" --previous --timestamps \
        >"${DIR}/logs/${pod}__${c}.previous.log" 2>/dev/null; then
      printf '  %-60s ok\n' "logs/${pod}__${c}.previous.log"
    else
      rm -f "${DIR}/logs/${pod}__${c}.previous.log"
    fi
  done

# Package.
if command -v zip >/dev/null 2>&1; then
  (cd "${OUT_PARENT}" && zip -qr "${NAME}.zip" "${NAME}") && rm -rf "${DIR}"
  echo "wrote ${OUT_PARENT}/${NAME}.zip"
else
  tar -C "${OUT_PARENT}" -czf "${OUT_PARENT}/${NAME}.tar.gz" "${NAME}" && rm -rf "${DIR}"
  echo "zip not found; wrote ${OUT_PARENT}/${NAME}.tar.gz"
fi
