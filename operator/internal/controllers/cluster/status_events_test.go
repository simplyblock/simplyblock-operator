package cluster

// What a StorageCluster tells about the state the control plane reports for
// it: every change of the control plane's own word is one event, a Warning when
// the cluster serves less than before and a Normal when it is back. The word is
// followed rather than the phase, because a rebalance or a shrink stands in the
// phase for a degraded or read-only cluster.

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// statusEvents are the events of the cluster-status family a recorder holds.
func statusEvents(rec *recorder) []recordedEvent {
	family := map[string]bool{ClusterDegraded: true, ClusterReadOnly: true, ClusterSuspended: true,
		ClusterUnavailable: true, ClusterRecovered: true}
	var out []recordedEvent
	for _, e := range rec.events {
		if family[e.Reason] {
			out = append(out, e)
		}
	}
	return out
}

// reporting has the streamed cluster report status, rebalancing or not.
func reporting(r *StorageClusterReconciler, status string, rebalancing bool) {
	r.Clusters = streamedCluster(func(dto *subscriptions.ClusterDTO) {
		dto.Status = status
		dto.Rebalancing = rebalancing
	})
}

// anActiveCluster is a reconciler whose cluster has been synced active once,
// its events cleared.
func anActiveCluster(t *testing.T) (*StorageClusterReconciler, *recorder) {
	t.Helper()
	rec := &recorder{}
	r := newClusterReconciler(t, &fakeControlPlane{}, rec, newTestCluster())
	reporting(r, "active", false)
	reconcileCluster(t, r, 1)
	rec.events = nil
	return r, rec
}

func onlyStatusEvent(t *testing.T, rec *recorder) recordedEvent {
	t.Helper()
	got := statusEvents(rec)
	if len(got) != 1 {
		t.Fatalf("status events %+v, want exactly one", got)
	}
	return got[0]
}

func noteMentions(t *testing.T, e recordedEvent, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(e.Note, w) {
			t.Errorf("message %q does not mention %q", e.Note, w)
		}
	}
}

func TestADegradedClusterIsAWarningOnce(t *testing.T) {
	r, rec := anActiveCluster(t)
	reporting(r, "degraded", false)

	reconcileCluster(t, r, 2)

	e := onlyStatusEvent(t, rec)
	if e.Type != corev1.EventTypeWarning || e.Reason != ClusterDegraded {
		t.Errorf("got %s/%s, want Warning/%s", e.Type, e.Reason, ClusterDegraded)
	}
	noteMentions(t, e, testClusterUUID, `"degraded"`, "fault tolerance 1", `was "active"`)
}

// A rebalance stands in the phase for a read-only cluster; the event does not.
func TestAReadOnlyClusterIsAnnouncedEvenWhileRebalancing(t *testing.T) {
	r, rec := anActiveCluster(t)
	reporting(r, "read_only", true)

	reconcileCluster(t, r, 1)

	e := onlyStatusEvent(t, rec)
	if e.Type != corev1.EventTypeWarning || e.Reason != ClusterReadOnly {
		t.Errorf("got %s/%s, want Warning/%s", e.Type, e.Reason, ClusterReadOnly)
	}
	noteMentions(t, e, "no writes")
}

func TestASuspendedOrUnknownClusterIsAWarning(t *testing.T) {
	for status, reason := range map[string]string{
		"suspended":                ClusterSuspended,
		"a status nobody heard of": ClusterUnavailable,
	} {
		t.Run(status, func(t *testing.T) {
			r, rec := anActiveCluster(t)
			reporting(r, status, false)

			reconcileCluster(t, r, 1)

			if e := onlyStatusEvent(t, rec); e.Type != corev1.EventTypeWarning || e.Reason != reason {
				t.Errorf("got %s/%s, want Warning/%s", e.Type, e.Reason, reason)
			}
		})
	}
}

func TestAClusterBackToActiveSaysWhatItRecoveredFrom(t *testing.T) {
	r, rec := anActiveCluster(t)
	reporting(r, "degraded", false)
	reconcileCluster(t, r, 1)
	rec.events = nil
	reporting(r, "active", false)

	reconcileCluster(t, r, 1)

	e := onlyStatusEvent(t, rec)
	if e.Type != corev1.EventTypeNormal || e.Reason != ClusterRecovered {
		t.Errorf("got %s/%s, want Normal/%s", e.Type, e.Reason, ClusterRecovered)
	}
	noteMentions(t, e, `was "degraded"`)
}

// Building a cluster up is the creation machine's to report, not a recovery.
func TestAClusterComingUpForTheFirstTimeIsNoRecovery(t *testing.T) {
	rec := &recorder{}
	r := newClusterReconciler(t, &fakeControlPlane{}, rec, newTestCluster())
	reporting(r, "in_activation", false)
	reconcileCluster(t, r, 1)
	reporting(r, "active", false)

	reconcileCluster(t, r, 1)

	if got := statusEvents(rec); len(got) != 0 {
		t.Errorf("status events %+v for a cluster coming up, want none", got)
	}
}
