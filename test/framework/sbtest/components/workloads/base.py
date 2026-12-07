# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

"""The base of every fio workload: what it does around the part that makes it specific.

A workload decides what to provision and how to lay pods out, and that is all a subclass
writes: `documents` returns the claims and pods, with every fio instance it plans recorded in
`self._instances`. Everything around it is the same for every workload and lives here:
applying the documents, waiting for the pods, collecting each instance's evidence in the
layout the fio detectors read, and removing what the run created. A new workload is
therefore a new layout, never a new way of driving fio or of leaving evidence behind.
"""

from __future__ import annotations

import concurrent.futures
import json
import time
from typing import Any

from ...core import Component, RunContext
from .. import kube
from . import fio

#: How many fio instances are collected at once.
COLLECT_PARALLEL = 8

#: The label the operator puts on the StorageClasses it creates, and the value that marks
#: the metadata server's state class (MDSStateClassManagedBy in the operator).
LABEL_MANAGED_BY = "storage.simplyblock.io/managed-by"
MDS_STATE_MANAGER = "pnfs-mds"


class FioWorkload(Component):
    """Provision volumes, run fio instances in pods, collect what each instance saw.

    `required`, because a run whose workload never came up is not a passing run: it is no
    run at all, and the detectors have nothing to judge.
    """

    required = True
    namespace_options = {"namespace": "test"}  # noqa: RUF012

    #: How long an instance interrupted after its runtime and grace gets to write its
    #: summary and exit.
    INTERRUPT_GRACE_S = 30

    #: fio's runtime when neither the suite nor the run's duration sets one.
    DEFAULT_RUNTIME_S = 3600

    def defaults(self) -> dict[str, Any]:
        return {
            "namespace": None,  # the run's test namespace when unset
            "ready_timeout_s": 420,
            # How long setup() waits for every fio instance to finish laying out its file
            # and enter the timed run. 420s, operator/test/fio_migration_test.py's wait.
            "io_timeout_s": 420,
            # How long past fio's runtime stop() waits for every instance to exit on its own
            # before interrupting it. 180s, the wait operator/test/fio_migration_test.py gave
            # its pods.
            "stop_timeout_s": 180,
            **fio.FIO_DEFAULTS,
            **self.workload_defaults(),
        }

    def workload_defaults(self) -> dict[str, Any]:
        """The subclass's own options, and its overrides of the shared ones."""
        return {}

    def __init__(self, **options: Any) -> None:
        super().__init__(**options)
        self._pods: list[str] = []
        self._instances: list[fio.FioInstance] = []
        self._created_scs: list[str] = []
        self._io_started: float | None = None   # when every instance was in the timed run

    # ── what a subclass writes ──────────────────────────────────────────────────────

    def documents(self, ctx: RunContext) -> list[dict]:
        """The claims and pods to apply, with `_pods` and `_instances` filled in."""
        raise NotImplementedError

    def after_running(self, ctx: RunContext) -> None:
        """Read back what the cluster decided, once every pod runs. Optional."""

    def after_collect(self, ctx: RunContext) -> None:
        """Collect what is specific to the workload, after every instance's evidence."""

    def timed_instances(self) -> list[fio.FioInstance]:
        """The instances setup() waits for to enter fio's timed run. All of them unless a
        subclass runs instances that never print a timed-run status."""
        return list(self._instances)

    def selector(self, ctx: RunContext) -> str:
        """The label selector teardown deletes pods and claims by."""
        return f"sbtest={ctx.run_id}"

    # ── the lifecycle ───────────────────────────────────────────────────────────────

    def _resolve_runtime(self, ctx: RunContext) -> None:
        """Settle fio's runtime before anything is built from it.

        The run waits for fio to finish its runtime (see stop), so fio's runtime is the
        run's length, and the run's --duration is what sets it. A suite's runtime_s
        overrides it only when set, and an hour stands in when neither is, as for a
        collect without a duration.
        """
        explicit = int(self.opt("runtime_s") or 0)
        duration = int(float(ctx.shared.get("run.duration_s") or 0))
        runtime = explicit or duration or self.DEFAULT_RUNTIME_S
        self.options["runtime_s"] = runtime
        source = "runtime_s" if explicit else "the run's duration" if duration else "the default"
        ctx.log.info(f"{self.name}: fio runtime {runtime}s, from {source}")

    def setup(self, ctx: RunContext) -> None:
        self._resolve_runtime(ctx)
        docs = self.documents(ctx)
        kube.run(["-n", self.opt("namespace"), "apply", "-f", "-"],
                 stdin="\n---\n".join(json.dumps(d) for d in docs))
        fio.wait_running(ctx, self.name, self.opt("namespace"), self._pods,
                         float(self.opt("ready_timeout_s")))
        # The runtime clock starts with the timed run, not with the pods: fio's runtime
        # does not count the layout before it.
        fio.wait_io_flowing(ctx, self.name, self.opt("namespace"), self.timed_instances(),
                            float(self.opt("io_timeout_s")))
        self._io_started = time.time()
        self._release_untimed(ctx)
        self.after_running(ctx)

    def _release_untimed(self, ctx: RunContext) -> None:
        """Tell every instance setup() did not wait for that the timed run has started.

        Such an instance, a cross-read round pod, waits for <logdir>/start before it starts
        its own clock, so it runs alongside the timed run rather than from its pod's start.
        One that is not told starts on its own once its wait is up.
        """
        ns = self.opt("namespace")
        timed = {(i.pod, i.container) for i in self.timed_instances()}
        for inst in self._instances:
            if (inst.pod, inst.container) in timed:
                continue
            out = kube.exec_sh(ns, inst.pod, f"touch {inst.logdir}/start && echo released",
                               container=inst.container, timeout=30)
            if "released" not in out:
                ctx.log.warn(f"{self.name}: could not release {inst.pod}/{inst.container} "
                             "for the timed run; it starts on its own when its wait is up")

    def stop(self, ctx: RunContext) -> None:
        """Wait for every fio instance to finish its runtime, and interrupt only stragglers.

        fio writes its JSON summary, its time series and, through the container script,
        its exit code when it exits, and verifies what is outstanding when its runtime ends.
        Suites set fio's runtime past the run's duration so fio never goes idle first, so a
        run collected when its duration ends would have none of that: no checksum or
        job-error verdict, and a result that judged no I/O. So the run waits out fio's
        remaining runtime, counted from when every instance entered the timed run, as
        operator/test/fio_migration_test.py did, plus stop_timeout_s of grace. An instance still running after that is interrupted, so a stuck fio
        cannot hang the run, and said to be, since its verification ended early.
        """
        ns = self.opt("namespace")
        started = self._io_started or time.time()
        deadline = started + float(self.opt("runtime_s")) + float(self.opt("stop_timeout_s"))
        remaining = deadline - time.time()
        if remaining > 0:
            ctx.log.info(f"{self.name}: waiting up to {remaining:.0f}s for fio to finish its "
                         "runtime in every instance")
        pending = self._wait_exited(ns, list(self._instances), deadline)
        if pending:
            ctx.log.warn(f"{self.name}: {len(pending)} fio instance(s) still running past "
                         "their runtime and grace; interrupting them, so their verification "
                         "ends early: " + ", ".join(f"{i.pod}/{i.container}" for i in pending))
            for inst in pending:
                kube.exec_sh(ns, inst.pod, "pkill -INT -x fio 2>/dev/null; true",
                             container=inst.container, timeout=30)
            pending = self._wait_exited(ns, pending, time.time() + self.INTERRUPT_GRACE_S)
        if pending:
            ctx.log.warn(f"{self.name}: {len(pending)} fio instance(s) did not exit even when "
                         "interrupted, so their summaries are missing: "
                         + ", ".join(f"{i.pod}/{i.container}" for i in pending))
        else:
            ctx.log.info(f"{self.name}: every fio instance has exited")

    def _wait_exited(self, ns: str, instances: list[fio.FioInstance],
                     deadline: float) -> list[fio.FioInstance]:
        """The instances that had not written their exit code by deadline. Checked at
        least once, so a deadline already past still reports what has exited."""
        pending = list(instances)
        while True:
            pending = [i for i in pending if not kube.exec_sh(
                ns, i.pod, f"cat {i.logdir}/fio.rc 2>/dev/null",
                container=i.container, timeout=30).strip()]
            if not pending or time.time() >= deadline:
                return pending
            time.sleep(2)

    def collect(self, ctx: RunContext) -> None:
        ns = self.opt("namespace")
        migs = ctx.shared.get("migrations") or []
        # Each instance is a few kubectl calls of its own, and one after another they took
        # 40-47 s for 16 instances. In parallel, bounded so the API server is not flooded.
        # An instance's failure still surfaces after the others have been collected.
        with concurrent.futures.ThreadPoolExecutor(max_workers=COLLECT_PARALLEL) as pool:
            futures = [pool.submit(fio.collect_instance, ctx, ns, inst, migs)
                       for inst in self._instances]
        for future in futures:
            future.result()
        self.after_collect(ctx)
        ctx.log.info(f"{self.name}: collected {len(self._instances)} fio instance(s) from "
                     f"{len(self._pods)} pod(s)")

    def teardown(self, ctx: RunContext) -> None:
        if ctx.shared.get("keep"):
            ctx.log.info(f"{self.name}: keep set; leaving {len(self._pods)} pod(s), their "
                         "claims and the StorageClasses in place")
            return
        ns, selector = self.opt("namespace"), self.selector(ctx)
        kube.run(["-n", ns, "delete", "pod", "-l", selector, "--ignore-not-found",
                  "--grace-period=5"], check=False, timeout=300)
        kube.run(["-n", ns, "delete", "pvc", "-l", selector, "--ignore-not-found"],
                 check=False, timeout=300)
        for sc in self._created_scs:
            kube.run(["delete", "sc", sc, "--ignore-not-found"], check=False)
        ctx.log.info(f"{self.name}: removed pods, claims and StorageClasses")

    # ── helpers for subclasses ──────────────────────────────────────────────────────

    def fio_container(self, inst: fio.FioInstance, script: str, mount: str) -> dict:
        """A container running one fio instance's script (see fio.container_script), with
        the data volume at mount and the log directory."""
        return {
            "name": inst.container, "image": str(self.opt("image")),
            "imagePullPolicy": "IfNotPresent",
            "command": ["sh", "-c", script],
            "volumeMounts": [{"name": "data", "mountPath": mount},
                             {"name": "logs", "mountPath": "/logs"}],
            "resources": {"requests": {"cpu": "250m", "memory": "256Mi"}},
        }

    @staticmethod
    def pod_volumes(claim: str) -> list[dict]:
        return [
            {"name": "data", "persistentVolumeClaim": {"claimName": claim}},
            # fio's own logs live on an emptyDir, never on the volume under test:
            # collecting the evidence must not depend on the health of the thing the
            # evidence is about.
            {"name": "logs", "emptyDir": {}},
        ]

    @staticmethod
    def get_storageclass(name: str) -> dict | None:
        cp = kube.run(["get", "sc", name, "-o", "json"], check=False)
        if cp.returncode != 0 or not cp.stdout:
            return None
        return dict(json.loads(cp.stdout))

    @staticmethod
    def source_storageclass(named: str = "") -> str:
        """The simplyblock StorageClass a workload clones its own classes from.

        A named class is used as it is. Unnamed, it is the cluster's own class, found by
        provisioner: the operator names it after the cluster, and the cluster's name changes
        with every install, so a suite that wrote it down would break on the next one. More
        than one candidate is an error that names them, because picking one would guess.
        """
        candidates = FioWorkload.simplyblock_storageclasses()
        if named:
            if FioWorkload.get_storageclass(named) is None:
                raise RuntimeError(
                    f"source StorageClass {named} not found; candidates: "
                    f"{', '.join(candidates) or 'none'}. Leave it unset to use the only one")
            return named
        if len(candidates) == 1:
            return candidates[0]
        if not candidates:
            raise RuntimeError(
                "no simplyblock StorageClass to clone; the operator creates one when the "
                "StorageCluster's pool is Active")
        raise RuntimeError(f"several simplyblock StorageClasses ({', '.join(candidates)}); "
                           "set source_storageclass to one of them")

    @staticmethod
    def simplyblock_storageclasses() -> list[str]:
        """The simplyblock block StorageClasses that are not a test artifact.

        `sbtest-` classes are clones from an earlier run, and a pNFS class is already a
        derivative of a pool class: cloning either inherits its overrides. The metadata
        server's state class is the operator's own, reserved for its state disk by an
        admission policy, so a claim from a clone of it is refused.
        """
        cp = kube.run(["get", "sc", "-o", "json"], check=False)
        if cp.returncode != 0 or not cp.stdout:
            return []
        try:
            items = json.loads(cp.stdout).get("items", [])
        except json.JSONDecodeError:
            return []
        return sorted(
            it["metadata"]["name"] for it in items
            if it.get("provisioner") == "csi.simplyblock.io"
            and not it["metadata"]["name"].startswith("sbtest-")
            and it.get("parameters", {}).get("csi.storage.k8s.io/fstype") != "pnfs"
            and (it["metadata"].get("labels") or {}).get(LABEL_MANAGED_BY) != MDS_STATE_MANAGER)

    def apply_storageclass(self, src: dict, name: str, params: dict,
                           binding_mode: str | None = None) -> None:
        """(Re)create a run StorageClass from a source class, and remove it at teardown.

        Always delete-then-create, so a class left behind by a previous run can never be
        silently reused with different parameters.
        """
        kube.run(["delete", "sc", name, "--ignore-not-found"], check=False)
        kube.run(["apply", "-f", "-"], stdin=json.dumps({
            "apiVersion": "storage.k8s.io/v1",
            "kind": "StorageClass",
            "metadata": {"name": name, "labels": {"sbtest-run": "true"}},
            "provisioner": src.get("provisioner", "csi.simplyblock.io"),
            "parameters": params,
            "reclaimPolicy": src.get("reclaimPolicy", "Delete"),
            "volumeBindingMode": binding_mode or src.get("volumeBindingMode",
                                                         "WaitForFirstConsumer"),
            "allowVolumeExpansion": src.get("allowVolumeExpansion", True),
        }))
        self._created_scs.append(name)
