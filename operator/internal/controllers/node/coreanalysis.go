// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// The latest end of a node's SPDK process, and the analysis of the core a
// crash left (design-spdk-termination-capture.md §9).
//
// The control plane says how the process ended (StorageNode
// status.lastTermination, read from the node's reading). A crash leaves a core
// on the worker and no stack in the log, so for one the controller runs a Job
// on that worker, from the exact image that crashed, which runs gdb over the
// core: symbols only match the build that wrote it. The Job's summary comes
// back in its termination message; the full output stays on the worker.

import (
	"context"
	"fmt"
	"hash/fnv"
	"path"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const (
	coreAnalysisContainer = "core-analysis"
	coreAnalysisJobPrefix = "sn-core-"
	// coreAnalysisComponent labels the analysis Jobs, so they can be listed.
	coreAnalysisComponent = "spdk-core-analysis"
	// spdkBinary is where the SPDK image keeps the process that crashed.
	spdkBinary = "/root/spdk/ultra/build_bdts/bdts"
	// terminationRecords is where the node agent keeps its records on the worker;
	// each end's directory gets the full gdb output beside its log.
	terminationRecords = "/var/simplyblock/spdk-terminations"
	// coreAnalysisOutputFile is the full gdb output's name in that directory.
	coreAnalysisOutputFile = "core-analysis.txt"
	// maxCoreFrames is how many of the faulting thread's frames the status keeps.
	maxCoreFrames = 20
	maxFrameChars = 300

	coreAnalysisDeadlineSeconds = int64(600)
	coreAnalysisTTLSeconds      = int32(3600)

	// maxCoreAnalysisAttempts is how many times an analysis whose pod the
	// worker refused is started. coreAnalysisRetryDelay outlasts the kubelet's
	// five-minute DiskPressure transition period, which a large core starts.
	maxCoreAnalysisAttempts = 4
	coreAnalysisRetryDelay  = 6 * time.Minute
)

// coreAnalysisNow is the clock a refused analysis is retried by.
var coreAnalysisNow = time.Now

// The categories whose end leaves a core worth reading: the crashes, and an
// abort the control plane could not place, whose stack is the only clue left.
func coreWanted(t *simplyblockv1alpha2.StorageNodeTermination) bool {
	if t == nil || t.Core == "" {
		return false
	}
	switch t.Category {
	case "seg_fault", "fatal_signal":
		return true
	case "self_abort":
		return t.Cause == "other"
	}
	return false
}

// setLastTermination puts the control plane's latest end into the status. The
// analysis of an end stays with that end; a new end starts without one. A
// reading that carries none leaves the status as it is: an older control
// plane says nothing about ends, which is not that there were none.
func setLastTermination(status *simplyblockv1alpha2.StorageNodeStatus, t *subscriptions.SpdkTermination) {
	if t == nil || t.ID == "" {
		return
	}
	if previous := status.LastTermination; previous != nil && endedBefore(t.ID, previous.ID) {
		// A stale write in the control plane can put an older end back for a
		// while; following it would drop the newer end and its analysis.
		return
	}
	var analysis *simplyblockv1alpha2.StorageNodeCoreAnalysis
	if previous := status.LastTermination; previous != nil && previous.ID == t.ID {
		analysis = previous.CoreAnalysis
	}
	next := &simplyblockv1alpha2.StorageNodeTermination{
		ID:           t.ID,
		EndedAt:      t.EndedAt,
		Category:     t.Category,
		Cause:        t.Cause,
		Detail:       t.Detail,
		Planned:      t.Planned,
		KillReason:   t.KillReason,
		ImageDigest:  t.ImageID,
		Core:         t.Core,
		CoreAnalysis: analysis,
	}
	if t.ExitCode >= 0 {
		next.ExitCode = ptr.To(t.ExitCode)
	}
	status.LastTermination = next
}

// endedBefore reports whether the end id names ended before the end other
// names. The agent names each end spdk_<rpc port>-<UTC stamp>, so two ends of
// one port order by their stamps; ends of different ports are not compared.
func endedBefore(id, other string) bool {
	port, stamp, ok := strings.Cut(id, "-")
	otherPort, otherStamp, otherOK := strings.Cut(other, "-")
	return ok && otherOK && port == otherPort && stamp < otherStamp
}

// hostCorePath is where on the worker the core is that the node agent found:
// the agent sees the worker's /var/crash and systemd-coredump's directory under
// /host, and /var/simplyblock as /etc/simplyblock.
func hostCorePath(agentPath string) (string, bool) {
	for agent, host := range map[string]string{
		"/host/var/crash/":                "/var/crash/",
		"/host/var/lib/systemd/coredump/": "/var/lib/systemd/coredump/",
		"/etc/simplyblock/":               "/var/simplyblock/",
	} {
		if strings.HasPrefix(agentPath, agent) {
			rest := strings.TrimPrefix(agentPath, agent)
			if rest == "" || strings.Contains(rest, "..") {
				return "", false
			}
			return host + rest, true
		}
	}
	return "", false
}

// analysisImage is the image to read the core with: the one the process ran,
// by digest, when the runtime reported one that can be pulled. Otherwise the
// node's current SPDK image, which is exact only if it has not moved since,
// and the second result says so.
func analysisImage(t *simplyblockv1alpha2.StorageNodeTermination, node *simplyblockv1alpha2.StorageNode) (string, bool) {
	id := strings.TrimPrefix(t.ImageDigest, "docker-pullable://")
	if strings.Contains(id, "@sha256:") {
		return id, true
	}
	return node.Status.SpdkImage, false
}

// coreAnalysisJobName is the one Job of one end of one node, so a retried
// reconcile finds the Job it created rather than creating another.
//
// A retry after the worker refused the pod is a new Job, so its name carries
// the attempt.
func coreAnalysisJobName(node *simplyblockv1alpha2.StorageNode, terminationID string, attempt int32) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(string(node.UID) + "/" + terminationID))
	id := strings.ReplaceAll(node.Status.UUID, "-", "")
	if len(id) > 12 {
		id = id[:12]
	}
	name := fmt.Sprintf("%s%s-%08x", coreAnalysisJobPrefix, id, h.Sum32())
	if attempt > 1 {
		name = fmt.Sprintf("%s-%d", name, attempt)
	}
	return name
}

// coreAnalysisScript reads the core with gdb: the full output to the worker,
// and the signal and the faulting thread's frames to the termination message,
// which the controller reads back. It exits non-zero when gdb read no stack.
const coreAnalysisScript = `set -u
out="/out/$TERMINATION_ID"
mkdir -p "$out"
core="/core/$CORE_FILE"
work="$core"
case "$core" in
*.zst)
  if ! command -v zstd >/dev/null 2>&1; then
    echo "the image has no zstd, so it cannot read the compressed core $CORE_FILE" >/dev/termination-log
    exit 2
  fi
  work=/work/core
  if ! zstd -d -q -f -o "$work" "$core"; then
    echo "decompressing the core $CORE_FILE failed" >/dev/termination-log
    exit 2
  fi
  ;;
esac
gdb -batch -nx -ex "set pagination off" -ex "info sharedlibrary" -ex "info threads" \
  -ex "thread apply all bt" -ex "bt full" "$SPDK_BINARY" "$work" >"$out/core-analysis.txt" 2>&1
gdb -batch -nx -ex "set pagination off" -ex "bt 20" "$SPDK_BINARY" "$work" 2>/dev/null |
  grep -E '^Program terminated|^#[0-9]+ ' | cut -c1-300 | head -c 4000 >/dev/termination-log
if ! grep -q '^#0 ' /dev/termination-log; then
  echo "gdb read no stack from the core $CORE_FILE" >>/dev/termination-log
  exit 3
fi
`

// buildCoreAnalysisJob is the Job that reads the core at hostCore, on the
// node's worker, from image.
func buildCoreAnalysisJob(
	node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
	t *simplyblockv1alpha2.StorageNodeTermination, hostCore, image string, attempt int32,
) *batchv1.Job {
	directoryOrCreate := corev1.HostPathDirectoryOrCreate
	var tolerations []corev1.Toleration
	if cluster != nil && cluster.Spec.StorageNodes != nil {
		tolerations = cluster.Spec.StorageNodes.Tolerations
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      coreAnalysisJobName(node, t.ID, attempt),
			Namespace: node.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/component":      coreAnalysisComponent,
				"storage.simplyblock.io/node-uuid": node.Status.UUID,
			},
			OwnerReferences: []metav1.OwnerReference{
				*metav1.NewControllerRef(node, simplyblockv1alpha2.GroupVersion.WithKind("StorageNode")),
			},
		},
		Spec: batchv1.JobSpec{
			// The core does not change, so neither would a second reading of it.
			BackoffLimit:            ptr.To(int32(0)),
			ActiveDeadlineSeconds:   ptr.To(coreAnalysisDeadlineSeconds),
			TTLSecondsAfterFinished: ptr.To(coreAnalysisTTLSeconds),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app.kubernetes.io/component": coreAnalysisComponent},
				},
				Spec: corev1.PodSpec{
					RestartPolicy: corev1.RestartPolicyNever,
					// The core is on that worker's disk, so the Job runs there,
					// and tolerates what the storage pods there tolerate.
					NodeName:    node.Spec.WorkerNode,
					Tolerations: tolerations,
					Volumes: []corev1.Volume{
						{Name: "core", VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{Path: path.Dir(hostCore)}}},
						{Name: "out", VolumeSource: corev1.VolumeSource{
							HostPath: &corev1.HostPathVolumeSource{Path: terminationRecords, Type: &directoryOrCreate}}},
						{Name: "work", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
					},
					Containers: []corev1.Container{{
						Name:            coreAnalysisContainer,
						Image:           image,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/bin/sh", "-c", coreAnalysisScript},
						Env: []corev1.EnvVar{
							{Name: "TERMINATION_ID", Value: t.ID},
							{Name: "CORE_FILE", Value: path.Base(hostCore)},
							{Name: "SPDK_BINARY", Value: spdkBinary},
						},
						// The image's user is not root, and cores are root's.
						// Reading them needs nothing more than that.
						SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To(int64(0)), RunAsGroup: ptr.To(int64(0))},
						VolumeMounts: []corev1.VolumeMount{
							{Name: "core", MountPath: "/core", ReadOnly: true},
							{Name: "out", MountPath: "/out"},
							{Name: "work", MountPath: "/work"},
						},
						Resources: corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("100m"),
								corev1.ResourceMemory: resource.MustParse("512Mi"),
							},
							Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("2Gi")},
						},
					}},
				},
			},
		},
	}
}

// parseCoreAnalysis reads the Job's termination message: the signal gdb
// found, and the faulting thread's frames.
func parseCoreAnalysis(message string) (signal string, frames []string) {
	for _, line := range strings.Split(message, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "Program terminated with signal "):
			rest := strings.TrimPrefix(line, "Program terminated with signal ")
			signal, _, _ = strings.Cut(rest, ",")
		case strings.HasPrefix(line, "#") && len(frames) < maxCoreFrames:
			if len(line) > maxFrameChars {
				line = line[:maxFrameChars]
			}
			// gdb prints the current frame on loading the core, and bt again.
			if n := len(frames); n > 0 && frames[n-1] == line {
				continue
			}
			frames = append(frames, line)
		}
	}
	return signal, frames
}

// analyseCore runs the core analysis of the node's latest end, one step per
// pass: start the Job, then read its result once it has finished. It returns
// the analysis to record, or nil when there is nothing to change.
func (r *StorageNodeReconciler) analyseCore(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
) (*simplyblockv1alpha2.StorageNodeCoreAnalysis, error) {
	t := node.Status.LastTermination
	if !coreWanted(t) || node.Spec.WorkerNode == "" {
		return nil, nil
	}
	current := t.CoreAnalysis
	if current != nil && current.State != simplyblockv1alpha2.CoreAnalysisPending {
		return nil, nil
	}
	if current == nil || current.Job == "" {
		if current != nil && current.RetryAt != nil && coreAnalysisNow().Before(current.RetryAt.Time) {
			return nil, nil
		}
		var attempts int32
		if current != nil {
			attempts = current.Attempts
		}
		return r.startCoreAnalysis(ctx, node, cluster, t, attempts+1)
	}

	var job batchv1.Job
	if err := r.Get(ctx, types.NamespacedName{Namespace: node.Namespace, Name: current.Job}, &job); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, err
		}
		failed := *current
		failed.State, failed.Message = simplyblockv1alpha2.CoreAnalysisFailed, "the analysis Job is gone before it finished"
		return &failed, nil
	}
	if job.Status.Succeeded == 0 && job.Status.Failed == 0 {
		return nil, nil
	}
	pods, err := r.jobPods(ctx, &job)
	if err != nil {
		return nil, err
	}
	if job.Status.Succeeded == 0 {
		if refusal, refused := refusedBeforeRunning(pods); refused {
			return r.retryRefusedAnalysis(ctx, &job, current, refusal)
		}
	}
	message := jobTerminationMessage(pods)
	done := *current
	done.Signal, done.Frames = parseCoreAnalysis(message)
	done.RetryAt = nil
	if job.Status.Succeeded > 0 && len(done.Frames) > 0 {
		done.State, done.Message = simplyblockv1alpha2.CoreAnalysisAnalyzed, ""
	} else {
		done.State = simplyblockv1alpha2.CoreAnalysisFailed
		done.Message = firstNonEmpty(strings.TrimSpace(message),
			firstNonEmpty(jobFailure(&job), "the analysis Job failed without saying why"))
		if len(done.Message) > maxFrameChars {
			done.Message = done.Message[:maxFrameChars]
		}
	}
	return &done, nil
}

// startCoreAnalysis creates the analysis Job for attempt and returns the
// Pending analysis on it.
func (r *StorageNodeReconciler) startCoreAnalysis(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
	t *simplyblockv1alpha2.StorageNodeTermination, attempt int32,
) (*simplyblockv1alpha2.StorageNodeCoreAnalysis, error) {
	hostCore, ok := hostCorePath(t.Core)
	if !ok {
		return &simplyblockv1alpha2.StorageNodeCoreAnalysis{State: simplyblockv1alpha2.CoreAnalysisFailed,
			Message: fmt.Sprintf("the core %s is not in a directory the analysis can mount", t.Core)}, nil
	}
	image, exact := analysisImage(t, node)
	if image == "" {
		return &simplyblockv1alpha2.StorageNodeCoreAnalysis{State: simplyblockv1alpha2.CoreAnalysisFailed,
			Message: "no image is known that the process ran, so its symbols cannot be matched"}, nil
	}
	job := buildCoreAnalysisJob(node, cluster, t, hostCore, image, attempt)
	if err := r.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, err
	}
	pending := &simplyblockv1alpha2.StorageNodeCoreAnalysis{
		State: simplyblockv1alpha2.CoreAnalysisPending, Job: job.Name, Image: image, Attempts: attempt,
		Output: path.Join(terminationRecords, t.ID, coreAnalysisOutputFile),
	}
	if !exact {
		pending.Message = "the image is the node's current one, not a digest of the one that crashed; " +
			"its symbols match only if it has not changed since"
	}
	return pending, nil
}

// retryRefusedAnalysis deletes a Job whose pod the worker refused and waits
// to start another, or, after maxCoreAnalysisAttempts, fails the analysis.
// A refused pod never read the core, so the refusal says nothing about it.
func (r *StorageNodeReconciler) retryRefusedAnalysis(
	ctx context.Context, job *batchv1.Job, current *simplyblockv1alpha2.StorageNodeCoreAnalysis, refusal string,
) (*simplyblockv1alpha2.StorageNodeCoreAnalysis, error) {
	next := *current
	attempts := max(current.Attempts, 1)
	if attempts >= maxCoreAnalysisAttempts {
		next.State = simplyblockv1alpha2.CoreAnalysisFailed
		next.RetryAt = nil
		next.Message = fmt.Sprintf("the worker refused the analysis pod %d times, last: %s", attempts, refusal)
		if len(next.Message) > maxFrameChars {
			next.Message = next.Message[:maxFrameChars]
		}
		return &next, nil
	}
	if err := r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil &&
		!apierrors.IsNotFound(err) {
		return nil, err
	}
	retryAt := metav1.NewTime(coreAnalysisNow().Add(coreAnalysisRetryDelay))
	next.Job, next.Attempts, next.RetryAt = "", attempts, &retryAt
	next.Message = fmt.Sprintf("the worker refused the analysis pod (%s); trying again at %s",
		refusal, retryAt.UTC().Format(time.RFC3339))
	if len(next.Message) > maxFrameChars {
		next.Message = next.Message[:maxFrameChars]
	}
	return &next, nil
}

// refusedBeforeRunning reports whether every pod of a failed Job was refused
// by its worker before a container started (Evicted at admission, OutOfcpu,
// NodeAffinity, ...), and the refusal.
func refusedBeforeRunning(pods []corev1.Pod) (string, bool) {
	refusal := ""
	for _, pod := range pods {
		if pod.Status.Phase != corev1.PodFailed || pod.Status.Reason == "" {
			return "", false
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.State.Running != nil || cs.State.Terminated != nil || cs.LastTerminationState.Terminated != nil {
				return "", false
			}
		}
		refusal = strings.TrimSpace(pod.Status.Reason + ": " + pod.Status.Message)
	}
	return refusal, refusal != ""
}

// jobFailure is the reason the Job itself gives for failing, such as
// DeadlineExceeded, "" when it gives none.
func jobFailure(job *batchv1.Job) string {
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			return strings.TrimSpace(c.Reason + ": " + c.Message)
		}
	}
	return ""
}

func (r *StorageNodeReconciler) jobPods(ctx context.Context, job *batchv1.Job) ([]corev1.Pod, error) {
	var pods corev1.PodList
	if err := r.List(ctx, &pods, client.InNamespace(job.Namespace),
		client.MatchingLabels{"job-name": job.Name}); err != nil {
		return nil, err
	}
	return pods.Items, nil
}

// jobTerminationMessage is what the analysis container left in its
// termination message, "" when it left none.
func jobTerminationMessage(pods []corev1.Pod) string {
	for _, pod := range pods {
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == coreAnalysisContainer && cs.State.Terminated != nil {
				return cs.State.Terminated.Message
			}
		}
	}
	return ""
}

// syncCoreAnalysis takes the core analysis of the node's latest end one step
// further and records it, announcing how it ended once. It never fails the
// pass: an analysis that cannot be started now is started on the next one.
func (r *StorageNodeReconciler) syncCoreAnalysis(
	ctx context.Context, node *simplyblockv1alpha2.StorageNode, cluster *simplyblockv1alpha2.StorageCluster,
) {
	analysis, err := r.analyseCore(ctx, node, cluster)
	if err != nil {
		logf.FromContext(ctx).Error(err, "core analysis of the last SPDK end not advanced")
		return
	}
	if analysis == nil {
		return
	}
	id := node.Status.LastTermination.ID
	if err := r.writeStatus(ctx, node, func(status *simplyblockv1alpha2.StorageNodeStatus) {
		if status.LastTermination != nil && status.LastTermination.ID == id {
			status.LastTermination.CoreAnalysis = analysis
		}
	}); err != nil {
		logf.FromContext(ctx).Error(err, "core analysis of the last SPDK end not recorded")
		return
	}
	r.announceCoreAnalysis(node, id, analysis)
}

// announceCoreAnalysis records an analysis that ended: what the core says, or
// why it says nothing.
func (r *StorageNodeReconciler) announceCoreAnalysis(
	node *simplyblockv1alpha2.StorageNode, id string, a *simplyblockv1alpha2.StorageNodeCoreAnalysis,
) {
	switch a.State {
	case simplyblockv1alpha2.CoreAnalysisAnalyzed:
		top := a.Frames
		if len(top) > 3 {
			top = top[:3]
		}
		r.emit(node, corev1.EventTypeNormal, SpdkCoreAnalyzed, fmt.Sprintf(
			"The core of SPDK end %s on node %s shows %s at: %s (full output on worker %s at %s)",
			id, node.Status.UUID, firstNonEmpty(a.Signal, "a crash"), strings.Join(top, " | "),
			node.Spec.WorkerNode, a.Output))
	case simplyblockv1alpha2.CoreAnalysisFailed:
		r.emit(node, corev1.EventTypeWarning, SpdkCoreAnalysisFailed, fmt.Sprintf(
			"The core of SPDK end %s on node %s was not analysed: %s", id, node.Status.UUID, a.Message))
	}
}
