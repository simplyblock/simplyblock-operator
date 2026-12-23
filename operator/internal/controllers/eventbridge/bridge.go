// Package eventbridge records the control plane's event log as Kubernetes
// events on the objects the entries are about
// (docs/designs/design-control-plane-event-bridge.md).
//
// The subscription (cpinformer/subscriptions/eventlog.go) streams each
// cluster's log and queues it; the bridge drains the queue, decides which
// entries are worth an event (rules.go), finds the object each goes on
// (mapping.go), and writes events.k8s.io/v1 Events itself, under names derived
// from the entry, so that seeing an entry twice records it once.
package eventbridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

const (
	// ReportingController is the events' reportingController, by which the
	// bridge's events can be told from the operator's own.
	ReportingController = "simplyblock.io/control-plane-bridge"

	// LevelAnnotation carries the control plane's level of the entry (Info,
	// Warning, Error, Critical) on its event. An event has two types only,
	// so Warning, Error and Critical would all read Warning. With it,
	// `kubectl get events` can show and select the level
	// (docs/runbooks/events.md).
	LevelAnnotation = "storage.simplyblock.io/control-plane-level"

	// ReasonEventsMissed is the Warning on a cluster for a stretch of its log
	// that may not have been recorded (§9.3).
	ReasonEventsMissed = "ControlPlaneEventsMissed"

	// snapshotTail is how many entries the control plane's stream snapshot
	// holds (EVENT_LOG_TAIL). A snapshot this long may not reach back to the
	// last entry recorded.
	snapshotTail = 50

	// backfillLimit is how many entries a backfill asks for.
	backfillLimit = 500

	// firstStartWindow is how far back a bridge with no mark records: the
	// lifetime of an event, so a first start records nothing that would
	// already have expired.
	firstStartWindow = time.Hour

	// actionReadEventLog is the action of the bridge's own events about a log:
	// a gap in it, or entries left out of it.
	actionReadEventLog = "ReadEventLog"

	// holdForDevice is how long an entry about a device whose StorageDevice
	// does not exist yet is held before it goes on the device's node. The
	// control plane writes a device's creation about a second before the
	// operator creates its object.
	holdForDevice = 20 * time.Second

	// retryInterval is how often held entries are tried again.
	retryInterval = 2 * time.Second

	// flushInterval is how often the marks are written to the clusters.
	flushInterval = 30 * time.Second
)

// Source is the event-log subscription as the bridge reads it.
type Source interface {
	Batches() <-chan subscriptions.LogBatch
	TakeOverflow(clusterID string) bool
}

// position is one entry of a log: where the bridge has got to.
type position struct {
	date time.Time
	id   string
}

// after reports whether the entry comes after the position. Entries of the
// same millisecond are told apart by id but not ordered by it, since ids are
// random: another entry of that millisecond counts as after, and a second
// sighting of it is absorbed by its event's name.
func (p position) after(e subscriptions.LogEntry) bool {
	return e.Date.After(p.date) || (e.Date.Equal(p.date) && e.ID != p.id)
}

// Bridge drains the event-log subscription and records events. It runs on
// the leader only: two replicas would each record every entry.
type Bridge struct {
	Client client.Client
	Source Source
	// Backfill reads a cluster's most recent log entries over the API, oldest
	// first, when the stream's tail does not reach back far enough.
	Backfill func(ctx context.Context, clusterID string, limit int) ([]subscriptions.LogEntry, error)
	// Instance is the events' reportingInstance, the pod's name.
	Instance string
	// Now is the clock, time.Now when nil.
	Now func() time.Time

	mapper  mapper
	limiter rateLimiter
	// held are entries waiting for their device's object.
	held []heldEntry
	// marks is, per backend cluster, the newest entry read; dirty those not
	// yet written to the cluster's status.
	marks map[string]position
	dirty map[string]bool
}

// The bridge writes events.k8s.io/v1 Events (granted elsewhere for every
// namespace) and patches StorageCluster status; it reads the objects entries are
// about from the cache.
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotcontents,verbs=get;list;watch

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (b *Bridge) NeedLeaderElection() bool { return true }

// Start implements manager.Runnable: it records batches until ctx ends, writes
// the marks every flushInterval, and once more on the way out.
func (b *Bridge) Start(ctx context.Context) error {
	ticker := time.NewTicker(flushInterval)
	defer ticker.Stop()
	retry := time.NewTicker(retryInterval)
	defer retry.Stop()
	for {
		select {
		case <-ctx.Done():
			// The manager's context is gone; the last write gets one of its own.
			final, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			b.flush(final)
			cancel()
			return nil
		case batch := <-b.Source.Batches():
			b.process(ctx, batch)
		case <-ticker.C:
			b.flush(ctx)
		case <-retry.C:
			b.retryHeld(ctx)
		}
	}
}

// process records one batch of a cluster's log.
func (b *Bridge) process(ctx context.Context, batch subscriptions.LogBatch) {
	log := logf.FromContext(ctx).WithValues("cluster", batch.ClusterID)
	b.init()
	cluster := b.cluster(ctx, batch.ClusterID)
	if cluster == nil {
		log.V(1).Info("no StorageCluster for the log; entries skipped", "entries", len(batch.Entries))
		return
	}
	mark, marked := b.markOf(cluster)

	entries := append([]subscriptions.LogEntry(nil), batch.Entries...)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Date.Before(entries[j].Date) })

	if b.Source.TakeOverflow(batch.ClusterID) && marked && len(entries) > 0 {
		b.missed(ctx, cluster, mark, entries[0].Date, gapQueue)
	}
	if batch.Kind == subscriptions.LogBatchSnapshot && marked && len(entries) >= snapshotTail &&
		entries[0].Date.After(mark.date) {
		entries = b.backfill(ctx, cluster, mark, entries)
	}

	if batch.Kind == subscriptions.LogBatchUpdated {
		for _, e := range entries {
			b.repeat(ctx, cluster, e)
		}
		return
	}

	floor := b.now().Add(-firstStartWindow)
	for _, e := range entries {
		if marked && !mark.after(e) {
			continue
		}
		if marked || e.Date.After(floor) {
			b.forward(ctx, cluster, e)
		}
		mark, marked = position{date: e.Date, id: e.ID}, true
	}
	if marked {
		b.marks[batch.ClusterID] = mark
		b.dirty[batch.ClusterID] = true
	}
}

// backfill reads further back than the tail. It returns what the backfill
// read when that reaches the mark, and otherwise reports the gap and carries
// on with what it has.
func (b *Bridge) backfill(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, mark position, tail []subscriptions.LogEntry,
) []subscriptions.LogEntry {
	read, err := b.Backfill(ctx, cluster.Status.UUID, backfillLimit)
	if err == nil {
		sort.SliceStable(read, func(i, j int) bool { return read[i].Date.Before(read[j].Date) })
	}
	if err != nil || len(read) == 0 || read[0].Date.After(mark.date) {
		logf.FromContext(ctx).Info("the event log could not be read back to the last entry recorded",
			"cluster", cluster.Name, "error", err)
		b.missed(ctx, cluster, mark, tail[0].Date, gapTail)
		if err != nil || len(read) == 0 {
			return tail
		}
	}
	return read
}

// heldEntry is an entry waiting for its device's StorageDevice.
type heldEntry struct {
	clusterID string
	entry     subscriptions.LogEntry
	until     time.Time
}

// forward records one entry, if it is worth an event and its object is not
// over its rate, and counts what became of it. An entry about a device whose
// object does not exist yet is held instead (retryHeld).
func (b *Bridge) forward(ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, e subscriptions.LogEntry) {
	eventType, ok := forwardAs(e)
	if !ok {
		eventsTotal.WithLabelValues(cluster.Namespace, cluster.Name, outcomeDropped).Inc()
		return
	}
	tgt := b.mapper.resolve(ctx, cluster, e)
	if tgt.deviceMissing {
		b.held = append(b.held, heldEntry{clusterID: cluster.Status.UUID, entry: e, until: b.now().Add(holdForDevice)})
		return
	}
	b.record(ctx, cluster, e, tgt, eventType)
}

// retryHeld records each held entry whose device now has its object, and
// each whose hold ran out on the device's node.
func (b *Bridge) retryHeld(ctx context.Context) {
	b.init()
	still := b.held[:0]
	for _, h := range b.held {
		cluster := b.cluster(ctx, h.clusterID)
		if cluster == nil {
			continue
		}
		tgt := b.mapper.resolve(ctx, cluster, h.entry)
		if tgt.deviceMissing && b.now().Before(h.until) {
			still = append(still, h)
			continue
		}
		eventType, _ := forwardAs(h.entry)
		b.record(ctx, cluster, h.entry, tgt, eventType)
	}
	b.held = still
}

// holding reports whether an entry of the cluster is still held.
func (b *Bridge) holding(clusterID string) bool {
	for _, h := range b.held {
		if h.clusterID == clusterID {
			return true
		}
	}
	return false
}

// record writes the entry's event on its target, within its object's rate.
func (b *Bridge) record(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, e subscriptions.LogEntry, tgt target,
	eventType string,
) {
	count := func(outcome string) { eventsTotal.WithLabelValues(cluster.Namespace, cluster.Name, outcome).Inc() }
	if !b.limiter.allow(tgt.regarding, b.now()) {
		b.limiter.suppress(tgt.regarding, reasonOf(e), b.now())
		count(outcomeSuppressed)
		return
	}
	if tgt.regarding == client.Object(cluster) && e.ObjectKind != kindCluster {
		count(outcomeToCluster)
	} else {
		count(outcomeForwarded)
	}
	event, err := b.event(tgt, e, eventType)
	if err == nil {
		err = b.Client.Create(ctx, event)
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		logf.FromContext(ctx).Error(err, "a control-plane log entry could not be recorded",
			"entry", e.ID, "object", tgt.regarding.GetName())
	}
}

// repeat records that an entry repeated: its event's series count follows the
// entry's, the way the events API counts a repetition. An entry not recorded
// yet is recorded with its count.
//
// An update whose count is under two is no repetition: the control plane
// rewrote the entry for another reason (its status, after processing). The
// events API refuses a series count under two, so such an update only makes
// sure the entry has its event.
func (b *Bridge) repeat(ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, e subscriptions.LogEntry) {
	eventType, ok := forwardAs(e)
	if !ok {
		return
	}
	tgt := b.mapper.resolve(ctx, cluster, e)
	if e.Count < 2 {
		event, err := b.event(tgt, e, eventType)
		if err == nil {
			err = b.Client.Create(ctx, event)
		}
		if err != nil && !apierrors.IsAlreadyExists(err) {
			logf.FromContext(ctx).Error(err, "an updated control-plane log entry could not be recorded", "entry", e.ID)
		}
		return
	}
	patch, _ := json.Marshal(map[string]any{"series": map[string]any{
		"count": e.Count, "lastObservedTime": metav1.NewMicroTime(b.now()),
	}})
	existing := &eventsv1.Event{ObjectMeta: metav1.ObjectMeta{
		Namespace: eventNamespace(tgt.regarding), Name: eventName(tgt.regarding.GetName(), e)}}
	err := b.Client.Patch(ctx, existing, client.RawPatch(types.MergePatchType, patch))
	if apierrors.IsNotFound(err) {
		var event *eventsv1.Event
		if event, err = b.event(tgt, e, eventType); err == nil {
			err = b.Client.Create(ctx, event)
		}
	}
	if err != nil && !apierrors.IsAlreadyExists(err) {
		logf.FromContext(ctx).Error(err, "a repeated control-plane log entry could not be counted", "entry", e.ID)
	}
}

// event builds the Event for an entry on its target.
func (b *Bridge) event(tgt target, e subscriptions.LogEntry, eventType string) (*eventsv1.Event, error) {
	regarding, err := b.reference(tgt.regarding)
	if err != nil {
		return nil, err
	}
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: eventNamespace(tgt.regarding), Name: eventName(tgt.regarding.GetName(), e),
			Annotations: map[string]string{LevelAnnotation: e.Level},
		},
		EventTime:           metav1.NewMicroTime(e.Date),
		ReportingController: ReportingController,
		ReportingInstance:   b.instance(),
		Action:              actionOf(e),
		Reason:              reasonOf(e),
		Regarding:           regarding,
		Note:                noteOf(e),
		Type:                eventType,
	}
	if tgt.related != nil {
		related, err := b.reference(tgt.related)
		if err != nil {
			return nil, err
		}
		event.Related = &related
	}
	// The events API counts a repetition in a series, which it accepts from a
	// second occurrence on.
	if e.Count >= 2 {
		event.Series = &eventsv1.EventSeries{Count: int32(min(e.Count, 1<<30)), //nolint:gosec // bounded above
			LastObservedTime: metav1.NewMicroTime(b.now())}
	}
	return event, nil
}

// missed records, once per gap, that entries between the mark and the first
// entry read after it may not have been recorded, and keeps the gap on the
// cluster's status.
//
// It is never rate-limited: a gap is not the limit's to hide.
func (b *Bridge) missed(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster, mark position, to time.Time, cause string,
) {
	gapsTotal.WithLabelValues(cluster.Namespace, cluster.Name, cause).Inc()
	regarding, err := b.reference(cluster)
	if err != nil {
		return
	}
	from := metav1.NewMicroTime(mark.date)
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: cluster.Namespace,
			Name: fmt.Sprintf("%s.cp-missed-%d", cluster.Name, to.UnixMilli())},
		EventTime:           metav1.NewMicroTime(b.now()),
		ReportingController: ReportingController,
		ReportingInstance:   b.instance(),
		Action:              actionReadEventLog,
		Reason:              ReasonEventsMissed,
		Regarding:           regarding,
		Type:                corev1.EventTypeWarning,
		Note: fmt.Sprintf("control-plane log entries between %s and %s may not have been recorded as events, "+
			"because more were written than the stream keeps while they were not being read; "+
			"see sbctl cluster get-logs %s", mark.date.UTC().Format(time.RFC3339Nano),
			to.UTC().Format(time.RFC3339Nano), cluster.Status.UUID),
	}
	if err := b.Client.Create(ctx, event); err != nil && !apierrors.IsAlreadyExists(err) {
		logf.FromContext(ctx).Error(err, "the gap in the control-plane event log could not be recorded")
	}
	// The event is what a reader sees; a status write that fails is logged by
	// patchStatus and the gap stays reported by the event.
	_ = b.patchStatus(ctx, cluster, func(st *simplyblockv1alpha2.ControlPlaneEventsStatus) {
		st.LastGap = &simplyblockv1alpha2.ControlPlaneLogGap{From: &from, To: metav1.NewMicroTime(to)}
	})
}

// flush writes every mark that moved to its cluster's status, and tells each
// object whose minute is up what it lost to the rate limit.
func (b *Bridge) flush(ctx context.Context) {
	b.init()
	for _, s := range b.limiter.due(b.now()) {
		b.summarize(ctx, s)
	}
	for clusterID := range b.dirty {
		// The mark stays before an entry still held, so a restart reads it
		// again; the event names keep what was recorded from being recorded
		// twice.
		if b.holding(clusterID) {
			continue
		}
		cluster := b.cluster(ctx, clusterID)
		if cluster == nil {
			delete(b.dirty, clusterID)
			continue
		}
		mark := b.marks[clusterID]
		err := b.patchStatus(ctx, cluster, func(st *simplyblockv1alpha2.ControlPlaneEventsStatus) {
			st.LastForwarded = &simplyblockv1alpha2.ControlPlaneLogPosition{
				Date: metav1.NewMicroTime(mark.date), ID: mark.id}
		})
		if err == nil {
			delete(b.dirty, clusterID)
		}
	}
}

// summarize records an object's suppression as one Normal event.
func (b *Bridge) summarize(ctx context.Context, s *suppression) {
	regarding, err := b.reference(s.object)
	if err != nil {
		return
	}
	event := &eventsv1.Event{
		ObjectMeta: metav1.ObjectMeta{Namespace: eventNamespace(s.object),
			Name: fmt.Sprintf("%s.cp-suppressed-%d", s.object.GetName(), s.since.UnixMilli())},
		EventTime:           metav1.NewMicroTime(b.now()),
		ReportingController: ReportingController,
		ReportingInstance:   b.instance(),
		Action:              actionReadEventLog,
		Reason:              ReasonEventsSuppressed,
		Regarding:           regarding,
		Type:                corev1.EventTypeNormal,
		Note:                s.summary(),
	}
	if err := b.Client.Create(ctx, event); err != nil && !apierrors.IsAlreadyExists(err) {
		logf.FromContext(ctx).Error(err, "the suppressed control-plane events could not be summarized",
			"object", s.object.GetName())
	}
}

// patchStatus changes the cluster's controlPlaneEvents status.
func (b *Bridge) patchStatus(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
	change func(*simplyblockv1alpha2.ControlPlaneEventsStatus),
) error {
	base := cluster.DeepCopy()
	if cluster.Status.ControlPlaneEvents == nil {
		cluster.Status.ControlPlaneEvents = &simplyblockv1alpha2.ControlPlaneEventsStatus{}
	}
	change(cluster.Status.ControlPlaneEvents)
	err := b.Client.Status().Patch(ctx, cluster, client.MergeFrom(base))
	if err != nil {
		logf.FromContext(ctx).Error(err, "the event bridge's position could not be written", "cluster", cluster.Name)
	}
	return err
}

// markOf is where the bridge has got to in the cluster's log: in memory, or
// as the cluster's status last recorded it.
func (b *Bridge) markOf(cluster *simplyblockv1alpha2.StorageCluster) (position, bool) {
	if mark, ok := b.marks[cluster.Status.UUID]; ok {
		return mark, true
	}
	if st := cluster.Status.ControlPlaneEvents; st != nil && st.LastForwarded != nil {
		return position{date: st.LastForwarded.Date.Time, id: st.LastForwarded.ID}, true
	}
	return position{}, false
}

// cluster is the StorageCluster backed by the backend cluster, or nil.
func (b *Bridge) cluster(ctx context.Context, clusterID string) *simplyblockv1alpha2.StorageCluster {
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := b.Client.List(ctx, &clusters); err != nil {
		return nil
	}
	for i := range clusters.Items {
		if clusters.Items[i].Status.UUID == clusterID && clusters.Items[i].Spec.Supercluster == nil {
			return &clusters.Items[i]
		}
	}
	return nil
}

// eventNamespace is where an event about the object lives: the object's own
// namespace, or default for a cluster-scoped object such as a
// PersistentVolume, which is where the API server's own events about one go.
func eventNamespace(obj client.Object) string {
	if obj.GetNamespace() == "" {
		return metav1.NamespaceDefault
	}
	return obj.GetNamespace()
}

// reference is the object as an event's regarding or related reference.
func (b *Bridge) reference(obj client.Object) (corev1.ObjectReference, error) {
	gvk, err := apiutil.GVKForObject(obj, b.Client.Scheme())
	if err != nil {
		return corev1.ObjectReference{}, errors.Join(errors.New("an event's object has no kind"), err)
	}
	return corev1.ObjectReference{APIVersion: gvk.GroupVersion().String(), Kind: gvk.Kind,
		Namespace: obj.GetNamespace(), Name: obj.GetName(), UID: obj.GetUID()}, nil
}

func (b *Bridge) init() {
	if b.marks == nil {
		b.marks = map[string]position{}
	}
	if b.dirty == nil {
		b.dirty = map[string]bool{}
	}
	if b.mapper.reader == nil {
		b.mapper.reader = b.Client
	}
}

func (b *Bridge) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bridge) instance() string {
	if b.Instance != "" {
		return b.Instance
	}
	host, _ := os.Hostname()
	return host
}
