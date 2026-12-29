#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Measures what one simplyblock volume does on its own, outside the Level 3
# harness, so a latency result there can be taken apart: per volume, 4K random
# read and write over a sweep of queue depths and job counts, with the volume's
# primary storage node on the consuming worker (local) or on another (remote),
# and then every volume at once for the cluster's total.
#
# It lives beside the level runners because it answers their questions
# (Level 3's TR-STOR-002 holds p99 latency under load to 3 ms) on the same
# clusters, and like them it runs against the cluster KUBECONFIG points at and
# removes what it creates when it exits.
#
# One pod per worker, pinned with a node selector so WaitForFirstConsumer
# claims bind there, holds two raw block volumes of the class under test. Each
# volume is written once from end to end before anything is measured: a read
# of a block never written is answered without touching a drive, and measures
# nothing. Which storage node a volume's primary landed on is read from the
# control plane; the placement is the control plane's own.
#
# Usage:
#   KUBECONFIG=/abs/path ./single-volume.sh
#
# Environment:
#   KUBECONFIG     required; a cluster-admin kubeconfig
#   STORAGE_CLASS  the class under test (default: the one class whose provisioner
#                  is csi.simplyblock.io)
#   VOLUME_SIZE    per volume (default 50Gi)
#   RUNTIME        seconds per measurement, after 5 of ramp (default 20)
#   FIO_IMAGE      an image whose package manager installs fio
#                  (default quay.io/fedora/fedora:41)
#   RESULTS_DIR    where bench-<UTC time>/ goes (default: results/ next to this script)
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NAMESPACE="simplyblock-bench"
VOLUME_SIZE="${VOLUME_SIZE:-50Gi}"
RUNTIME="${RUNTIME:-20}"
FIO_IMAGE="${FIO_IMAGE:-quay.io/fedora/fedora:41}"
OUT="${RESULTS_DIR:-$SCRIPT_DIR/results}/bench-$(date -u +%Y%m%dT%H%M%SZ)"

if [[ -z "${KUBECONFIG:-}" || ! -r "$KUBECONFIG" ]]; then
  echo "KUBECONFIG must name a readable kubeconfig" >&2
  exit 2
fi
command -v oc >/dev/null || { echo "oc is not on PATH" >&2; exit 2; }

# shellcheck source=../lib/classes.sh
source "$SCRIPT_DIR/../lib/classes.sh"
# shellcheck source=../lib/environment.sh
source "$SCRIPT_DIR/../lib/environment.sh"
if [[ -z "${STORAGE_CLASS:-}" ]]; then
  STORAGE_CLASS="$(find_class storageclass provisioner)" || { echo "set STORAGE_CLASS" >&2; exit 2; }
fi
API_POD="$(oc get pods -n "${SIMPLYBLOCK_NAMESPACE:-simplyblock}" -o name | grep -m1 webappapi)"
[[ -n "$API_POD" ]] || { echo "no management API pod in namespace simplyblock" >&2; exit 2; }

mkdir -p "$OUT"
{
  echo "OpenShift:      $(oc get clusterversion version -o jsonpath='{.status.desired.version}')"
  echo "workers:        $(worker_os | paste -sd';' -)"
  echo "THP:            $(worker_thp)"
  echo "SMT:            $(worker_smt)"
  echo "simplyblock:    $(simplyblock_install)"
  echo "storage class:  $STORAGE_CLASS"
  echo "volume size:    $VOLUME_SIZE, prefilled"
  echo "runtime:        ${RUNTIME}s per measurement"
} | tee "$OUT/run-info.txt"

cleanup() { oc delete namespace "$NAMESPACE" --ignore-not-found --wait=false >/dev/null 2>&1 || true; }
trap cleanup EXIT

# A previous run deletes its namespace without waiting.
oc wait --for=delete "namespace/$NAMESPACE" --timeout=10m >/dev/null 2>&1 || true
oc create namespace "$NAMESPACE" >/dev/null
oc -n "$NAMESPACE" create serviceaccount bench >/dev/null
# fio opens the raw block devices as root.
oc adm policy add-scc-to-user privileged -z bench -n "$NAMESPACE" >/dev/null

i=0
for worker in $(oc get nodes -l node-role.kubernetes.io/worker -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); do
  i=$((i + 1))
  oc -n "$NAMESPACE" apply -f - >/dev/null <<EOF
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: w$i-a}
spec: {accessModes: [ReadWriteOnce], volumeMode: Block, storageClassName: $STORAGE_CLASS, resources: {requests: {storage: $VOLUME_SIZE}}}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: w$i-b}
spec: {accessModes: [ReadWriteOnce], volumeMode: Block, storageClassName: $STORAGE_CLASS, resources: {requests: {storage: $VOLUME_SIZE}}}
---
apiVersion: v1
kind: Pod
metadata: {name: w$i}
spec:
  serviceAccountName: bench
  nodeSelector: {kubernetes.io/hostname: $worker}
  containers:
  - name: fio
    image: $FIO_IMAGE
    command: [sh, -c, "dnf -y -q install fio >/tmp/dnf.log 2>&1 && touch /tmp/ready; sleep infinity"]
    securityContext: {privileged: true, runAsUser: 0}
    volumeDevices:
    - {name: a, devicePath: /dev/vol-a}
    - {name: b, devicePath: /dev/vol-b}
  volumes:
  - {name: a, persistentVolumeClaim: {claimName: w$i-a}}
  - {name: b, persistentVolumeClaim: {claimName: w$i-b}}
EOF
done

echo "waiting for the pods and fio"
for pod in $(oc -n "$NAMESPACE" get pods -o name); do
  oc -n "$NAMESPACE" wait "$pod" --for=condition=Ready --timeout=15m >/dev/null
  until oc -n "$NAMESPACE" exec "${pod#pod/}" -- test -f /tmp/ready 2>/dev/null; do sleep 5; done
done

# The storage node serving each volume as primary, against the worker of the
# pod that uses it. sbctl prints the volume as a table with a hostname row.
: >"$OUT/volumes.txt"
for claim in $(oc -n "$NAMESPACE" get pvc -o name); do
  claim="${claim#*/}"
  pv="$(oc -n "$NAMESPACE" get pvc "$claim" -o jsonpath='{.spec.volumeName}')"
  lvol="$(oc get pv "$pv" -o jsonpath='{.spec.csi.volumeHandle}' | awk -F: '{print $NF}')"
  pod="${claim%-*}"
  worker="$(oc -n "$NAMESPACE" get pod "$pod" -o jsonpath='{.spec.nodeName}')"
  oc exec -n "${SIMPLYBLOCK_NAMESPACE:-simplyblock}" "${API_POD#pod/}" -c webappapi -- \
    sbctl lvol get "$lvol" >"$OUT/lvol-$claim.txt" 2>&1 || true
  primary="$(awk -F'|' '$2 ~ /^ hostname / {gsub(/ /, "", $3); print $3}' "$OUT/lvol-$claim.txt")"
  where=remote
  [[ "${primary%_*}" == "${worker%%.*}" ]] && where=local
  echo "$claim $pod $worker $primary $where" | tee -a "$OUT/volumes.txt"
done

echo "prefilling every volume"
for pod in $(oc -n "$NAMESPACE" get pods -o name); do
  for dev in a b; do
    oc -n "$NAMESPACE" exec "${pod#pod/}" -- fio --name=fill --filename="/dev/vol-$dev" --direct=1 \
      --ioengine=libaio --rw=write --bs=1M --iodepth=32 --size=100% --output-format=json \
      >"$OUT/fill-${pod#pod/}-$dev.json" 2>/dev/null &
  done
done
wait

# measure prints one line per measurement: the side the workload drives, its
# IOPS, and its completion latency.
measure() { # pod device rw queue-depth jobs label
  oc -n "$NAMESPACE" exec "$1" -- fio --name=t --filename="$2" --direct=1 --ioengine=libaio \
    --rw="$3" --bs=4k --iodepth="$4" --numjobs="$5" --group_reporting --time_based \
    --runtime="$RUNTIME" --ramp_time=5 --output-format=json 2>/dev/null |
    python3 -I -c '
import json, sys
job = json.load(sys.stdin)["jobs"][0]
side = job["read"] if job["read"]["iops"] > job["write"]["iops"] else job["write"]
pct = side["clat_ns"]["percentile"]
print("%-16s %-9s qd=%-3s jobs=%s iops=%8d avg=%6.2fms p50=%6.2fms p99=%6.2fms" % (
    sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4], side["iops"], side["clat_ns"]["mean"] / 1e6,
    pct["50.000000"] / 1e6, pct["99.000000"] / 1e6))' "$6" "$3" "$4" "$5"
}

echo "one volume at a time"
while read -r claim pod _worker _primary where; do
  for rw in randread randwrite; do
    for depth in 1 32 128; do
      for jobs in 1 4; do
        measure "$pod" "/dev/vol-${claim##*-}" "$rw" "$depth" "$jobs" "$claim($where)" | tee -a "$OUT/sweep.txt"
      done
    done
  done
done <"$OUT/volumes.txt"

echo "every volume at once: 4K random read and write, queue depth 64, 4 jobs each"
for pod in $(oc -n "$NAMESPACE" get pods -o name); do
  for dev in a b; do
    oc -n "$NAMESPACE" exec "${pod#pod/}" -- fio --name=t --filename="/dev/vol-$dev" --direct=1 \
      --ioengine=libaio --rw=randrw --bs=4k --iodepth=64 --numjobs=4 --group_reporting --time_based \
      --runtime=30 --ramp_time=5 --output-format=json >"$OUT/all-${pod#pod/}-$dev.json" 2>/dev/null &
  done
done
wait
python3 -I - "$OUT" <<'PY' | tee -a "$OUT/sweep.txt"
import glob, json, sys
total = 0
for path in sorted(glob.glob(sys.argv[1] + "/all-*.json")):
    job = json.load(open(path))["jobs"][0]
    iops = job["read"]["iops"] + job["write"]["iops"]
    total += iops
    print("%-16s iops=%8d read p99=%6.2fms write p99=%6.2fms" % (
        path.rsplit("/", 1)[1][4:-5], iops,
        job["read"]["clat_ns"]["percentile"]["99.000000"] / 1e6,
        job["write"]["clat_ns"]["percentile"]["99.000000"] / 1e6))
print("cluster total iops=%d" % total)
PY
echo "results: $OUT"
