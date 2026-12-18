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
    - [6.5 Any core_pattern (Talos)](#65-any-core_pattern-talos)
7. [Capture (SNodeAPI)](#7-capture-snodeapi)
8. [Classification and the Record (control plane)](#8-classification-and-the-record-control-plane)
9. [The Operator: Status, Event, Core Analysis](#9-the-operator-status-event-core-analysis)
    - [9.4 Whether a crash leaves a core](#94-whether-a-crash-leaves-a-core)
10. [Alternatives Considered](#10-alternatives-considered)
11. [Testing](#11-testing)
    - [11.1 Live run, cluster_81, 2026-12-10](#111-live-run-cluster_81-2026-12-10)
    - [11.2 Live run, cluster_81, 2026-12-11](#112-live-run-cluster_81-2026-12-11)
    - [11.3 Live run, cluster_81, 2026-12-14: the launcher reads the core](#113-live-run-cluster_81-2026-12-14-the-launcher-reads-the-core)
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
- A segfault gets a stack trace. The SPDK launcher runs gdb over the core as
  the process ends, in the container that crashed, which holds the matching
  binary and symbols. Nothing else runs on the worker for it.
- The record is visible where people look: on the StorageNode (status and
  event), through the control-plane API and CLI, and in the support bundle.

### Non-Goals

- Preventing crashes or changing the restart policy.
- Shipping full SPDK logs. Graylog stays where it is deployed; this design keeps
  the tail around the end, which is what triage needs.
- Changing the host's `kernel.core_pattern`. It is host-wide, and a customer's
  host may already route cores elsewhere (§6.3, §13). The launcher works with
  the pattern it finds instead (§6.5).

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
That is why the core is read (§6.4).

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
 launcher: gdb over the core ──┐
                               │
 caller decides to kill ───────┴─►  kill reason from caller;  ──►  store SpdkTermination,    event SpdkCoreAnalyzed
                                    locate the core and its        event                     (mirrors the record's
                                    gdb output; classify;          snode_spdk_terminated     core analysis)
                                    record to host disk
```

One rule shapes it: **evidence is read before the pod is deleted, and every
delete goes through one place.** SNodeAPI is that place for both the kill and
the delete-before-start, so capture lives there (§7). Classification runs there
too, where the log tail is, so what crosses to the control plane is a verdict and
the lines it rests on, not 5000 lines per end. The classifier is one function in
`simplyblock_core`, so the agent and the control plane share it, in both modes
(§8). The control plane collects the records, keeps them, and announces each
once. The operator shows the record on the CR (§9). The launcher reads the core
itself, in the container that crashed (§6.4): no other workload runs on the
worker for an end.

### 5.1 Where an End Is Kept

One end is kept in seven places, each for a different reader and for a different
time. The Kubernetes event is the shortest-lived; the full evidence stays on the
worker.

| Where | What it holds | How long |
|---|---|---|
| Kubernetes events (`ControlPlaneSnodeSpdkTerminated`, `SpdkCoreAnalyzed`, `SpdkCoreAnalysisFailed`) | A one-line summary per end | The API server's event TTL, 1 h by default |
| StorageNode `status.lastTermination` | The node's latest end: category, cause, detail, exit code, kill reason, image digest, core path, and the core analysis (signal, frames, output path) | Until the next end replaces it |
| Control plane, `SpdkTermination` in FDB (`sbctl sn list-spdk-terminations`, `get-spdk-termination`, `GET /api/v2/clusters/{c}/storage-nodes/{n}/spdk-terminations`) | The last ends per node: the verdict with its evidence lines and exhaustion signs, the kill reason, the core and host paths | 20 per node |
| Control-plane event log (`sbctl cluster get-logs`) | The `snode_spdk_terminated` entry of every end | The event log's own retention |
| The worker, `/var/simplyblock/spdk-terminations/<end id>/` | The raw evidence: `evidence.json` (the record and its verdict), `log.txt` (the log tail), `backtrace.txt` (a hung process's stacks) | 20 per node; a host path, so it survives pod and node restarts |
| The worker, `/var/simplyblock/spdk-logs/<subject>-<stamp>/{spdk,spdk-proxy}/` | The SPDK and SPDK proxy logs of each restart, readable by the next SPDK pod on the host (§7.4) | 3 hours, and at most 10 restarts per SPDK |
| The worker, `/var/simplyblock/spdk-core-analysis/<core>.txt` | The full gdb output of a core, written by the launcher | 3 days, removed by the launcher at its next start (§6.4) |
| The worker, the core (`/var/lib/systemd/coredump/`, `/var/crash`, or `/var/simplyblock/core.*`) | The dump gdb reads | systemd-coredump's directory and `/var/crash` are the host's, left to its own cleanup (systemd-tmpfiles, 3 days by default). The launcher's own `/var/simplyblock/core.*`: 3 days, and at most the 3 newest (§6.4) |

The support bundle carries the StorageNode YAML, so each node's latest end, and
not the worker's files (§13, question 5).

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

The launcher also reads the core of a crash and prunes its own cores (§6.4).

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
stores cores zstd-compressed, and the launcher decompresses one to read it
(§6.4).

### 6.4 Reading the core, and keeping cores in bounds

The launcher already knows when the process crashed and where its core goes,
and the container it runs in holds the binary that crashed, its symbols, gdb
and zstd. So it reads the core there, before the container ends:

- **When:** bdts exits with a fatal signal: SIGILL, SIGABRT, SIGBUS, SIGFPE or
  SIGSEGV (status 132, 134, 135, 136, 139). A self-abort is read too: its cause
  is in the log, but the stack helps when the cause is `other`.
- **Which core:** the newest `core*` file written since bdts started, in
  `/etc/simplyblock` (a plain-path core the launcher moved there), `/var/crash`,
  or systemd-coredump's directory. The SPDK pod mounts that directory
  read-only at `/host/var/lib/systemd/coredump`, not at its own path: a
  launcher from before this change moves everything it finds at
  `/var/lib/systemd/coredump`, which on a read-only mount copies every host
  core and leaves it in place. Under `/host` the old launcher never sees it,
  so the sbcli template and the ultra launcher can ship in either order. In
  Docker mode the directory is mounted writable at its own path, and the
  launcher moves its cores to `/etc/simplyblock` after reading them, where
  that mode's agent looks. The kernel
  pipes the core to systemd-coredump after the process dies, so the launcher
  waits up to 30 s for it to appear.
- **Room:** a compressed core (`.zst`, `.lz4`, `.xz`) is decompressed into the
  container's `/tmp` before gdb reads it, and deleted after. The decompression
  stops at what leaves 15 % of that filesystem free, since the compressed file
  need not say how large the core is; a core cut short there is skipped, and
  the launcher says why. The kubelet's
  DiskPressure threshold is below that, so reading a core does not put the
  worker under DiskPressure.
- **Work:** one `gdb -batch -nx bdts <core>` run, bounded to 60 s: `bt 20`
  first, between markers (the summary), then `info threads` and
  `thread apply all bt`. The output is written as `<core>.txt.partial` and
  renamed when gdb is done, so a reading cut off is told apart from a finished
  one. The full
  output goes to `/var/simplyblock/spdk-core-analysis/<core>.txt`. The signal
  and the faulting thread's frames also go to the container log.
- **The record:** the agent reads that file when it records the end (§7.1)
  into the record's `core_analysis`: `state` (`analyzed` when gdb read a stack,
  `failed` with a `message` otherwise, `missing` with the reason for a crash
  that left no core, §6.5), `signal`, up to 20 `frames`, and the file. The control plane keeps it with the end, and the operator mirrors it
  (§9.3).
- **Retention:** at each start the launcher deletes its own cores
  (`/var/simplyblock/core.*`) and analyses older than 3 days, and keeps at most
  the 3 newest cores. systemd-coredump's directory and `/var/crash` are the
  host's, and the host's own cleanup prunes them (systemd-tmpfiles, 3 days by
  default).

Limits:

- If the pod is deleted while gdb runs (the next start, or a kill), the reading
  is cut off, and the record says the analysis did not finish.
- While the launcher reads the core, the container still runs. The classifier
  therefore trusts the launcher's `bdts exited with status N` line over the
  container's state (§8.1). Without that, an SPDK that crashed and is still
  being read would count as a running process killed by SNodeAPI.

This replaced a core-analysis Job the operator ran on the worker. In review
(Chris Engelbert, Max Schettler), the Job added an unexpected workload on every
storage worker. It ran as root with a writable host mount, so it was one more
item to justify in an audit. It decompressed the 2.2 GiB core a second time on
the worker's disk, and the launcher, which already knows the crash dump, can do
the same work without any new permission.

### 6.5 Any core_pattern (Talos)

Where the kernel writes a core is the host's `kernel.core_pattern`, read in
the crashing process's mount namespace for a plain path. Talos has no core
handler: its pattern is the kernel's default `core`, or whatever the machine
config's `machine.sysctls` sets. A Talos lab had
`/var/lib/systemd/coredump/core.%e.%p.%t`: that directory does not exist in
the SPDK container, so the kernel dropped the core, the analysis waited 30 s
for nothing and the record said nothing about it (operator#1218).

Before bdts starts, after raising the core limit, the launcher reads the
pattern (`sb_prepare_cores` in `scripts/spdk_core.sh`) and makes the core land
where it outlives the container:

| `core_pattern` | Where the core lands | The launcher |
|---|---|---|
| `\|…systemd-coredump…` | The host's systemd-coredump directory | Reads it through the read-only `/host` mount (Docker: its own path), waiting up to 30 s for the handler (§6.4) |
| `\|` another handler (apport, abrt) | Where the handler keeps it | Cannot read it: says so (`PipedElsewhere`) |
| An absolute path, directory on a host mount (`/etc/simplyblock`, `/var/crash`) | The host | Uses it as it is |
| An absolute path, directory missing in the container (Talos) | Nowhere today | Creates the directory as a link to `/etc/simplyblock/cores` (the host's `/var/simplyblock/cores`); the kernel follows links in the directory part of the path |
| An absolute path, directory in the container's own layer (`/tmp`) | The container's layer | Moves the core to `/etc/simplyblock` after the crash |
| A relative path (`core`, the kernel's default) | bdts's working directory | Starts bdts in `/etc/simplyblock/cores` |

A directory with `%` specifiers is only known when a core is written
(`PatternUnpredictable`), and a core limit of 0 that the hard limit does not
let the launcher raise keeps no core at all (`LimitZero`). A core from a
redirect or from the container's layer is moved to
`/etc/simplyblock/core.spdk_<port>.<name>` before it is read, so the §6.4
retention counts it; leftovers in `/etc/simplyblock/cores` age out after
3 days.

Only a pipe's handler writes the core after the process is gone. A plain-path
core is written before bdts is reaped, so the launcher waits 2 s for it
rather than 30 s, and not at all when it found that no core can be kept.

The launcher writes what it found to
`/etc/simplyblock/spdk-core-setup/spdk_<port>.json` (`capturable`, `code`,
`reason`, `core_pattern`, `kind`, `core_limit`, `location`, `checked_at`). The
agent serves it (`GET /snode/spdk_core_setup`, `location` as the host has it),
the termination collector keeps it on the node (`StorageNode.core_dumps`), and
the operator turns it into a problem condition before any crash (§9.4). A
crash that left no core gets an analysis of its own,
`none.spdk_<port>.<time>.txt` with `core=-` and `SB_CORE_MISSING reason=…`,
which the record carries as `core_analysis.state: missing`.

An admin who wants the host itself to keep every process's cores sets the
pattern in the Talos machine config; the launcher then uses that directory
when the SPDK container sees it (a host mount), and links it otherwise:

```yaml
machine:
  sysctls:
    kernel.core_pattern: /var/lib/systemd/coredump/core.%e.%p.%t
```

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
pod's Events. The agent mounts `/var/log/pods` read-only at
`/host/var/log/pods` for the logs it keeps on the host (§7.4). The pod template sets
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

### 7.4 The SPDK and proxy logs, kept on the host

Before an SPDK pod is restarted, the agent keeps its SPDK and SPDK proxy logs on
the host, in `/var/simplyblock/spdk-logs/`. The agent and every SPDK pod's
`spdk-container` mount `/var/simplyblock` at `/etc/simplyblock`, so the next
SPDK pod on the host can read what the previous ones logged. The record keeps a
5000-line tail of the SPDK log for the classifier; this store keeps both logs
whole, for a reader on the host.

One directory per restart, named like a record:

```
/var/simplyblock/spdk-logs/spdk_<rpc port>-<UTC stamp>/spdk/...
/var/simplyblock/spdk-logs/spdk_<rpc port>-<UTC stamp>/spdk-proxy/...
```

- **Kubernetes.** The agent copies the kubelet's log files of `spdk-container`
  and `spdk-proxy-container` from `/var/log/pods/<namespace>_<pod>_<uid>/`,
  which it mounts read-only at `/host/var/log/pods`. That includes the files the
  kubelet rotated, newest first, up to 64 MiB per container. The copy runs
  before the delete, where it costs milliseconds and does not hold up a kill, and
  again after it, to take what was logged while the pod terminated. An agent
  without the mount reads both logs through the API instead, 100 000 lines each.
- **Docker.** The agent reads both containers' logs, 100 000 lines each, after
  the SIGKILL and before the remove, and before the start removes a previous
  pair.

A restart's logs are deleted after 3 hours, and at most the 10 newest restarts
are kept per SPDK. The store is pruned at every restart and by a thread of the
agent every 10 minutes, so the age limit holds on a host whose SPDK is not
restarted. Keeping the logs never fails or delays a restart: a log that cannot
be read or written is logged and skipped.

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

The launcher's `bdts exited with status N` line, when the log has it, is read
as the process's own end and is trusted over the container's state: a container
that still runs while the launcher reads the core (§6.4) holds a process that
has already ended, so rule 3 does not apply to it.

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
and the core analysis when the end has one (§9.3). It is the latest end only;
the history is in the control plane. A new end replaces it, with its own
analysis or none. A reading without an end (an older control plane) leaves it as
it is, and an older end than the one shown, which a stale control-plane write
can put back for a while, is not followed.

### 9.2 Event

The bridge's existing rules already place it, so it needs no rule of its own: a
`snode_spdk_terminated` entry at Warning or Error (a requested kill, or anything
the process did to itself or Kubernetes did to it) becomes a Warning
`ControlPlaneSnodeSpdkTerminated` on the StorageNode, with the control plane's
message. A planned end is logged at Info and, like a plain status change, is not
forwarded: the shutdown or removal that caused it is the news.

### 9.3 Core analysis

The operator runs nothing for a core. The launcher reads it (§6.4), and the node
controller only mirrors the record's `core_analysis` into
`status.lastTermination.coreAnalysis` (`internal/controllers/node/coreanalysis.go`):
`state` (`Analyzed`, `Failed`, or `Missing` for a crash that left no core), the
`signal`, up to 20 `frames` of up to 300 characters, the `output` path on the
worker, and a `message` for a failure or a missing core. The first pass that
shows an end's analysis announces it once, as `SpdkCoreAnalyzed` (Normal: the
signal, the top three frames, where the full output is),
`SpdkCoreAnalysisFailed` (Warning: why) or `SpdkCoreMissing` (Warning: why the
crash left no core). An analysis that arrives
after its end, because the agent recorded the end before the launcher had
finished, is announced when it arrives.

### 9.4 Whether a crash leaves a core

A host that keeps no core of a crash is known as soon as SPDK starts (§6.5),
so the operator shows it then, not at the first crash. `StorageNodeDTO.core_dumps`
becomes the `CoreDumpsNotKept` problem (design-control-plane-event-bridge.md
§6.3, `internal/controllers/node/problems.go`): True while the launcher found
no place to keep a core, with the launcher's code as the reason
(`PipedElsewhere`, `HandlerUnreadable`, `DirectoryMissing`,
`PatternUnpredictable`, `PatternUnreadable`, `LimitZero`; a code the API
would refuse becomes `CoresNotKept`), and a message naming the pattern. When
the host keeps cores again it resolves, naming where they are. It opens with a
Warning `CoreDumpsNotKept` and resolves with a Normal
`CoreDumpsNotKeptResolved`, and the cluster's roll-up lists it as a Warning:
nothing fails for it until SPDK crashes. A reading without `core_dumps` (an
older control plane, an agent that did not answer) leaves the condition as it
is.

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
- **A core-analysis Job in the operator** (implemented first, then removed).
  A Job on the worker, from the image the crashed container ran by digest,
  decompressed the core into an emptyDir and ran gdb over it. It worked live,
  but it ran as root with a writable host mount on every storage worker, a
  second decompression could put the worker under DiskPressure (then the Job
  had to wait out the kubelet's refusal and retry), and the launcher already
  had everything it needed (§6.4).
- **Set `core_pattern` from the launcher, or from an operator DaemonSet.** The
  pod is privileged and could, but the setting is host-wide, may override what
  a customer configured, and on Talos belongs to the machine config, which
  puts it back. Rejected: the launcher follows the pattern it finds (§6.5),
  and the node says when it can keep no core (§9.4).

## 11. Testing

- **Classifier:** table tests in sbcli over log tails captured from real ends,
  one fixture per row of §8.1, plus the Docker crash-log format. Each fixture
  goes in with the run it came from.
- **Capture:** SNodeAPI unit tests with a fake Kubernetes client: a terminated
  container, a running one (kill), an evicted pod, a missing log, a capture that
  times out (the delete still happens).
- **Kill reasons:** each caller in §7.2 passes its reason (a test per caller,
  asserting the parameter).
- **Launcher:** the core is found, read within its bounds, skipped with a reason
  when the disk is too full, and old cores are pruned.
- **Operator:** the record's core analysis mirrored into status (analysed,
  failed, absent, arriving late), a newer end replaces it, an older one is not
  followed, events announced once, and no Job created.
- **Live:** on a lab, end SPDK each way: `kill -ABRT`, `kill -SEGV`, an OOM via a
  low memory limit, a hung RPC (SIGSTOP the process), a JM network cut longer
  than 15 s for the JC's prolonged-outage abort, a short SIGSTOP (5–10 s, then
  SIGCONT) for the JC's thread-hang abort, and a kubelet eviction. Check each
  record, event and status, and that the segfault's analysis names the faulting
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
   saying why". A refused pod was then retried, and the retry was seen live:
   refused, waited, analysed on attempt 2. The Job has since been replaced by
   the launcher's own reading (§6.4), which checks free space before it
   decompresses.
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

### 11.3 Live run, cluster_81, 2026-12-14: the launcher reads the core

A fresh install with the launcher from simplyblock/ultra#261 and sbcli#1787.
No core-analysis Job ran in any test.

| Test | Node | Result |
|---|---|---|
| `kill -SEGV` | vm02 | The core reached systemd-coredump 9 s after the kill, and gdb took 10 s. Signal SIGSEGV, 11 symbolized frames, all 10 threads. Record `seg_fault`; status Analyzed; both events name frame #0 and the file. |
| `kill -SEGV`, root disk 84 % used | vm03 | Skipped, with the reason: decompressing needed more than the 359 MB that leave 15 % free. Free disk unchanged; status Failed with that message. |
| Kill while gdb reads the core | vm02 | The end is still `seg_fault` (the launcher's `bdts exited with status 139` line wins over the running container). |
| `kill -ABRT` | vm02 | `self_abort` / `other`; Analyzed, SIGABRT in `msg_queue_run_batch`. |
| Cleanup at start | vm04 | A 5-day-old core, the 4th-newest core and an old analysis removed; the 3 newest cores kept. |

Two defects found, fixed in sbcli `41b32066`:

- **The analysis was recorded as cut off.** The agent read the `.partial` file
  right after the delete, and gdb finished 3 s later in the pod's grace
  period. The agent now waits up to 35 s after a Kubernetes delete for the
  final file. Re-run live: the record has the full analysis.
- **A reinstall's new nodes announced the old cluster's ends.** The hosts keep
  their records, the RPC ports were reused, and a node with no stored record
  asked from the start. A node's first cursor is now its `create_dt`. Unit
  tests only; not re-run live, which needs another reinstall.

The install itself showed a gap outside this design. With the operator-managed
fields on `main`, a node's SPDK image cannot be changed once its
ClusterDeploymentConfig has expanded: the per-node override from the document
wins over the cluster's image, and only the operator writes it. The run
reinstalled the cluster to change images.

## 12. Implementation Phases

| Phase | What | Repo |
|---|---|---|
| 1 | Launcher keeps the exit status, `ulimit -c`, logs `core_pattern`, drops `coredumpctl`; `zstd` in the image; `terminationMessagePolicy: FallbackToLogsOnError` on the pod (implemented) | ultra, sbcli |
| 2 | Capture before delete, kill reasons, tail and evidence on the host; Docker mode in the same layout; `events` list in the storage-node role and the host's core directories mounted read-only on SNodeAPI (implemented) | sbcli, operator |
| 3 | Classifier (run by the agent), `SpdkTermination`, collection by the health-check service, `snode_spdk_terminated`, `StorageNodeDTO.last_spdk_termination`, API and CLI (implemented) | sbcli |
| 4 | `status.lastTermination` and the core analysis events (implemented; the bridge needed no new rule). The core is read by the launcher (§6.4), which replaced the operator's analysis Job after review | operator, ultra, sbcli |
| 5 | Backtrace before killing a hung process (implemented); structured abort reason from the JC (implemented in simplyblock/ultra#255, no fork change); support bundle: the files stay on the worker (decided, §13) | sbcli, simplyblock/spdk, ultra, operator |
| 6 | Any `core_pattern`: the launcher links or redirects the core to the host, reports whether it can keep one, and records a crash that left none; `StorageNode.core_dumps`; the `CoreDumpsNotKept` problem and the `Missing` analysis state (operator#1218) | ultra, sbcli, operator |

Phases 1 to 3 are useful on their own. The record exists before the operator
shows it.

## 13. Open Questions

1. **Core size and truncation (measured).** On cluster_81 an SPDK core was
   2.2 GiB uncompressed and 1.6 MB compressed, complete under
   `ProcessSizeMax=10G`, `ExternalSizeMax=1G` (the limit applies to the
   compressed file). See question 7 for what writing it costs.
2. **Analyse SIGABRT cores too? (decided: yes).** A self-abort's cause is in the
   log, but the stack helps for `self_abort/other`. The launcher reads every
   fatal-signal core, SIGABRT included; it does not know the verdict.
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
6. **Retention (decided).** 20 ends per node on the host and in FDB. The
   launcher prunes its own cores and analyses (3 days, at most 3 cores, §6.4);
   systemd-coredump's directory and `/var/crash` stay with the host's cleanup.
7. **A core can hold the node's restart for five minutes.** systemd-coredump
   writes the core uncompressed to the host's root disk before compressing it.
   On cluster_81's 26 GiB root disks, full of images, that tripped the kubelet's
   DiskPressure on vm02 for its five-minute transition period, and the kubelet
   refused the node's SPDK restart pods nine times: back online after ~6 min
   instead of ~1. It is not certain to happen (vm03, at 82 %, did not trip). It
   comes with phase 1's raised core limit; before it no core was written.
   Options: document the root-disk headroom a storage worker needs; cap the
   core in the launcher (`coredump_filter`, a smaller `ulimit -c`); have the
   restart treat a DiskPressure refusal as a wait rather than a retry. Reading
   the core no longer adds to it: the launcher decompresses only when 15 % of the
   filesystem stays free (§6.4).
8. **Is the lvstore failover abort still meant to fire? (for the SPDK
   team).** On fork commit `0b88dd01` a failed read during the failover update
   surfaces as `-EIO`, not the `-ENOTCONN` the update callbacks pass, and
   `timeout_trigger` is cleared before a takeover by IO. So the update fails, the
   lvstore is marked failed on update and clients get EIO, but the node does not
   abort (§3.1, §11.2). Either the abort is stale and §8.1 rows 3–7 can go,
   or the update should abort and returning the callbacks' error would restore
   it. Until then, only unit tests cover those rows.
