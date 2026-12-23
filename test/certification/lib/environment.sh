# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Describes what a certification run ran on, for the run-info.txt of every
# level's runner, which source this file. A submission is made per worker
# operating system (RHCOS 9 and RHCOS 10) and per simplyblock release, so a
# result has to say both.

# worker_os prints each distinct OS image and kernel of the workers, with the
# number of workers that run it, one per line.
worker_os() {
  oc get nodes -l node-role.kubernetes.io/worker \
    -o jsonpath='{range .items[*]}{.status.nodeInfo.osImage}, kernel {.status.nodeInfo.kernelVersion}{"\n"}{end}' |
    sort | uniq -c | sed -E 's/^ *([0-9]+) (.*)$/\2 (\1 workers)/'
}

# worker_thp prints whether a MachineConfig turns transparent huge pages off on
# the workers (aws/cluster.sh and the lab both name it 99-worker-disable-thp).
worker_thp() {
  if oc get machineconfig 99-worker-disable-thp >/dev/null 2>&1; then
    echo "off (MachineConfig 99-worker-disable-thp)"
  else
    echo "kernel default"
  fi
}

# worker_smt prints whether a MachineConfig boots the workers with one thread
# per core (aws/cluster.sh names it 99-worker-nosmt).
worker_smt() {
  if oc get machineconfig 99-worker-nosmt >/dev/null 2>&1; then
    echo "off (MachineConfig 99-worker-nosmt)"
  else
    echo "on"
  fi
}

# simplyblock_install prints how simplyblock is installed: the operator's
# ClusterServiceVersion and catalog for an OLM install, the chart otherwise, and
# the operator image either way.
simplyblock_install() {
  local ns="${SIMPLYBLOCK_NAMESPACE:-simplyblock}" csv source image="" label
  # The chart labels the operator's Deployment app=, the bundle
  # app.kubernetes.io/name=.
  for label in app=simplyblock-operator app.kubernetes.io/name=simplyblock-operator; do
    [[ -n "$image" ]] && break
    image="$(oc get deployment -n "$ns" -l "$label" \
      -o jsonpath='{.items[0].spec.template.spec.containers[0].image}' 2>/dev/null || true)"
  done
  csv="$(oc get subscriptions.operators.coreos.com -n "$ns" \
    -o jsonpath='{.items[0].status.installedCSV}' 2>/dev/null || true)"
  if [[ -n "$csv" ]]; then
    source="$(oc get subscriptions.operators.coreos.com -n "$ns" -o jsonpath='{.items[0].spec.source}')"
    echo "OLM, $csv from $source${image:+, $image}"
  else
    echo "Helm${image:+, $image}"
  fi
}
