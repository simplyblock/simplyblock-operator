package vrgfollow

// A forced promote is announced on the stretched StorageCluster of this site,
// once, with the volume's PersistentVolume as the related object, and only
// after the backend took it; one it turned down is announced as failed.

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// recorded is one event, with the objects it was recorded against.
type recorded struct {
	regarding, related   string
	kind, reason, action string
	note                 string
}

// capturingRecorder keeps the regarding and related objects, which
// events.FakeRecorder drops.
type capturingRecorder struct{ got []recorded }

func (r *capturingRecorder) Eventf(regarding, related runtime.Object, eventtype, reason, action, note string, args ...any) {
	name := func(o runtime.Object) string {
		if o == nil {
			return ""
		}
		return o.(client.Object).GetName()
	}
	r.got = append(r.got, recorded{
		regarding: name(regarding), related: name(related),
		kind: eventtype, reason: reason, action: action, note: fmt.Sprintf(note, args...),
	})
}

func newForced(t *testing.T, objs ...client.Object) (*ForcedPromotions, *capturingRecorder) {
	t.Helper()
	rec := &capturingRecorder{}
	scheme := testsupport.NewScheme(t, corev1.AddToScheme)
	return &ForcedPromotions{
		Client:    testsupport.NewClient(t, scheme, nil, objs...),
		Recorder:  rec,
		Namespace: testNamespace,
	}, rec
}

func TestAForcedPromoteIsAnnouncedOnTheStretchedClusterOnly(t *testing.T) {
	other := testsupport.Cluster(testNamespace, "plain", "99999999-9999-9999-9999-999999999999")
	pvc, pv := claim("data", csiDriver, "h-1", true)
	pv.Spec.ClaimRef = &corev1.ObjectReference{Namespace: pvc.Namespace, Name: pvc.Name}
	f, rec := newForced(t, stretchedCluster(), other, pv)

	f.Promoted("h-1", "site-a", thisSite)

	if len(rec.got) != 1 {
		t.Fatalf("events %+v, want exactly one", rec.got)
	}
	e := rec.got[0]
	if e.regarding != "stretched" || e.related != pv.Name {
		t.Errorf("on %q related %q, want the stretched cluster and PV %s", e.regarding, e.related, pv.Name)
	}
	if e.kind != corev1.EventTypeWarning || e.reason != EventSyncForcedPromote || e.action != "Promote" {
		t.Errorf("got %s/%s/%s, want Warning/%s/Promote", e.kind, e.reason, e.action, EventSyncForcedPromote)
	}
	for _, want := range []string{"h-1", "app/data", "site-a", thisSite} {
		if !strings.Contains(e.note, want) {
			t.Errorf("message %q does not name %s", e.note, want)
		}
	}
}

func TestAForcedPromoteTheBackendTurnedDownIsAnnouncedAsFailed(t *testing.T) {
	f, rec := newForced(t, stretchedCluster())

	f.Failed("h-1", "site-a", thisSite, errors.New("replica not in sync"))

	if len(rec.got) != 1 {
		t.Fatalf("events %+v, want exactly one", rec.got)
	}
	e := rec.got[0]
	if e.regarding != "stretched" || e.reason != EventSyncForcedPromoteFailed || e.action != "Promote" {
		t.Errorf("got %+v, want %s/Promote on the stretched cluster", e, EventSyncForcedPromoteFailed)
	}
	if !strings.Contains(e.note, "replica not in sync") || !strings.Contains(e.note, "h-1") {
		t.Errorf("message %q does not carry the volume and the backend's answer", e.note)
	}
}

// Without a stretched cluster there is nothing it belongs on; it is not spread
// over the namespace's other clusters.
func TestAForcedPromoteWithoutAStretchedClusterIsNotSprayed(t *testing.T) {
	f, rec := newForced(t, testsupport.Cluster(testNamespace, "plain", clusterUUID))

	f.Promoted("h-1", "site-a", thisSite)

	if len(rec.got) != 0 {
		t.Errorf("events %+v on a namespace with no stretched cluster, want none", rec.got)
	}
}
