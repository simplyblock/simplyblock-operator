# Design Document: Why the SPDK Process Ended

**Status:** Phases 1 to 4 implemented (simplyblock/ultra#255,
simplyblock/sbcli#1787, and the operator side in this PR), not yet built or
live-tested. Phase 5: the backtrace of a hung process (simplyblock/sbcli#1787)
and the structured abort reason (simplyblock/ultra#255) implemented; the records
stay on the workers rather than in the support bundle (§13, decided)
**Author:** geoffrey1330
**Date:** 2026-12-09
**Origin:** [`event-audit.md`](../event-audit.md), deferred from
[`design-control-plane-event-bridge.md`](design-control-plane-event-bridge.md)
**Touches:** ultra (launcher, image), sbcli (SNodeAPI, control plane), operator

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [How the Process Ends, and What Each End Leaves](#3-how-the-process-ends-and-what-each-end-leaves)
4. [What Is Lost Today](#4-what-is-lost-today)
5. [Architecture](#5-architecture)
    - [5.1 Where an End Is Kept](#51-where-an-end-is-kept)
6. [Data Plane Changes (ultra)](#6-data-plane-changes-ultra)
7. [Capture (SNodeAPI)](#7-capture-snodeapi)
8. [Classification and the Record (control plane)](#8-classification-and-the-record-control-plane)
9. [The Operator: Status, Event, Core Analysis](#9-the-operator-status-event-core-analysis)
10. [Alternatives Considered](#10-alternatives-considered)
11. [Testing](#11-testing)
    - [11.1 Live run, cluster_81, 2026-12-10](#111-live-run-cluster_81-2026-12-10)
    - [11.2 Live run, cluster_81, 2026-12-11](#112-live-run-cluster_81-2026-12-11)
12. [Implementation Phases](#12-implementation-phases)
13. [Open Questions](#13-open-questions)

---

## 1. Background

When the SPDK process of a storage node ends, the node goes offline and the
auto-restart brings it back. What nobody can say afterwards is why it ended.
The pod that held the answer is deleted by the restart, together with its
container status and its log, and the only trace left is a status change with
no reason.

Support needs that reason, sorted by the blueprint already used to triage SPDK
issues:

```
SELF-ABORT
   FAILED-IO ABORT BY LVSTORE
      UNRECOVERABLE STRIPE
      UNABLE TO PLACE DATA
      JCERR
      TIMEOUT
      OTHER
   ABORT BY JC ITSELF
      JCERR (heartbeat, ...)
SEG-FAULT
   STACK TRACE
KILLED BY SNODEAPI
   HANGING RPC?
   RESTART ISSUE (TIMEOUTS IN PORT BLOCK PHASE, WORKER ISSUE, ...)
KILLED BY KUBERNETES (OOM)
   KUBERNETES EVENT (OOM, CPU)
```

Memory exhaustion and buffer-pool exhaustion are part of the same triage. Most
of them do not end the process (§3.4), so they are reported as signs found
before the end, not as a way it ended.

## 2. Goals and Non-Goals

### Goals

- Every end of an SPDK process leaves a record: how it ended, when, on which
  image, the evidence the verdict rests on, and the last few thousand log lines.
- The record sorts the end into the blueprint above, from evidence the process
  and Kubernetes already produce. No SPDK change is needed for the first
  version (§6.2 makes it sharper later).
- A kill by SNodeAPI says which control-plane decision asked for it.
- A segfault gets a stack trace. The operator runs a Job from the exact image
  that crashed, which carries the matching binary and symbols, and runs gdb
  over the core.
- The record is visible where people look: on the StorageNode (status and
  event), through the control-plane API and CLI, and in the support bundle.

### Non-Goals

- Preventing crashes or changing the restart policy.
- Shipping full SPDK logs. Graylog stays where it is deployed; this design keeps
  the tail around the end, which is what triage needs.
- Changing the host's `kernel.core_pattern`. It is host-wide, and a customer's
  host may already route cores elsewhere (§6.3, §13).

## 3. How the Process Ends, and What Each End Leaves

All line references are to `ultra` main (68143402) unless they name the SPDK
fork (`simplyblock/spdk`, branch `new_md_journal`, which the image builds from:
`docker/Dockerfile:139-151`).

### 3.1 Self-abort

Every deliberate abort ends in `abort()`, so the process dies of **SIGABRT**
and the kernel writes a core. There are two entry points, and each prints a
fixed line just before the abort. The line before that names the cause.

**Abort by the JC.** The JC calls `spdk_abort_node()` (SPDK fork
`lib/lvol/lvol.c:4179`), which logs
`Failed to recover the state of remote bdevs due to distrib-level functionality.`
then `Forcing application shutdown via abort.` and aborts. What comes before it
says why:

| Cause | Line before the abort | Where |
|---|---|---|
| JCERR | `JC on jm_vuid= %d goes into error mode(JCERR) ...` then `JC will abort the node` | `alg_journal.cpp:9392`, `:9417` |
| JC thread hang (> 4 s) | `JC thread was hanging, dt= %.3f ms` then `JC aborts the node` | `alg_journal.cpp:2140-2141` |
| Two-node stall (> lease TTL) | `HA node stalled for %llu ms (> lease TTL %u ms): aborting` | `alg_two_node_ha.cpp:253` |
| Network outage (JMs lost), images before ultra main of 2026-12-07 | `JC aborts the node due to network outage` | `alg_journal.cpp:2410` (old) |
| Prolonged outage (> 15 s) | `JC aborts the node due to prolonged network outage dt=%.3f ms` | `alg_journal.cpp:2422` |

The first row is gone from current images. Since ki37 (2026-12-07: a peer's
NVMe-oF target held during a group snapshot made every node of the site abort),
the JC no longer aborts at the first sign of an outage. It logs
`JC detected a network outage` (with the count of disconnected JMs), drops leadership, logs
`JC aborts the node if the outage lasts %d ms`, and waits. Only an outage longer
than `c_jc_dt_ms_network_outage_abort_node` (15 s) aborts the node, as
`prolonged_network_outage`. Before that change the prolonged branch could not
run, since the first check had already aborted. The classifier keeps
`network_outage` for nodes on older images.

**Failed-IO abort by the lvstore.** A failover update of the lvstore that fails
with `-ENOTCONN`, or fails while the failover timeout has fired, logs
`Cannot update lvolstore on failover ...rc = %d`, then
`Failed to update lvolstore during failover due to distrib-level functionality.`
and `Forcing application shutdown via abort.` (SPDK fork `lib/lvol/lvol.c:3270-3277`).
The distrib lines logged before it say what the failed IO hit:

| Cause | Earlier distrib line | Where |
|---|---|---|
| Unrecoverable stripe | `DISTRIBD Unable to recover stripe vuid=...` / `DISTRIBD Unable to read stripe vuid=...` | `alg_io_split_parity2.cpp:425`, `:285`; `alg_io_split.cpp:3220` |
| Unable to place data | `Failed to find available location vuid=...` / `DISTRIBD write cannot be placed: devices out of space` | `alg_io_split.cpp:2124`, `:1842` |
| JCERR | the JCERR line above, IO failed with `err_jc__vuid_is_stopped_on_error` | `alg_journal.cpp:9384-9392` |
| Timeout | `rc` other than `-107` (the failover timeout had fired) | SPDK fork `lvol.c:3275` |
| Other | none of the above | |

**In practice this abort hardly ever fires (fork commit `0b88dd01`, seen live
2026-12-11, §11.2).** A read that fails during the update completes with its own
error, `-EIO`. The `bs_update_*` callbacks pass `-ENOTCONN` to
`bs_update_live_done`, but the blob sequence keeps the first error it recorded
(`bs_request_set_error`, `lib/blob/request.c:428`), so the `-ENOTCONN` is lost.
The distrib itself never returns `-ENOTCONN`. The other condition,
`timeout_trigger == 1`, is cleared once the lvstore has been without leadership
for 10 s (`spdk_lvs_nonleader_timeout`), which is before a takeover by IO may
start. What happens instead: `Cannot update lvolstore on failover ...rc = -5`,
the lvstore is marked failed on update, and the client IO gets EIO. The abort
remains possible only if the node is demoted again within the ~20 ms of the
update. The rules for this row stay, for builds that reach it (§13 q8).

### 3.2 Segfault and other fatal signals

There is no signal handler in either tree, so SIGSEGV (and SIGBUS, SIGILL,
SIGFPE) takes the default action: the process dies and the kernel writes a
core. Nothing about the fault reaches the log. The stack is only in the core.
That is why the core is analysed (§9.3).

The binary keeps its symbols. `bdts` is built `CMAKE_BUILD_TYPE=Debug`
(`docker/Dockerfile:189`, `-g -O2`), and the runtime stage never strips. gdb is
in the runtime image (`docker/Dockerfile:247`). The SPDK libraries are built
without `--enable-debug`, so their asserts are compiled out.

### 3.3 Killed from outside

- **By SNodeAPI.** Kubernetes mode deletes the pod with the default grace
  period (sbcli `kubernetes.py:1872-1919`). SPDK has a SIGTERM handler that
  logs `SPDK received shutdown signal — force exiting!` and calls `_exit(1)`
  (`main.cpp:52-55`), but under Kubernetes it likely never runs: PID 1 of the
  container is the `sh -c` wrapper of the pod template, a shell that ignores
  SIGTERM as PID 1. The process is then SIGKILLed when the 30 s grace period
  ends (exit 137 without `OOMKilled`), which is why `_remove_spdk_pod` waits
  10 × 3 s. To be confirmed live. Docker mode sends SIGKILL directly. Either
  way the exit status says little; the reason for the kill exists only in the
  caller (§7.2).
- **By Kubernetes.** The container status says `OOMKilled` (exit 137) for the
  cgroup OOM killer. An eviction shows on the pod as `status.reason: Evicted`.
  The pod's Events add `OOMKilling`, `Evicted`, `Killing` and similar. A CPU
  limit throttles rather than kills, so "CPU" shows up as node-pressure eviction
  or as a hang the control plane then kills (§3.3, first bullet), never as its
  own end.

### 3.4 Exhaustion: signs, not ends

None of these end the process (`ultra` side). They are worth reporting next to
whatever did end it:

| Sign | Line | Where |
|---|---|---|
| Recovery buffer allocation failing | `DISTRIBD recovery buffer allocation of ... failed (... in a row ...)` | `alg_io_split.cpp:306` |
| DMA allocation failing | `ERR spdk_zmalloc(DMA) nb=...` (stderr) | `make_rba.h:34` |
| bdev_io pool exhausted | `No memory, start to queue io for ptnonexcl.` | `ptnonexcl.c:288`, `:375` |
| State allocation failing | `DISTRIBD task_create_state_impl failed: nomem ...` | `bdev_distrib_impl.cpp:5519` |

The SPDK and DPDK messages for mempool, iobuf and hugepage exhaustion live in
the fork and are still to be listed (§13). An allocation failure at startup
surfaces as a non-zero return of `spdk_app_start` (`main.cpp:132`), which is a
fourth way to end: the process never came up.

## 4. What Is Lost Today

- **The pod.** It is a bare Pod with `restartPolicy: Never`
  (`storage_deploy_spdk.yaml.j2:27`). A process that dies leaves the pod
  `Failed`, with its container status and log still readable. The next
  `spdk_process_start` deletes it (`kubernetes.py:1529-1536`), and so does every
  kill. With it go the exit code, the signal, `OOMKilled`, the termination
  message and the log. Nothing reads any of them first.
- **The exit status.** The launcher does not `exec` bdts and ends with its
  core-moving block (`scripts/run_distr_with_ssd.sh`), so the container's exit
  code is that block's, not the process's.
- **The core.** Where it lands is the host's `core_pattern`. A plain path is
  resolved inside the container, so the launcher moving `/tmp/core.*` to
  `/etc/simplyblock` (the host's `/var/simplyblock`) does keep it. On systemd
  hosts the pattern pipes to systemd-coredump, which stores the core in the
  host's `/var/lib/systemd/coredump`, zstd-compressed. That directory is mounted
  only in Docker mode, and the launcher's `coredumpctl dump` cannot work in
  either mode: the container does not see the host's journal. Nobody looks at
  the host's directory under Kubernetes. CI found cores truncated at 1 GiB on some
  hosts (sbcli `e2e/scripts/analyze_core_dumps_k8s.sh:25-50`).
- **The reason for a kill.** `spdk_process_kill` takes only the RPC port and the
  cluster. Callers log their reason, at best, and the status change records
  `caused_by="restart_cleanup"` or nothing (sbcli survey, 2026-12-09).
- **Docker mode keeps more.** `_preserve_exited_spdk_logs` writes the last 30000
  lines plus `ExitCode`, `OOMKilled` and timestamps to
  `/etc/simplyblock/spdk-crash-logs` (`docker.py:104-132`). This design keeps
  that and gives both modes the same record.

## 5. Architecture

```
 SPDK pod (spdk-container)          SNodeAPI (DaemonSet)            control plane              operator
 ─────────────────────────          ────────────────────            ─────────────              ────────
 bdts ends ──► exit status,  ──┐
               termination msg │    before any pod delete:
 kernel ──► core on the host   └──► read container status,        collect (health-check  ──►  status.lastTermination
                                    pod events, log tail;          service, per node):       event SpdkTerminated
 caller decides to kill ─────────►  kill reason from caller;  ──►  store SpdkTermination,    segfault: Job from
                                    locate the core; classify;     event                     the crashed image,
                                    record to host disk            snode_spdk_terminated     gdb over the core
```

One rule shapes it: **evidence is read before the pod is deleted, and every
delete goes through one place.** SNodeAPI is that place for both the kill and
the delete-before-start, so capture lives there (§7). Classification runs there
too, where the log tail is, so what crosses to the control plane is a verdict and
the lines it rests on, not 5000 lines per end. The classifier is one function in
`simplyblock_core`, so the agent and the control plane share it, in both modes
(§8). The control plane collects the records, keeps them, and announces each
once. The operator owns what only Kubernetes can do from outside the node:
showing the record on the CR and running the core-analysis Job (§9).

### 5.1 Where an End Is Kept

One end is kept in six places, each for a different reader and for a different
time. The Kubernetes event is the shortest-lived; the full evidence stays on the
worker.

| Where | What it holds | How long |
|---|---|---|
| Kubernetes events (`ControlPlaneSnodeSpdkTerminated`, `SpdkCoreAnalyzed`, `SpdkCoreAnalysisFailed`) | A one-line summary per end | The API server's event TTL, 1 h by default |
| StorageNode `status.lastTermination` | The node's latest end: category, cause, detail, exit code, kill reason, image digest, core path, and the core analysis (signal, frames, output path) | Until the next end replaces it |
| Control plane, `SpdkTermination` in FDB (`sbctl sn list-spdk-terminations`, `get-spdk-termination`, `GET /api/v2/clusters/{c}/storage-nodes/{n}/spdk-terminations`) | The last ends per node: the verdict with its evidence lines and exhaustion signs, the kill reason, the core and host paths | 20 per node |
| Control-plane event log (`sbctl cluster get-logs`) | The `snode_spdk_terminated` entry of every end | The event log's own retention |
| The worker, `/var/simplyblock/spdk-terminations/<end id>/` | The raw evidence: `evidence.json` (the record and its verdict), `log.txt` (the log tail), `backtrace.txt` (a hung process's stacks), `core-analysis.txt` (the full gdb output) | 20 per node; a host path, so it survives pod and node restarts |
| The worker, the core (`/var/lib/systemd/coredump/`, or `/var/crash`) | The dump gdb reads | The host's own cleanup: systemd-tmpfiles keeps `/var/lib/systemd/coredump` for 2 weeks on Rocky 9 |

The core-analysis Job and its pod are deleted an hour after they finish
(`ttlSecondsAfterFinished`); their result is already in the StorageNode status
and in `core-analysis.txt`. The support bundle carries the StorageNode YAML,
so each node's latest end, and not the worker's files (§13, question 5).

## 6. Data Plane Changes (ultra)

### 6.1 The launcher

In `scripts/run_distr_with_ssd.sh`:

1. Keep bdts's exit status: `rc=$?` right after it, and `exit $rc` at the end, so
   the container ends with the process's status (134 for SIGABRT, 139 for
   SIGSEGV).
2. `ulimit -c unlimited` before starting bdts, so a core is written whatever the
   container runtime's default.
3. Drop `coredumpctl dump`, which cannot see the host's journal (§4). Keep the
   two moves: `/tmp/core.*` saves a core written inside the container, and
   Docker mode mounts `/var/lib/systemd/coredump`.
4. Log the effective `core_pattern` and core limit at start, so the record can
   say where to look and a missing core is explained.

`coredump_filter` stays at the kernel default. DPDK maps its hugepages shared,
and the default leaves shared hugetlb out of the core, which keeps cores small.

### 6.2 A structured abort reason (later)

Classification from the lines in §3.1 works on every image in the field. Where
the cause is known at the abort, it is now said outright: `ultra`'s
`jc_abort_node(cause, fmt, ...)` (`bdev_distrib/parts/alg_abort_reason.hpp`,
header-only) logs one line of a fixed form and then calls the SPDK fork's
existing `spdk_abort_node()`, for example

```
SB_ABORT category=jc cause=jcerr detail="jm_vuid=3 n_safe_jms=1"
```

The detail is cut to 255 bytes, with double quotes and newlines replaced, so the
line stays one line. The JC's abort sites call it with the cause
they already log: `jcerr`, `thread_hang`, `prolonged_network_outage`, and
`ha_stall` from the two-node stall. `network_outage` was a fifth until main
stopped aborting on the first outage check (§3.1); merging main into
simplyblock/ultra#255 removed that call. The
classifier prefers the line when present (rule 4); a category it does not know
reads as `self_abort`.

Two things are deliberately left out. The lvstore's failover abort keeps
`spdk_abort_node()` alone: it does not know which failed IO led there, and a line of
its own would override the distrib lines rule 5 reads that cause from. And the
line is not written to `/dev/termination-log`: a message there replaces the
kubelet's fallback, the last 80 log lines (§7.1), which carry the line and the
evidence before it.

Nothing in the SPDK fork changes: the line is printed from `ultra`, through the
fork's existing logger and abort.

### 6.3 The image

Add `zstd` to the runtime packages (`docker/Dockerfile:246`). systemd-coredump
stores cores zstd-compressed, and the analysis Job (§9.3) runs from this image.

## 7. Capture (SNodeAPI)

### 7.1 Before every delete

`_remove_spdk_pod` (sbcli `kubernetes.py:1872`) is the one place a pod is
deleted, for the kill and for the delete-before-start. Before deleting, it
reads:

- **The container status** of `spdk-container`: `state.terminated` (`exitCode`,
  `signal`, `reason`, `message`, `startedAt`, `finishedAt`), or `running` if the
  process is still up, plus `imageID`, the digest of the image that ran.
- **The pod**: `status.reason` and `status.message` (`Evicted`), `status.phase`.
- **The pod's Events**, by `involvedObject`: `OOMKilling`, `Evicted`, `Killing`,
  `BackOff`, `Unhealthy`.
- **The log tail** of `spdk-container`: the last 5000 lines. While the pod
  exists, the kubelet still serves a terminated container's log.
- **The core**: a file under the host's `/var/crash` or
  `/var/lib/systemd/coredump` named for bdts or one of its threads (`reactor_*`),
  written between `startedAt` and `finishedAt` + 60 s.

The SNodeAPI role already grants `pods` and `pods/log` (operator
`storage_node_workload.go:530-583`). It needs `list` on `events` added for the
pod's Events. The pod template sets
`terminationMessagePolicy: FallbackToLogsOnError`
(`storage_deploy_spdk.yaml.j2`), so even without the tail the container status
carries the last 80 lines of a process that failed, which is where the abort
lines are.

The tail and a JSON of the raw evidence go to the host, under
`/var/simplyblock/spdk-terminations/<id>/` (the DaemonSet mounts
`/var/simplyblock`), keeping the last 20 ends per node. The evidence goes to the
control plane (§8). The delete proceeds whatever the capture managed: a capture
failure is logged and recorded as missing evidence, never a blocked restart.

Only the pod read, and for a hung process its backtrace (§7.3), run before the
delete: at most 23 s (`spdk_termination.KILL_CAPTURE_SEC`), which the kill's
client read timeout budgets on top of the agent's 30 s wait for the pod to go
(`kill_client_kwargs`: 30 + 23 + 15 s). The events, log tail and record are read
and written in a thread of the agent after the delete, while the pod
terminates. Reading them on the request's path took a kill for a hung RPC to
about 66 s, past the client's 60 s, and the client then retried the kill while
the first still ran.

**One end, one record.** A second kill or cleanup can reach a process the first
is recording or has recorded: a kill retried after a client timeout, or a
shutdown followed by the restart's cleanup. Each end has a key, the pod's uid
with the container's restart count and start (Kubernetes) or the container id
with its start (Docker), which reads the same while the process runs, while the
pod terminates and after. The first caller to claim the key records the end;
later callers kill and delete as before and record nothing. The claims live in
the agent, the only writer of its host's records, and the records on disk are
checked too, so a restarted agent still knows what it recorded.

Docker mode writes the same layout and sends the same evidence. It records the
SPDK container only: the proxy's end is never read by the control plane.

### 7.2 The reason for a kill

`spdk_process_kill`, `spdk_process_cleanup` and `spdk_process_start` (when it
deletes an existing pod) take two optional parameters, `reason` and `detail`,
and older control planes keep working without them. Each caller passes its own:

| `reason` | Caller (sbcli) |
|---|---|
| `rpc_hang` | `storage_node_monitor.py:3054` `_abort_hung_spdk` (RPC hung ≥ 60 s while SPDK runs) |
| `restart_cleanup` | `tasks_runner_restart.py:131` `_ensure_spdk_killed` |
| `restart_abort` | `storage_node_ops.py:10895` `_abort_restart`, `:15508` `_abort_and_unblock`, `:18456` the port-fence abort, `tasks_runner_port_allow.py:623`. `detail` carries the cause, for example `port fence held 8.2s at block, over the 7.5s deadline` |
| `pre_restart` | `storage_node_ops.py:10431`, the kill before every restart |
| `add_node_abort` | `storage_node_ops.py:4483` `_abort_started_spdk` |
| `shutdown`, `removal`, `cluster_delete` | `storage_node_ops.py:12115`, `:9494`, `:6044` |

A kill of a process that had already ended is not a kill. If the container
status says `terminated`, that verdict stands and the kill reason is kept only
as context.

### 7.3 A backtrace before killing a hung process (later)

A process killed for a hung RPC is alive at the moment of the kill, and that is
the only moment its stacks can be read. Before a kill with reason `rpc_hang`
deletes a pod whose SPDK still runs (or, in Docker mode, before its SIGKILL),
the agent runs gdb inside `spdk-container`, where gdb and the binary's symbols
are, as the `ultra` hang watchdog does:
`timeout 15 gdb -p <pid> -batch -nx -ex "info threads" -ex "thread apply all bt"`,
the output cut at 4 MB. It goes into the record as `backtrace.txt`, the record
counts its threads, and the control plane's record and event point at it. A
backtrace that cannot be read is noted as missing evidence; the kill goes on. No
other kill waits for one.

The 15 s come before the delete, so the monitor's hang kill now uses the kill's
own client timeouts (`kill_client_kwargs`), whose read timeout covers the
backtrace and the agent's 30 s wait for the pod. It used a 20 s read timeout,
which already fell short of that wait.

## 8. Classification and the Record (control plane)

### 8.1 The classifier

A pure function in sbcli, `simplyblock_core/spdk_termination.py` (`classify`),
from the evidence and the log tail to a verdict: `category`, `cause`, `detail`,
whether it was `planned`, the evidence lines it matched (at most 20, 300
characters each), the exhaustion signs it counted, and the rule that decided. The
agent runs it when it writes the record and stores the verdict in
`evidence.json`. The container's termination message is read as part of the log,
since it can be all that is left of it. Rules apply in order, first match wins:

| # | Evidence | Category / cause |
|---|---|---|
| 1 | container `reason: OOMKilled`, or an `OOMKilling` event | `killed_by_kubernetes` / `oom` |
| 2 | pod `reason: Evicted` | `killed_by_kubernetes` / `evicted` (message names the pressure) |
| 3 | container still running when SNodeAPI deleted it (it then ends 137, or 1 with the SIGTERM line) | `killed_by_snodeapi` / the caller's `reason` (`rpc_hang`, `restart_abort`, ...); `planned` for `shutdown`, `removal`, `cluster_delete` |
| 4 | `SB_ABORT ...` line (§6.2) | as the line says |
| 5 | `Failed to update lvolstore during failover` | `self_abort_lvstore` / the cause whose line comes last before it: `unrecoverable_stripe`, `unable_to_place`, `jcerr`; then `timeout` if `rc` ≠ -107, else `other` |
| 6 | `Failed to recover the state of remote bdevs` | `self_abort_jc` / the cause whose line comes last before it: `jcerr`, `thread_hang`, `ha_stall`, `network_outage`, `prolonged_network_outage`, else `other` |
| 7 | signal 6 / exit 134 without the lines above | `self_abort` / `other` |
| 8 | signal 11 / exit 139 | `seg_fault` (stack from §9.3) |
| 9 | signal 7, 4, 8 | `fatal_signal` / `sigbus`, `sigill`, `sigfpe` (core analysed as for a segfault) |
| 10 | exit 1 with the SIGTERM line, or SIGKILL/SIGTERM, ending after a kill was asked for (`kill.requested_at`, to the second Kubernetes reports), and the kill was not the start's `pre_start` | `killed_by_snodeapi` / the caller's `reason`: it was dying, or already being torn down |
| 10a | exit 1 with the SIGTERM line, or SIGKILL/SIGTERM, otherwise | `killed_by_kubernetes` (Docker: `killed_by_docker`) / `signal_<n>`: the kubelet, an OOM killer outside the cgroup, `docker stop`. The kill or start that found the process dead did not end it |
| 11 | any other exit code | `exited` / `exit_code_<n>`. Telling a startup failure apart needs SPDK's startup messages, still to be listed (§13) |
| 12 | anything else | `unknown`, with the missing evidence named |

In Docker mode, rules 1 and 2 read `killed_by_docker`. The "last before it"
rule matters: an outage an hour earlier that healed is not why the process
aborted now. The verdict keeps every line of the deciding cause within five
lines of it, because the JC names a JCERR on one line and says it aborts on the
next.

Kubernetes verdicts come first because they explain the others: an OOM kill
ends in SIGKILL, and an eviction sends the SIGTERM of rule 3.

### 8.2 The record and the event

A new model, `SpdkTermination` (`simplyblock_core/models/spdk_termination.py`),
keyed by cluster, node and the agent's record id (`spdk_<port>-<UTC stamp>`),
kept for the last 20 ends per node. Records are ordered by their stamp
(`spdk_termination.record_order`), never by id: the id holds the RPC port, which
a node can change (`node_ports_changed`), and `spdk_8080-…` sorts before
`spdk_9090-…` as text whatever their times, as does `spdk_10000-…` before
`spdk_9999-…`. The cursor, the latest end on the node and the pruning all use
that order.

```
cluster_id, node_id, record_id, mode, ended_at, captured_at,
category, cause, detail, planned, lines[], signs{},
kill_reason, kill_detail, exit_code, signal, container_reason,
image, image_id (digest), pod_reason, pod_message, events[],
cores[{path, size, mtime}], missing[], host_path
```

The tail stays on the host. FDB values cap at 100 KB, and the matched lines are
what triage reads.

**Collection.** The agent serves its records after a cursor
(`GET /snode/spdk_terminations?rpc_port=&after=&limit=`, oldest first, without
logs; records in the cursor's second are listed again, so none is skipped).
The health-check service runs one collector thread per node, apart from the
node's health-check loop, and asks each node's agent at most every 30 s, from
the newest record it has. In the health-check loop, a collection against an
agent that does not answer held up the 5 s polling of a node that is not online
by 5 to 10 s. Each record is written only if
absent, in one transaction (`DBController.create_if_absent`), and only the
writer announces it, so several replicas never announce one end twice. The
latest goes on the node record as `last_spdk_termination` (a summary: id, time,
category, cause, detail, planned, kill reason, exit code, image digest, core).
An agent that does not answer, or predates the endpoint, is asked again next
time.

A new event, `snode_spdk_terminated`, on the node, with a stable code. For
example: `SPDK of storage node 1f2e… crashed with a segmentation fault: sigsegv;
core at /host/var/crash/core.reactor_2.4711; signs of exhaustion: bdev_io_pool x2`.
A planned end is Info, a kill the control plane asked for is Warning, and
anything the process did to itself or Kubernetes did to it is Error. Per the event-bridge
rules this is a one-off happening, so it is an event, not a condition. The
node's lasting state (offline, restarting) already has its own conditions.

### 8.3 Reading it

- `GET /api/v2/clusters/{c}/storage-nodes/{n}/spdk-terminations`, newest first.
  `StorageNodeDTO` gains `last_spdk_termination` (the summary above, or null).
- `sbctl sn list-spdk-terminations <node> [--limit] [--json]` and
  `sbctl sn get-spdk-termination <node> <id>`.
- Later (phase 5): SNodeAPI serves the tail and the core analysis for the
  support bundle.

## 9. The Operator: Status, Event, Core Analysis

### 9.1 Status

`StorageNode.status.lastTermination` mirrors `StorageNodeDTO.last_spdk_termination`,
read from the node's reading (list or stream): `id`, `endedAt`, `category`,
`cause`, `detail`, `planned`, `killReason`, `exitCode`, `imageDigest`, `core`,
and the core analysis once it exists (§9.3). It is the latest end only; the
history is in the control plane. A new end replaces it and starts without an
analysis; the same end keeps its own. A reading without an end (an older
control plane) leaves it as it is.

### 9.2 Event

The bridge's existing rules already place it, so it needs no rule of its own: a
`snode_spdk_terminated` entry at Warning or Error (a requested kill, or anything
the process did to itself or Kubernetes did to it) becomes a Warning
`ControlPlaneSnodeSpdkTerminated` on the StorageNode, with the control plane's
message. A planned end is logged at Info and, like a plain status change, is not
forwarded: the shutdown or removal that caused it is the news.

### 9.3 Core analysis Job

When `lastTermination` is a `seg_fault` or a `fatal_signal`, or a `self_abort`
whose cause the control plane could not place (`other`), and names a core, the
node controller creates one Job for that end (`internal/controllers/node/coreanalysis.go`).
The name derives from the node and the end's id, so a retried reconcile finds it
rather than creating a second one. The controller moves the analysis one step per
pass (create, then read the result once the Job has finished); synced nodes are
reconciled every 30 s, so it needs no watch on Jobs. A Job that cannot be created
now is tried again on the next pass and never fails the node's sync.

- **Image:** the digest the crashed container ran
  (`lastTermination.imageDigest`, `<repository>@sha256:…`, a
  `docker-pullable://` prefix dropped), not `status.spdkImage`. Tags such as
  `main-latest` move under `imagePullPolicy: Always`, and symbols only match the
  exact build that crashed. When the runtime reported only a local image id
  (`sha256:…`, which cannot be pulled), the node's current SPDK image is used and
  the analysis says its symbols match only if the image has not changed since.
- **Placement:** `nodeName` is the node's worker, with the cluster's storage-node
  tolerations, as the nodeprobe Job does (`nodeprobe/job.go:197`).
- **Access:** the core's own directory on the worker, read-only. The agent's
  path is mapped back to the worker's: `/host/var/crash` → `/var/crash`,
  `/host/var/lib/systemd/coredump` → `/var/lib/systemd/coredump`,
  `/etc/simplyblock` → `/var/simplyblock`; any other path, or one with `..`, is
  refused. `/var/simplyblock/spdk-terminations` read-write for the output, and an
  emptyDir to decompress into. It runs as root (`runAsUser: 0`), because the
  image's user is `simplyblock` and cores are root-owned. It does not need
  privileged mode.
- **Work:** decompress if `.zst` (an image without `zstd`, from before
  simplyblock/ultra#255, fails saying so), then
  `gdb -batch -nx bdts <core> -ex "info sharedlibrary" -ex "info threads" -ex "thread apply all bt" -ex "bt full"`
  into `/var/simplyblock/spdk-terminations/<id>/core-analysis.txt` on the worker,
  beside the end's log. A second `gdb … -ex "bt 20"` writes the summary to the
  termination message (4 KiB at most): the `Program terminated with signal …`
  line and the faulting thread's frames. It exits non-zero when gdb read no
  stack. The summary is read back from `State.Terminated.Message`, as the
  rebalancer baseline does.
- **Bounds:** `activeDeadlineSeconds: 600`, `backoffLimit: 0` (the core does not
  change, so neither would a second reading), `ttlSecondsAfterFinished: 3600`,
  owner reference to the StorageNode, 100m CPU and 512Mi requested, 2Gi memory
  limit.
- **A refused pod is retried.** The worker can refuse the pod before it runs,
  and the crash's own core can be the reason: on cluster_81 the 2.2 GiB
  uncompressed core of an abort put the worker under DiskPressure, and the
  kubelet holds that condition for its five-minute transition period. A Job
  whose every pod failed with a `status.reason` and no container ever started
  read nothing, so it is not a failed analysis: it is deleted and a new one
  (named with the attempt) started 6 minutes later, up to 4 attempts.
  `coreAnalysis.attempts`, `retryAt` and `message` show the wait. A failed Job
  that left no termination message is reported with the Job's own failure
  reason, such as `DeadlineExceeded`.
- **Result:** `status.lastTermination.coreAnalysis`: `state` (`Pending`,
  `Analyzed`, `Failed`), the Job and image, the `signal`, up to 20 `frames`,
  the `output` path, and a `message` for a failure or an inexact image.
  `Analyzed` needs a successful Job and at least one frame. A Job gone before it
  finished is `Failed`. Announced once as `SpdkCoreAnalyzed` (Normal: the
  signal, the top three frames, where the full output is) or
  `SpdkCoreAnalysisFailed` (Warning: why).

The Job belongs in the operator, not SNodeAPI, because it needs the image the
CR records and it creates a Kubernetes object outside the SPDK pod's lifetime.
SNodeAPI only finds the core (§7.1).

## 10. Alternatives Considered

- **Keep the pod and let Kubernetes restart the container** (`restartPolicy:
  OnFailure`). This keeps `lastState` and `--previous` logs for free, but the
  control plane's restart sequence (port block, LVS recreation, peer reconnects)
  depends on starting a fresh pod, and an in-place container restart would
  bypass it. Rejected.
- **Capture in the operator from its Pod watch.** The workload controller
  already watches SPDK pods (`workload_controller.go:129-131`). But the pod can
  be deleted between two events, and the kill reason is only in sbcli. Kept as
  a fallback for deletes outside SNodeAPI (§13).
- **Run bdts under gdb**, as `run_distr_auto_restart.sh` does. It gives a stack
  for every end, but gdb in the data path adds signal-handling overhead and
  changes timing. Rejected for production; the core gives the same stack after
  the fact.
- **Set `core_pattern` from the launcher.** The pod is privileged and could, but
  the setting is host-wide and may override what a customer configured.
  Rejected; the record says where the core went instead (§6.1).

## 11. Testing

- **Classifier:** table tests in sbcli over log tails captured from real ends,
  one fixture per row of §8.1, plus the Docker crash-log format. Each fixture
  goes in with the run it came from.
- **Capture:** SNodeAPI unit tests with a fake Kubernetes client: a terminated
  container, a running one (kill), an evicted pod, a missing log, a capture that
  times out (the delete still happens).
- **Kill reasons:** each caller in §7.2 passes its reason (a test per caller,
  asserting the parameter).
- **Operator:** the Job builder (image digest pinned, nodeName, mounts, bounds),
  one Job per record across reconciles, the summary read back, and status and
  events announced once (as in the PR #1042 tests).
- **Live:** on a lab, end SPDK each way: `kill -ABRT`, `kill -SEGV`, an OOM via a
  low memory limit, a hung RPC (SIGSTOP the process), a JM network cut longer
  than 15 s for the JC's prolonged-outage abort, a short SIGSTOP (5–10 s, then
  SIGCONT) for the JC's thread-hang abort, and a kubelet eviction. Check each
  record, event and status, and that the segfault's Job names the faulting
  frame.

### 11.1 Live run, cluster_81, 2026-12-10

K3s, three storage nodes (vm02–vm04, 8 vCPU each, FTT 1). Images: ultra
`spdk-launcher-keeps-exit-status-4ee1b1c0`, sbcli
`spdk-termination-message-4021d78c` then `-79fd37e3` for the control plane,
operator `docs-spdk-termination-capture`. Every end below produced the record
on the worker, the control-plane record, a `ControlPlaneSnodeSpdkTerminated`
event and `status.lastTermination`, and the node came back online.

| End | How | Verdict | Evidence | Back online |
|---|---|---|---|---|
| SIGABRT | `kill -ABRT` on vm02 | `self_abort` / `other` | exit 134 kept by the launcher; core 1.6 MB zst (2.2 GiB); `SpdkCoreAnalyzed`: SIGABRT in `thread_update_stats` (thread.c:956) | ~6 min (DiskPressure, below) |
| Hung RPC | `kill -STOP` on vm03 | `killed_by_snodeapi` / `rpc_hang` | "RPC unreachable for 73s while SNodeAPI answered"; gdb stacks of 11 threads in `backtrace.txt` before the kill | ~75 s |
| OOM | cgroup OOM in the spdk-container (SPDK `oom_score_adj` 1000) on vm04 | `killed_by_kubernetes` / `oom` | exit 137, reason `OOMKilled` | ~60 s |
| JM network cut | data network (eth1) to both peers dropped for 90 s on vm04 | `self_abort_jc` / `network_outage` | `SB_ABORT category=jc cause=network_outage`, its detail naming 2 of the 3 JMs disconnected (§6.2); the four restarts during the cut each `killed_by_snodeapi` / `restart_abort` with the restart's reason ("connectivity coverage incomplete before LVS recreation") | ~3 min, after the cut healed |
| SIGSEGV | `kill -SEGV` on vm02, and on vm03 on the final images | `seg_fault` / `sigsegv` | `SpdkCoreAnalyzed` from the crashed image's digest, symbols resolved: `thread_poll` (thread.c:1122); `__rdtsc` ← `rte_rdtsc` | ~80 s (vm03) |

The status as the run left it:

```
WORKER                          END                          CATEGORY             CAUSE           ANALYSIS   SIGNAL
vm02.simplyblock3.localdomain   spdk_4420-20261210T095226Z   seg_fault            sigsegv         Analyzed   SIGSEGV
vm03.simplyblock3.localdomain   spdk_4422-20261210T102755Z   seg_fault            sigsegv         Analyzed   SIGSEGV
vm04.simplyblock3.localdomain   spdk_4424-20261210T094839Z   killed_by_snodeapi   restart_abort   <none>     <none>
```

Found by the run and fixed in the same PRs:

1. `sbctl sn list-spdk-terminations` on a node with no ends printed nothing and
   exited 1 (the empty table is `""`).
2. The abort's core put vm02 under DiskPressure, the kubelet refused the
   analysis pod at admission, and the analysis was recorded `Failed` "without
   saying why". A refused pod is now retried (§9.3); the retry was seen live:
   refused, waited, analysed on attempt 2.
3. The restart task wrote back a node it had read before the collector set
   `last_spdk_termination`, which reverted it to the previous end for good. The
   collector now puts the newest end back on every pass, and the operator never
   moves `lastTermination` to an older end (the flip-flop had dropped a finished
   analysis and re-analysed the older core). After the fix the node corrected
   itself without another crash.
4. An unexplained SIGABRT kept the launcher's `set -x` trace (`+ exit 134`) as
   its evidence lines; they now skip it.
5. gdb prints the current frame on loading the core and `bt` prints it again,
   so every analysis listed `#0` twice.

Not run: the Docker mode. The lvstore failover abort was tried the next day
(§11.2).

The JM network cut ran on an image from before ultra main stopped aborting at
the first outage check (§3.1). On current images the same cut ends as
`prolonged_network_outage` if it lasts more than 15 s, and does not end SPDK
otherwise. That end is still to be run live.

### 11.2 Live run, cluster_81, 2026-12-11

Same cluster and images as §11.1. Goal: every outcome of the §1 taxonomy that
the first run had not covered.

| End | How | Verdict | Evidence | Back online |
|---|---|---|---|---|
| JC thread hang | `kill -STOP` on vm03's bdts for 7 s, then `kill -CONT` | `self_abort_jc` / `thread_hang` | `SB_ABORT … cause=thread_hang detail="dt=7007.250 ms"`, exit 134 (aborted 8 s after the resume); no core analysis, which is right for a JC abort | ~1 min |
| Kubelet eviction | `fallocate` in spdk-container's `/tmp` on vm04 until free space fell below the kubelet's 5 % `nodefs.available` | `killed_by_kubernetes` / `evicted` | the kubelet's message as the detail ("The node was low on resource: ephemeral-storage …"), exit 137. The kubelet first deleted unused images (~2.5 GiB), so it took a second fill to evict. | ~1 min |

The lvstore failover abort, tried on vm02 (leader of LVS_1, fio from vm05 on a
volume in LVS_1):

1. `distr_status_events_update` on vm02's own socket marked all nine devices
   `unavailable` in vm02's map only. The control plane re-sends the real states
   within 2 s, so the change was sent again every 0.2 s for 45 s.
2. Client IO failed (`Unable to read stripe`, `Failed to find available
   location`), and the lvstore dropped leadership: `Leadership state changed
   internally to false … Timeout has been set`.
3. After 10 s, new IO started the failover update, whose superblock read failed
   (`Unable to read stripe vuid=2, lpgi=0`).
4. SPDK logged `Cannot update lvolstore on failover ...rc = -5` and did **not**
   abort (§3.1). The control plane marked vm02 down, its fence-loop guard held
   LVS_1's port blocked (`FENCE_LOOP`), and vm02 came back online by itself
   after ~8 min. No record, since SPDK never ended.

What the taxonomy now has live:

| Outcome | Live |
|---|---|
| Self-abort by the lvstore: unrecoverable stripe, unable to place, JCERR, timeout, other | no: not reachable on this build (§3.1, §13 q8) |
| Self-abort by the JC: `network_outage` | yes (§11.1, older image) |
| Self-abort by the JC: `thread_hang` | yes |
| Self-abort by the JC: `prolonged_network_outage` | not yet: reachable only from ultra main of 2026-12-07 on |
| Self-abort by the JC: `ha_stall` | no: two-node clusters only |
| Self-abort by the JC: `jcerr` | no: needs a JM write to fail while enough JMs are safe; no RPC injects that |
| Self-abort, unplaced (`self_abort` / `other`) | yes (§11.1) |
| Segfault, with the stack | yes (§11.1) |
| Killed by SNodeAPI: hung RPC, restart abort | yes (§11.1) |
| Killed by Kubernetes: OOM, eviction | yes |

A CPU limit throttles the process and does not end it, so "CPU" has no row.
A liveness-probe kill has no cause of its own yet. It would read as a fatal
signal.

## 12. Implementation Phases

| Phase | What | Repo |
|---|---|---|
| 1 | Launcher keeps the exit status, `ulimit -c`, logs `core_pattern`, drops `coredumpctl`; `zstd` in the image; `terminationMessagePolicy: FallbackToLogsOnError` on the pod (implemented) | ultra, sbcli |
| 2 | Capture before delete, kill reasons, tail and evidence on the host; Docker mode in the same layout; `events` list in the storage-node role and the host's core directories mounted read-only on SNodeAPI (implemented) | sbcli, operator |
| 3 | Classifier (run by the agent), `SpdkTermination`, collection by the health-check service, `snode_spdk_terminated`, `StorageNodeDTO.last_spdk_termination`, API and CLI (implemented) | sbcli |
| 4 | `status.lastTermination`, the core analysis Job and its events (implemented; the bridge needed no new rule) | operator |
| 5 | Backtrace before killing a hung process (implemented); structured abort reason from the JC (implemented in simplyblock/ultra#255, no fork change); support bundle: the files stay on the worker (decided, §13) | sbcli, simplyblock/spdk, ultra, operator |

Phases 1 to 3 are useful on their own. The record exists before the operator
shows it.

## 13. Open Questions

1. **Core size and truncation (measured).** On cluster_81 an SPDK core was
   2.2 GiB uncompressed and 1.6 MB compressed, complete under
   `ProcessSizeMax=10G`, `ExternalSizeMax=1G` (the limit applies to the
   compressed file). See question 7 for what writing it costs.
2. **Analyse SIGABRT cores too?** A self-abort's cause is in the log, but the
   stack helps for `self_abort/other`. Proposed: analyse those, not the
   classified ones.
3. **Deletes outside SNodeAPI.** A node reboot or a manual `kubectl delete`
   skips the capture, and so does an add-node abort in Kubernetes mode: the
   control plane deletes that pod through the API server itself
   (`_delete_spdk_pod_via_k8s`), because the agent is routinely unreachable
   then. Should the operator's Pod watch record what it can as a
   fallback?
4. **Exhaustion lines in the fork.** List the SPDK and DPDK messages for mempool,
   iobuf and hugepage exhaustion, at startup and at runtime, and add them to the
   signs.
5. **The support bundle (decided: the files stay on the worker).** Each node's
   latest end is in the bundle, in the StorageNode YAML, and the control plane
   keeps the verdict and its lines for the last 20 ends. The files on the workers
   (log tails, backtraces, gdb output) are not collected: reading them would take
   `kubectl exec` into each storage-node agent, which the bundle script's rule
   "the bundle only reads" does not allow and which needs `pods/exec`. Every
   record names where its files are (`host_path`, the backtrace's and the
   analysis's paths), so support asks for them by path when the verdict is not
   enough.
6. **Retention.** 20 ends per node on the host and in FDB, cores left to the
   host's own cleanup. Is that the right default, and who prunes `/var/crash`?
7. **A core can hold the node's restart for five minutes.** systemd-coredump
   writes the core uncompressed to the host's root disk before compressing it.
   On cluster_81's 26 GiB root disks, full of images, that tripped the kubelet's
   DiskPressure on vm02 for its five-minute transition period, and the kubelet
   refused the node's SPDK restart pods nine times: back online after ~6 min
   instead of ~1. It is not certain to happen (vm03, at 82 %, did not trip). It
   comes with phase 1's raised core limit; before it no core was written.
   Options: document the root-disk headroom a storage worker needs; cap the
   core in the launcher (`coredump_filter`, a smaller `ulimit -c`); have the
   restart treat a DiskPressure refusal as a wait rather than a retry.
8. **Is the lvstore failover abort still meant to fire? (for the SPDK
   team).** On fork commit `0b88dd01` a failed read during the failover update
   surfaces as `-EIO`, not the `-ENOTCONN` the update callbacks pass, and
   `timeout_trigger` is cleared before a takeover by IO. So the update fails, the
   lvstore is marked failed on update and clients get EIO, but the node does not
   abort (§3.1, §11.2). Either the abort is stale and §8.1 rows 3–7 can go,
   or the update should abort and returning the callbacks' error would restore
   it. Until then, only unit tests cover those rows.
