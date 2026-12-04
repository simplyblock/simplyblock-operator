package twonode

// What a StorageFenceRemediation tells the person reading it: every change of
// its state is one event on the remediation, the worker as the related object,
// and a pass that changes nothing tells nothing again.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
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

func withRecorder(r *RemediationReconciler) *capturingRecorder {
	rec := &capturingRecorder{}
	r.Recorder = rec
	return rec
}

// only is the single event recorded, failing the test on any other count.
func only(t *testing.T, rec *capturingRecorder) recorded {
	t.Helper()
	if len(rec.got) != 1 {
		t.Fatalf("events %+v, want exactly one", rec.got)
	}
	return rec.got[0]
}

func mentions(t *testing.T, e recorded, words ...string) {
	t.Helper()
	for _, w := range words {
		if !strings.Contains(e.note, w) {
			t.Errorf("message %q does not mention %q", e.note, w)
		}
	}
}

func TestTaintingAFencedNodeIsAnnouncedOnce(t *testing.T) {
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	rec := withRecorder(r)

	reconcileRemediation(t, r)
	reconcileRemediation(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeWarning || e.reason != EventOutOfServiceTainted || e.action != "Taint" {
		t.Errorf("got %s/%s/%s, want Warning/%s/Taint", e.kind, e.reason, e.action, EventOutOfServiceTainted)
	}
	if e.regarding != workerB || e.related != workerB {
		t.Errorf("on %q related %q, want the remediation and node %s", e.regarding, e.related, workerB)
	}
	mentions(t, e, workerB, "epoch 7", "force-detached")
}

func TestABlockedRemediationSaysWhatToDo(t *testing.T) {
	foreign := &storagev1.VolumeAttachment{ObjectMeta: metav1.ObjectMeta{Name: "va-ebs"},
		Spec: storagev1.VolumeAttachmentSpec{Attacher: "ebs.csi.aws.com", NodeName: workerB}}
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)},
		remSetup{fenced: true, hostFencing: true, extra: []client.Object{foreign}})
	rec := withRecorder(r)

	reconcileRemediation(t, r)
	reconcileRemediation(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeWarning || e.reason != EventRemediationBlocked || e.related != workerB {
		t.Errorf("got %+v, want a Warning %s related to %s", e, EventRemediationBlocked, workerB)
	}
	mentions(t, e, "va-ebs", "spec.allowForeignVolumes")
}

func TestAWaitingRemediationSaysWhyOnce(t *testing.T) {
	r, _ := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: false, hostFencing: true})
	rec := withRecorder(r)

	reconcileRemediation(t, r)
	reconcileRemediation(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeNormal || e.reason != EventRemediationPending || e.action != "ConfirmFence" {
		t.Errorf("got %s/%s/%s, want Normal/%s/ConfirmFence", e.kind, e.reason, e.action, EventRemediationPending)
	}
	mentions(t, e, "not storage-fenced")
}

func TestATaintAlreadyThereIsAdoptedNotApplied(t *testing.T) {
	r, c := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	var n corev1.Node
	_ = c.Get(context.Background(), client.ObjectKey{Name: workerB}, &n)
	n.Spec.Taints = []corev1.Taint{{Key: simplyblockv1alpha2.TaintOutOfService, Value: "nodeshutdown",
		Effect: corev1.TaintEffectNoExecute}}
	if err := c.Update(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	rec := withRecorder(r)

	reconcileRemediation(t, r)

	if e := only(t, rec); e.kind != corev1.EventTypeNormal || e.reason != EventOutOfServiceTaintAdopted {
		t.Errorf("got %+v, want a Normal %s", e, EventOutOfServiceTaintAdopted)
	}
}

func TestReleasingTheTaintIsAnnouncedOnlyWhenItWasOurs(t *testing.T) {
	r, c := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	reconcileRemediation(t, r)
	rem := remediation(t, c)
	if err := c.Delete(context.Background(), &rem); err != nil {
		t.Fatal(err)
	}
	rec := withRecorder(r)

	reconcileRemediation(t, r)

	e := only(t, rec)
	if e.kind != corev1.EventTypeNormal || e.reason != EventOutOfServiceTaintRemoved || e.action != "Untaint" ||
		e.related != workerB {
		t.Errorf("got %+v, want Normal/%s/Untaint related to %s", e, EventOutOfServiceTaintRemoved, workerB)
	}
}

func TestAnAdministratorsTaintLeftInPlaceIsNotAnnouncedAsRemoved(t *testing.T) {
	r, c := remediationSetup(t, &fakeAPI{rec: fenceRecord(HostFenceRevoked)}, remSetup{fenced: true, hostFencing: true})
	var n corev1.Node
	_ = c.Get(context.Background(), client.ObjectKey{Name: workerB}, &n)
	n.Spec.Taints = []corev1.Taint{{Key: simplyblockv1alpha2.TaintOutOfService, Value: "nodeshutdown",
		Effect: corev1.TaintEffectNoExecute}}
	if err := c.Update(context.Background(), &n); err != nil {
		t.Fatal(err)
	}
	reconcileRemediation(t, r)
	rem := remediation(t, c)
	if err := c.Delete(context.Background(), &rem); err != nil {
		t.Fatal(err)
	}
	rec := withRecorder(r)

	reconcileRemediation(t, r)

	for _, e := range rec.got {
		if e.reason == EventOutOfServiceTaintRemoved {
			t.Errorf("announced %+v for a taint left in place", e)
		}
	}
}
