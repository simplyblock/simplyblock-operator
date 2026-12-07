# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

"""fio-side detectors: I/O errors, silent corruption, and sustained outages.

The checksum detector is the one that decides whether a run lost data, so its attribution
matters as much as its detection — see VERIFY_LAG_S.
"""

from __future__ import annotations

import re
from collections.abc import Iterable
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta

from ..core import (
    Detector,
    Evidence,
    Finding,
    SkipDetector,
    attribute,
    attribute_window,
    critical,
    detector,
    info,
    warning,
)

#: How long after a migration ends one of its lost writes may still surface.
#:
#: fio notices a lost write when it next *reads* that block, not when the write was lost,
#: so detection trails the loss by however long the read pattern takes to come round —
#: measured at 3-34s across runs. Attribution has to allow for that: without it, a
#: migration's own losses get filed under "no migration was running", which is exactly how
#: a Completed-but-corrupting migration stayed invisible for a whole analysis pass.
VERIFY_LAG_S = 45.0

#: fio's verify failure lines. "bad magic header" is the signature seen in every event so
#: far: a block that never carried an fio header at all, i.e. a *first* write that was lost
#: rather than a stale or torn overwrite.
_VERIFY_RE = re.compile(
    r"verify:? (?:bad magic header|header|crc|md5|pattern)|"
    r"verify_(?:header|md5|crc)|"
    r"got (?:crc|md5) .*expected",
    re.IGNORECASE)

_OFFSET_RE = re.compile(r"offset[= ](\d+)")
#: CRI log prefix: 2026-08-19T22:23:18.994807954Z stderr F <msg>
_CRI_TS_RE = re.compile(r"^(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})")


def _cri_ts(line: str) -> datetime | None:
    m = _CRI_TS_RE.match(line)
    if not m:
        return None
    return datetime.strptime(m.group(1), "%Y-%m-%dT%H:%M:%S").replace(tzinfo=UTC)


@detector
class JobError(Detector):
    """An fio job that ended with an error.

    Reported per pod with the errno, because the errno is the diagnosis and they mean very
    different things: 84 is a failed *verification* (the data was wrong), 121 is a path that
    went away under the I/O (the data never arrived).

    The numbers below are **Linux** errno values, written out rather than looked up. The
    analysis usually runs somewhere other than the host that produced the run, and the errno
    table is platform-specific — 84 is EILSEQ on Linux and EOVERFLOW on macOS, so resolving it
    locally silently mislabels the most important code in the set.
    """

    name = "fio.job-error"
    summary = "an fio job ended with a non-zero errno"

    ERRNO_HINT = {
        84: "EILSEQ — fio's verify failed: a block read back did not match what was written. "
            "This is silent data corruption, not an I/O failure; see fio.checksum for the "
            "blocks and the migration they belong to",
        121: "EREMOTEIO — every path to the namespace was inaccessible under the I/O; "
             "correlate with ana.cutover-pause / ana.freeze-count on the same window",
        5: "EIO — the target failed the command outright rather than losing the path",
        28: "ENOSPC — capacity, not connectivity",
        110: "ETIMEDOUT — the command was accepted and never completed",
        108: "ESHUTDOWN — the target went away mid-flight",
    }

    def defaults(self) -> dict:
        return {
            "ignore_errnos": [],
            # How long after a restart the run caused an error is still placed in it. A
            # pNFS client was measured taking up to 97 s back to its direct path.
            "restart_window_s": 180.0,
        }

    def detect(self, ev: Evidence) -> Iterable[Finding]:
        jobs = ev.fio_jobs()
        if not jobs:
            raise SkipDetector("no fio job results")
        ignore = {int(x) for x in self.opt("ignore_errnos")}
        restarts = ev.restarts()
        window = timedelta(seconds=float(self.opt("restart_window_s")))
        for j in jobs:
            if not j.error or j.error in ignore:
                continue
            evidence: dict = {"errno": j.error, "total_iops": j.total_iops}
            note = ""
            ended = j.start + timedelta(seconds=j.runtime_s) if j.start else None
            during = [r for r in restarts if ended and r.deleted <= ended <= r.deleted + window]
            if during:
                # Still critical: the application saw the error. The restart says where
                # to look, not that it was expected.
                r = max(during, key=lambda r: r.deleted)
                after = (ended - r.deleted).total_seconds() if ended else 0.0
                evidence["restart"] = f"{r.target}/{r.pod}"
                note = (f"fio stopped {after:.0f}s after the {r.target} restart of {r.pod} "
                        f"at {r.deleted:%H:%M:%S}; the client and server logs from that "
                        "window explain it")
            yield critical(
                self.name,
                title=f"fio job ended in error {j.error}",
                subject=j.pod,
                detail=self.ERRNO_HINT.get(j.error, ""),
                evidence=evidence,
                note=note,
            )


@detector
class Checksum(Detector):
    """fio read back a block that does not match what it wrote — silent corruption.

    The read *succeeded*, so nothing outside fio's own verification notices: no I/O error,
    no kernel message, no control-plane event. This is the most serious thing a run can
    find, and it is why the attribution window is generous rather than exact — a lost write
    that cannot be tied to a migration is much harder to act on than one that can.
    """

    name = "fio.checksum"
    summary = "fio read back data it never wrote (silent corruption), attributed to a migration"

    def defaults(self) -> dict:
        return {"verify_lag_s": VERIFY_LAG_S}

    def detect(self, ev: Evidence) -> Iterable[Finding]:
        pods = ev.pods()
        if not pods:
            raise SkipDetector("no fio pods")
        lag = timedelta(seconds=float(self.opt("verify_lag_s")))
        migs = ev.migrations()
        seen_any_log = False
        # subject -> list of (pod, ts, line)
        per_subject: dict[str, list[tuple[str, datetime | None, str]]] = {}

        for pod in pods:
            for line in ev.fio_log(pod):
                seen_any_log = True
                if not _VERIFY_RE.search(line):
                    continue
                ts = _cri_ts(line)
                m = attribute(migs, ts, lag) if ts else None
                per_subject.setdefault(m.name if m else "outside-any-migration", []).append(
                    (pod, ts, line.strip()))

        if not seen_any_log:
            raise SkipDetector("no fio pod logs available")

        for subject, hits in sorted(per_subject.items()):
            pods_hit: dict[str, int] = {}
            offsets = []
            for pod, _ts, line in hits:
                pods_hit[pod] = pods_hit.get(pod, 0) + 1
                mo = _OFFSET_RE.search(line)
                if mo:
                    offsets.append(int(mo.group(1)))
            mig = next((m for m in migs if m.name == subject), None)
            lagged = ""
            if mig and mig.end:
                late = [t for _p, t, _l in hits if t and t > mig.end]
                if late:
                    worst = max((t - mig.end).total_seconds() for t in late)
                    lagged = (f"; {len(late)} of them detected up to {worst:.0f}s after the "
                              f"migration ended, inside fio's verify backlog")
            yield critical(
                self.name,
                title=f"{len(hits)} block(s) read back with the wrong contents",
                subject=subject,
                detail=("pods: " + ", ".join(f"{p}={n}" for p, n in sorted(pods_hit.items()))
                        + (f"; phase={mig.phase}" if mig else "") + lagged),
                evidence={"blocks": len(hits), "pods": pods_hit,
                          "offsets": sorted(offsets)[:32],
                          "phase": mig.phase if mig else "",
                          "verify_lag_s": float(self.opt("verify_lag_s"))},
                artifacts=[f"{p}/fio.log" for p in sorted(pods_hit)],
                note="The reads succeeded, so this is silent: the volume served data that "
                     "was never written at those offsets. A Completed migration can do "
                     "this — phase is not a filter.",
            )


#: A cross-read reader's evidence directory (workload.pnfs, cross_readers).
_READER_MARK = "-fio-xr-"
#: What a reader logs per round, and its timeouts (fio.round_reader_script).
_ROUND_RE = re.compile(
    r"\[xread\] \S+ round (\d+) (verified|failed|skipped|missing|lapsed)")
_TIMEOUT_RE = re.compile(r"\[xread\] \S+ waiting for a round .* timed out")


@detector
class CrossRead(Detector):
    """A cross-client reader that verified no round, or a round it could not read.

    A reader on another node verifies each round its writer publishes after closing the
    file. A block that reads back wrong is fio.checksum's, which reports it with the blocks,
    so this does not report that round again. fio prints its verify errors before the
    reader's line for the round, so a verify error belongs to the next round line and to no
    other. What is left is what checksum cannot see: a round whose fio failed without a
    verify error (the file went stale under the read, an I/O error), a published round the
    writer still kept whose file was gone, and a reader that never verified anything, which
    leaves the cross-client case unproven rather than failed. A round the writer removed
    before a slow reader reached it is a gap in the coverage, not a defect.
    """

    name = "fio.cross-read"
    summary = "a cross-client reader that verified no round, or could not read one"

    def detect(self, ev: Evidence) -> Iterable[Finding]:
        readers = [p for p in ev.pods() if _READER_MARK in p]
        if not readers:
            raise SkipDetector("no cross-client readers; set workload.pnfs cross_readers")
        for pod in readers:
            rounds: dict[str, list[int]] = {}
            corrupt: set[int] = set()       # failed rounds fio.checksum reports
            timeouts, checksum = 0, False   # checksum: a verify error before the next round
            for line in ev.fio_log(pod):
                m = _ROUND_RE.search(line)
                if m:
                    n, outcome = int(m.group(1)), m.group(2)
                    rounds.setdefault(outcome, []).append(n)
                    if outcome == "failed" and checksum:
                        corrupt.add(n)
                    checksum = False
                elif _TIMEOUT_RE.search(line):
                    timeouts += 1
                elif _VERIFY_RE.search(line):
                    checksum = True
            counts = {k: len(rounds.get(k, [])) for k in
                      ("verified", "failed", "skipped", "missing", "lapsed")}
            unread = sorted(n for n in rounds.get("failed", []) if n not in corrupt)
            missing = sorted(rounds.get("missing", []))
            lapsed = sorted(rounds.get("lapsed", []))
            evidence = {**counts, "timeouts": timeouts, "failed_rounds": unread,
                        "missing_rounds": missing, "lapsed_rounds": lapsed}
            detail = ", ".join(f"{k}={v}" for k, v in evidence.items()
                               if not k.endswith("_rounds"))
            if unread:
                yield critical(
                    self.name, title=f"reader could not read {len(unread)} round(s)",
                    subject=pod, detail=detail, evidence=evidence,
                    artifacts=[f"{pod}/fio.log", f"{pod}/result.json"],
                    note="fio failed on a published round without a verify error: the file "
                         "another client had closed could not be read from this one")
            if missing:
                yield critical(
                    self.name, title=f"{len(missing)} published round(s) were gone",
                    subject=pod, detail=detail + f"; missing rounds: {missing}",
                    evidence=evidence, artifacts=[f"{pod}/fio.log"],
                    note="the writer had published these rounds and not yet removed them, "
                         "and this client did not see the file another client had closed")
            if not counts["verified"]:
                yield warning(
                    self.name, title="reader verified no round", subject=pod, detail=detail,
                    evidence=evidence, artifacts=[f"{pod}/fio.log"],
                    note="nothing was read across clients, so the run says nothing about "
                         "cross-client consistency on this volume")
            elif lapsed:
                yield warning(
                    self.name, title=f"reader fell behind and left {len(lapsed)} round(s) "
                                     "unread", subject=pod, detail=detail,
                    evidence=evidence, artifacts=[f"{pod}/fio.log"],
                    note="the writer removed these rounds before the reader reached them, "
                         "so they were never checked across clients. A larger round_s "
                         "gives a reader more time per round")
            elif not counts["failed"] and not missing:
                yield info(self.name, title=f"reader verified {counts['verified']} round(s)",
                           subject=pod, detail=detail, evidence=evidence)


@dataclass(frozen=True)
class _Window:
    """One stretch of a pod doing no I/O.

    `recovered` is the whole distinction between a freeze and a loss, so it travels with the
    window rather than being re-derived from where it sits in the series.
    """

    seconds: int
    from_offset_s: int
    to_offset_s: int
    migration: str
    recovered: bool


@detector
class Outage(Detector):
    """A sustained window where a pod did no I/O at all.

    Distinct from a checksum failure and from a job error: the I/O neither failed nor
    returned wrong data, it stopped. Short dips are normal during a cutover, so only runs
    at or above `min_seconds` count.

    A stopped volume is reported as one of two things, because they are not the same defect:

      * an I/O **loss** is a gap that was still open when fio stopped. I/O the volume was
        supposed to accept and never did.
      * an I/O **freeze** is a gap that recovered. Every write the application issued was
        eventually taken, so nothing was lost; what the freeze measures is how long an
        application had to survive with the volume gone. A cutover is a freeze by design,
        which is why its *length* is the thing under test and its existence is not.

    Both are CRITICAL — a volume that stops for longer than a cutover should cost is a
    defect either way — but a run that lost I/O and a run that stalled and recovered need
    different next steps, and a report that calls both "outage" hands the reader that work.

    Reported per pod and per kind rather than per window. A pod that stalls repeatedly stalls
    *hundreds* of times in a soak — one run produced 781 qualifying windows at a 10s
    threshold — and a report with 781 entries for one symptom is a report nobody reads to the
    end. The worst windows are named, the rest are counted, and the total downtime is what the
    finding leads with, because "18% of the run did no I/O" is the fact that decides anything.
    """

    name = "fio.outage"
    summary = "a pod's I/O stopped for longer than a cutover should cost — a freeze if it came back, a loss if it did not"  # noqa: E501

    def defaults(self) -> dict:
        return {"min_seconds": 30, "iops_floor": 0.0, "name_worst": 6}

    def detect(self, ev: Evidence) -> Iterable[Finding]:
        pods = ev.pods()
        if not pods:
            raise SkipDetector("no fio pods")
        floor = float(self.opt("iops_floor"))
        need = int(self.opt("min_seconds"))
        migs = ev.migrations()
        saw_series = False

        for pod in pods:
            series = ev.fio_timeseries(pod)
            if not series:
                continue
            saw_series = True
            wall_at = {x.offset_s: x.wall for x in series}
            windows: list[_Window] = []
            run_start: int | None = None
            prev_off: int | None = None
            # None is a sentinel that closes a run still open at the end of the series.
            for s in [*series, None]:
                down = s is not None and s.total_iops <= floor
                if down:
                    assert s is not None  # implied by `down`; stated for the type checker
                    if run_start is None:
                        run_start = s.offset_s
                elif run_start is not None:
                    # A run the sentinel closes was still down when fio stopped: nothing
                    # observed it come back, so it is a loss rather than a freeze.
                    recovered = s is not None
                    end = s.offset_s if s is not None else (prev_off or run_start)
                    dur = end - run_start
                    if dur >= need:
                        w0, w1 = wall_at.get(run_start), wall_at.get(end)
                        mig = attribute_window(migs, w0, w1 or w0) if w0 else None
                        windows.append(_Window(dur, run_start, end,
                                               mig.name if mig else "", recovered))
                    run_start = None
                if s is not None:
                    prev_off = s.offset_s

            if not windows:
                continue
            span = series[-1].offset_s - series[0].offset_s or 1
            # Losses first: both fail the run, but a gap that never closed outranks one that
            # did, and the order findings are emitted in is the order they are read in.
            for kind in ("loss", "freeze"):
                of_kind = [w for w in windows if (w.recovered != (kind == "loss"))]
                if of_kind:
                    yield self._finding(pod, kind, of_kind, span)
        if not saw_series:
            raise SkipDetector("no fio time series available")

    def _finding(self, pod: str, kind: str, windows: list[_Window], span: int) -> Finding:
        show = int(self.opt("name_worst"))
        windows = sorted(windows, key=lambda w: -w.seconds)
        downtime = sum(w.seconds for w in windows)
        named = ", ".join(
            f"{w.seconds}s at +{w.from_offset_s}s"
            + (f" ({w.migration})" if w.migration else " (no migration)")
            for w in windows[:show])
        during = sorted({w.migration for w in windows if w.migration})
        if kind == "loss":
            title = (f"I/O LOSS: stopped {len(windows)}x for {downtime}s total "
                     f"({downtime / span:.0%} of the run) and never resumed, "
                     f"worst {windows[0].seconds}s")
            meaning = ("I/O was still dead when fio stopped, so these are writes the volume "
                       "was supposed to accept and never did. ")
        else:
            title = (f"I/O froze {len(windows)}x for {downtime}s total "
                     f"({downtime / span:.0%} of the run), worst {windows[0].seconds}s, "
                     "all recovered")
            meaning = ("Every freeze recovered, so no I/O was lost — what this measures is "
                       "how long an application had to survive with the volume gone. ")
        return critical(
            self.name,
            title=title,
            subject=pod,
            detail=named + (f", and {len(windows) - show} more" if len(windows) > show else ""),
            evidence={"kind": kind, "windows": len(windows), "downtime_s": downtime,
                      "worst_s": windows[0].seconds,
                      "fraction_of_run": round(downtime / span, 4),
                      "migrations": during,
                      "worst_windows": [{"seconds": w.seconds,
                                         "from_offset_s": w.from_offset_s,
                                         "to_offset_s": w.to_offset_s,
                                         "migration": w.migration,
                                         "recovered": w.recovered}
                                        for w in windows[:show]]},
            note=meaning + (
                "Windows are attributed to the migration they share the most seconds with; "
                f"{len(during)} migration(s) are implicated here."
                if during else
                "None of these windows overlap a migration, so the cause is "
                "elsewhere — check the fabric and the node's own health."),
        )


@detector
class Throughput(Detector):
    """A pod whose average IOPS is far below its peers.

    A weak signal on its own, which is why it is a WARNING: a pod on a shared subsystem that
    is being migrated repeatedly will legitimately lag. It earns its place next to the other
    detectors — a pod that is both slow and the subject of an ANA finding is a different
    story from one that is merely slow.
    """

    name = "fio.throughput-outlier"
    summary = "a pod whose average IOPS is far below the run's median"

    def defaults(self) -> dict:
        # `exclude` leaves out instances whose name contains any of these. The churn pods'
        # (workload.pnfs-churn) live for minutes, mostly laying out their file, so their
        # average says nothing about the volume and would drag the median down. The
        # cross-read writers and readers (workload.pnfs) idle between rounds, so theirs
        # would too.
        return {"min_fraction_of_median": 0.5, "min_pods": 4,
                "exclude": ["-fio-churn-", "-fio-xw-", "-fio-xr-"]}

    def detect(self, ev: Evidence) -> Iterable[Finding]:
        exclude = list(self.opt("exclude") or [])
        jobs = [j for j in ev.fio_jobs()
                if j.total_iops > 0 and not any(x in j.pod for x in exclude)]
        if len(jobs) < int(self.opt("min_pods")):
            raise SkipDetector(f"needs at least {self.opt('min_pods')} pods with I/O, "
                               f"got {len(jobs)}")
        vals = sorted(j.total_iops for j in jobs)
        median = vals[len(vals) // 2]
        frac = float(self.opt("min_fraction_of_median"))
        for j in jobs:
            if j.total_iops < median * frac:
                yield warning(
                    self.name,
                    title=f"{j.total_iops:.0f} IOPS against a median of {median:.0f}",
                    subject=j.pod,
                    evidence={"total_iops": j.total_iops, "median_iops": median,
                              "fraction": round(j.total_iops / median, 3)},
                )
