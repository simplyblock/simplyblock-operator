#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for kubectl-simplyblock-events against a stub kubectl, so no
# cluster is needed. Lives beside the script it covers; run it directly.
#
# The stub logs every call it receives, which is how the cases check that the
# view only ever reads. It answers from a per-case directory of fixtures:
#   events.tsv      the namespace's events, as the script's template prints them
#   parents.tsv     kind, name, parent kind, parent name of nodes, devices, pools
#   namespace       the namespace of the kubeconfig's current context
# A stub `date` holds the time still, at 2026-12-23T12:00:00Z.
set -uo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/kubectl-simplyblock-events"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

mkdir "$WORK/bin"
cat > "$WORK/bin/kubectl" <<'EOF'
#!/usr/bin/env bash
echo "$*" >> "$STUB_LOG"
case "$1 $2" in
  "config view")
    [[ -f "$STUB_DIR/namespace" ]] && cat "$STUB_DIR/namespace"
    exit 0 ;;
  "get events")
    if [[ -n "${STUB_FAIL_EVENTS:-}" ]]; then
      echo 'Error from server (Forbidden): events is forbidden' >&2
      exit 1
    fi
    [[ -f "$STUB_DIR/events.tsv" ]] && cat "$STUB_DIR/events.tsv"
    exit 0 ;;
  "get storagenodes.storage.simplyblock.io")
    if [[ -n "${STUB_NO_NODES:-}" ]]; then
      echo 'error: the server does not have a resource type "storagenodes"' >&2
      exit 1
    fi
    awk -F'\t' '$1 == "StorageNode"' "$STUB_DIR/parents.tsv"; exit 0 ;;
  "get storagedevices.storage.simplyblock.io")
    awk -F'\t' '$1 == "StorageDevice"' "$STUB_DIR/parents.tsv"; exit 0 ;;
  "get storagepools.storage.simplyblock.io")
    awk -F'\t' '$1 == "StoragePool"' "$STUB_DIR/parents.tsv"; exit 0 ;;
esac
echo "stub: unexpected $*" >&2
exit 1
EOF
cat > "$WORK/bin/date" <<'EOF'
#!/usr/bin/env bash
# 2026-12-23T12:00:00Z
echo 1798027200
EOF
chmod +x "$WORK/bin/kubectl" "$WORK/bin/date"

FAILED=0
fail() { echo "FAIL $CASE: $*"; FAILED=1; }

API="storage.simplyblock.io/v1alpha2"
BRIDGE="simplyblock.io/control-plane-bridge"

# event appends one event to the case's fixtures, in the template's columns:
# time, type, reason, kind, name, API version, namespace, component, control
# plane level, count, related, message.
event() {
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$@" >> "$WORK/$CASE_ID/events.tsv"
}

# install writes the objects of one cluster: two nodes, a device on the first,
# a pool.
install() {
  printf '%s\t%s\t%s\t%s\n' \
    StorageNode vm02 StorageCluster prod \
    StorageNode vm03 StorageCluster prod \
    StorageDevice vm02-d1 StorageNode vm02 \
    StoragePool pool1 StorageCluster prod > "$WORK/$CASE_ID/parents.tsv"
}

# outage writes an hour in which vm02 went offline and came back, its device
# failed and stayed failed, the cluster was degraded meanwhile, and the control
# plane logged an I/O error and a volume event.
outage() {
  event 2026-12-23T11:00:00Z Warning NodeOffline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"node went offline"'
  event 2026-12-23T11:00:05Z Warning ClusterDegraded StorageCluster prod "$API" simplyblock storagecluster-controller "" "" "" '"cluster is degraded"'
  event 2026-12-23T11:00:07.250000Z Warning DeviceFailed StorageDevice vm02-d1 "$API" simplyblock storagedevice-controller "" "" "" '"device failed"'
  event 2026-12-23T11:01:00.500000Z Warning ControlPlaneDistrError StorageNode vm02 "$API" simplyblock "$BRIDGE" Critical 14 "" '"distr error\nid=abc"'
  event 2026-12-23T11:07:30Z Normal NodeOnline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"node is online"'
  event 2026-12-23T11:08:00Z Normal ClusterRecovered StorageCluster prod "$API" simplyblock storagecluster-controller "" "" "" '"cluster recovered"'
  event 2026-12-23T11:20:00Z Normal PoolCreated StoragePool pool1 "$API" simplyblock storagepool-controller "" "" "" '"pool created"'
  event 2026-12-23T11:30:00Z Warning ControlPlaneLvolIoError PersistentVolumeClaim data-0 v1 apps "$BRIDGE" Error "" "" '"volume I/O error"'
  # Not simplyblock's: a pod of the namespace.
  event 2026-12-23T11:40:00Z Warning BackOff Pod some-pod v1 simplyblock kubelet "" 3 "" '"Back-off restarting"'
}

# view runs the script in the case directory. It sets OUT, STATUS and CALLS.
view() {
  local dir="$WORK/$CASE_ID"
  : > "$dir/calls"
  OUT="$(cd "$dir" && PATH="$WORK/bin:$PATH" STUB_DIR="$dir" STUB_LOG="$dir/calls" \
    "${EVENTS_BASH:-bash}" "$SCRIPT" "$@" 2>&1)"
  STATUS=$?
  CALLS="$dir/calls"
}

new_case() {
  CASE="$1"
  CASE_ID="case$((++CASES))"
  mkdir -p "$WORK/$CASE_ID"
  : > "$WORK/$CASE_ID/events.tsv"
  install
}
CASES=0

has() { grep -qF -- "$1" <<<"$OUT" || fail "the output lacks: $1"; }
lacks() { ! grep -qF -- "$1" <<<"$OUT" || fail "the output has: $1"; }
# line_of prints the 1-based line of the first output line holding its argument.
line_of() { grep -nF -- "$1" <<<"$OUT" | head -1 | cut -d: -f1; }

new_case "the events of every simplyblock object are one view, nested by object"
outage
view -n simplyblock
[[ $STATUS -eq 0 ]] || fail "exit $STATUS: $OUT"
# The operator's events and the control plane's, in one list.
has "NodeOffline"; has "ControlPlaneDistrError"; has "DeviceFailed"; has "PoolCreated"
has "operator"; has "control-plane"
# Another component's event on another kind of object is not simplyblock's.
lacks "BackOff"
# A cluster, then its nodes, then a node's devices, each a step further in.
grep -qx "StorageCluster/prod" <<<"$OUT" || fail "the cluster is not at the top"
grep -qx "  StorageNode/vm02" <<<"$OUT" || fail "the node is not under its cluster"
grep -qx "    StorageDevice/vm02-d1" <<<"$OUT" || fail "the device is not under its node"
grep -qx "  StoragePool/pool1" <<<"$OUT" || fail "the pool is not under its cluster"
[[ "$(line_of 'StorageCluster/prod')" -lt "$(line_of '  StorageNode/vm02')" ]] || fail "the node is listed before its cluster"
[[ "$(line_of '  StorageNode/vm02')" -lt "$(line_of '    StorageDevice/vm02-d1')" ]] || fail "the device is listed before its node"
# A node with no event is not listed.
lacks "StorageNode/vm03"
# An object that is part of no cluster is listed after them.
grep -qx "PersistentVolumeClaim/data-0" <<<"$OUT" || fail "the claim is not at the top level"
[[ "$(line_of 'StorageCluster/prod')" -lt "$(line_of 'PersistentVolumeClaim/data-0')" ]] || fail "the claim is listed before the cluster"

new_case "a failure is shown with the event that ended it"
outage
view -n simplyblock
has "NodeOffline  [ended after 7m30s by NodeOnline]"
has "ClusterDegraded  [ended after 7m55s by ClusterRecovered]"
# The event that ended a failure is told on the failure's line, not twice.
[[ "$(grep -c 'NodeOnline' <<<"$OUT")" -eq 1 ]] || fail "NodeOnline is listed on its own as well"
lacks "node is online"
# A failure nothing ended is open, for as long as it has lasted.
has "DeviceFailed  [open for 59m53s]"
# An event that is no failure has no state.
has "PoolCreated  [-]"

new_case "an event that ends nothing is listed as itself"
event 2026-12-23T11:50:00Z Normal NodeOnline StorageNode vm03 "$API" simplyblock storagenode-controller "" "" "" '"node is online"'
view -n simplyblock
has "NodeOnline  [-]  node is online"

new_case "one recovery ends every failure of its object it is the end of"
event 2026-12-23T11:00:00Z Warning NodeOffline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"offline"'
event 2026-12-23T11:02:00Z Warning NodeFailed StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"failed"'
event 2026-12-23T11:02:30Z Warning NodeOffline StorageNode vm03 "$API" simplyblock storagenode-controller "" "" "" '"offline"'
event 2026-12-23T11:10:00Z Normal NodeOnline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"online"'
view -n simplyblock
has "NodeOffline  [ended after 10m by NodeOnline]"
has "NodeFailed  [ended after 8m by NodeOnline]"
# Another node's recovery ends nothing of this one.
has "NodeOffline  [open for 57m30s]"

new_case "a device whose state went unknown with its node, and a driver short of plugins, end too"
# Both were seen unpaired on a live cluster: a node that goes offline takes
# its devices to DeviceStateUnknown, and the CSI driver to DriverDegraded.
event 2026-12-23T11:00:00Z Warning DeviceStateUnknown StorageDevice vm02-d1 "$API" simplyblock storagedevice-controller "" "" "" '"state unknown"'
event 2026-12-23T11:01:15Z Normal DeviceOnline StorageDevice vm02-d1 "$API" simplyblock storagedevice-controller "" "" "" '"online"'
event 2026-12-23T11:00:10Z Warning DriverUnavailable SimplyblockDriver simplyblock "$API" simplyblock driver "" "" "" '"controller not running"'
event 2026-12-23T11:00:20Z Warning DriverDegraded SimplyblockDriver simplyblock "$API" simplyblock driver "" 2 "" '"3 of 4"'
event 2026-12-23T11:01:20Z Normal DriverReady SimplyblockDriver simplyblock "$API" simplyblock driver "" "" "" '"4 of 4"'
event 2026-12-23T11:30:00Z Warning DriverDegraded SimplyblockDriver simplyblock "$API" simplyblock driver "" "" "" '"3 of 4 again"'
view -n simplyblock
has "DeviceStateUnknown  [ended after 1m15s by DeviceOnline]"
has "DriverUnavailable  [ended after 1m10s by DriverReady]"
has "DriverDegraded (x2)  [ended after 1m by DriverReady]"
has "DriverDegraded  [open for 30m]"

new_case "a recovery does not end a failure that came after it"
event 2026-12-23T11:00:00Z Normal NodeOnline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"online"'
event 2026-12-23T11:05:00Z Warning NodeOffline StorageNode vm02 "$API" simplyblock storagenode-controller "" "" "" '"offline"'
view -n simplyblock
has "NodeOffline  [open for 55m]"

new_case "the events are filtered by criticality"
outage
view -n simplyblock --level warning
has "NodeOffline"; has "ControlPlaneDistrError"; has "ControlPlaneLvolIoError"
lacks "PoolCreated"
# A failure below nothing is still told with its end, which is itself below the level.
has "NodeOffline  [ended after 7m30s by NodeOnline]"
view -n simplyblock --level error
has "ControlPlaneDistrError"; has "ControlPlaneLvolIoError"
lacks "NodeOffline"; lacks "DeviceFailed"
view -n simplyblock --level critical
has "ControlPlaneDistrError"
lacks "ControlPlaneLvolIoError"

new_case "the control plane's level is the event's, and the type stands in without one"
event 2026-12-23T11:00:00Z Warning ControlPlaneOld StorageNode vm02 "$API" simplyblock "$BRIDGE" "" "" "" '"from an operator that kept no level"'
event 2026-12-23T11:01:00Z Warning ControlPlaneNew StorageNode vm02 "$API" simplyblock "$BRIDGE" Critical "" "" '"with its level"'
view -n simplyblock --flat
grep -q "warning .*ControlPlaneOld" <<<"$OUT" || fail "an event with no level is not a warning by its type"
grep -q "critical .*ControlPlaneNew" <<<"$OUT" || fail "the control plane's level is not shown"

new_case "the events are filtered by age"
outage
view -n simplyblock --since 45m
has "PoolCreated"; has "ControlPlaneLvolIoError"
lacks "ControlPlaneDistrError"
# A failure from before that ended since is part of what happened since.
view -n simplyblock --since 53m
has "NodeOffline  [ended after 7m30s by NodeOnline]"
view -n simplyblock --since 50m
lacks "NodeOffline"

new_case "only the failures nothing ended"
outage
view -n simplyblock --unresolved
has "DeviceFailed  [open for 59m53s]"
lacks "NodeOffline"; lacks "ClusterDegraded"; lacks "PoolCreated"; lacks "ControlPlaneDistrError"
# What it is nested under is still named.
grep -qx "  StorageNode/vm02" <<<"$OUT" || fail "the open failure is not under its node"

new_case "one list in order of time"
outage
view -n simplyblock --flat
[[ $STATUS -eq 0 ]] || fail "exit $STATUS: $OUT"
grep -q "^2026-12-23 11:00:00Z  warning   operator       StorageNode/vm02  NodeOffline" <<<"$OUT" || fail "the first line is not the first event: $(head -1 <<<"$OUT")"
[[ "$(line_of 'NodeOffline')" -lt "$(line_of 'DeviceFailed')" ]] || fail "not in order of time"
[[ "$(line_of 'DeviceFailed')" -lt "$(line_of 'ControlPlaneDistrError')" ]] || fail "not in order of time"
[[ "$(line_of 'ControlPlaneDistrError')" -lt "$(line_of 'PoolCreated')" ]] || fail "not in order of time"
! grep -qx "StorageCluster/prod" <<<"$OUT" || fail "the flat list has an object heading"

new_case "an event seen more than once says how often, and a message stays one line"
outage
view -n simplyblock
has "ControlPlaneDistrError (x14)"
has "distr error id=abc"
[[ "$(grep -c 'id=abc' <<<"$OUT")" -eq 1 ]] || fail "the message is split"

new_case "the related object is named"
event 2026-12-23T11:00:00Z Normal DeviceRemoved StorageNode vm02 "$API" simplyblock storagedevice-controller "" "" StorageDevice/vm02-d1 '"removed"'
view -n simplyblock
has "DeviceRemoved  [-]  with StorageDevice/vm02-d1  removed"

new_case "all namespaces names the namespace of what is in none of the install's"
outage
view -A
[[ $STATUS -eq 0 ]] || fail "exit $STATUS: $OUT"
grep -q -- "get events --all-namespaces" "$CALLS" || fail "the events were not read from every namespace"
has "PersistentVolumeClaim/data-0 (apps)"
grep -qx "  StorageNode/vm02" <<<"$OUT" || fail "the node is not nested with -A"

new_case "the namespace defaults to the context's, then to simplyblock"
outage
echo storage > "$WORK/$CASE_ID/namespace"
view
grep -q -- "get events -n storage " "$CALLS" || fail "the context's namespace was not used"
rm "$WORK/$CASE_ID/namespace"
view
grep -q -- "get events -n simplyblock " "$CALLS" || fail "the default namespace was not used"

new_case "it only reads"
outage
view -n simplyblock
view -A --level warning --since 1h --unresolved --flat
if grep -vE '^(get|config view) ' "$CALLS" | grep -q .; then
  fail "a call that is no read: $(grep -vE '^(get|config view) ' "$CALLS" | head -1)"
fi
! grep -qi secret "$CALLS" || fail "a Secret was read"

new_case "a namespace with no simplyblock events says so"
event 2026-12-23T11:40:00Z Warning BackOff Pod some-pod v1 simplyblock kubelet "" 3 "" '"Back-off"'
view -n simplyblock
[[ $STATUS -eq 0 ]] || fail "exit $STATUS: $OUT"
[[ "$OUT" == "No events of simplyblock objects." ]] || fail "got: $OUT"
outage
view -n simplyblock --since 1m
[[ "$OUT" == "No events match." ]] || fail "got: $OUT"

new_case "a kind that cannot be read leaves its objects at the top"
outage
STUB_NO_NODES=1 view -n simplyblock
[[ $STATUS -eq 0 ]] || fail "exit $STATUS: $OUT"
has "note: could not read the storagenodes"
grep -qx "StorageNode/vm02" <<<"$OUT" || fail "the node's events are lost"
has "NodeOffline"

new_case "events that cannot be read fail the command"
STUB_FAIL_EVENTS=1 view -n simplyblock
[[ $STATUS -eq 1 ]] || fail "exit $STATUS, want 1"
has "could not read the events"

new_case "arguments are checked before the cluster is asked"
view --level notice
[[ $STATUS -eq 2 ]] || fail "an unknown level: exit $STATUS"
has "unknown level: notice"
view --since yesterday
[[ $STATUS -eq 2 ]] || fail "an unreadable duration: exit $STATUS"
view -n simplyblock -A
[[ $STATUS -eq 2 ]] || fail "-n with -A: exit $STATUS"
view --frobnicate
[[ $STATUS -eq 2 ]] || fail "an unknown argument: exit $STATUS"
[[ ! -s "$CALLS" ]] || fail "the cluster was asked: $(head -1 "$CALLS")"
view --help
[[ $STATUS -eq 0 ]] || fail "--help: exit $STATUS"
has "Usage: kubectl simplyblock events"

if [[ $FAILED -eq 0 ]]; then
  echo "ok: $CASES cases"
fi
exit $FAILED
