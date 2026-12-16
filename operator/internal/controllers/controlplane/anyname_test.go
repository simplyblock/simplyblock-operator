// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A ControlPlane may carry any name, and a second one in the same namespace is
// refused like a second one in another namespace.

package controlplane

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestAControlPlaneUnderAnyNameIsReconciled(t *testing.T) {
	cp := managedControlPlane("https://sb-control.example.com:5000")
	cp.Name = "production"
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cp-token", Namespace: testNamespace},
		Data:       map[string][]byte{"token": []byte("a-bearer-token")},
	}
	c := newClient(t, cp, secret)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Prober: &stubProber{ready: true}}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if !controllerutil.ContainsFinalizer(&after, FinalizerControlPlane) {
		t.Errorf("finalizers = %v, want %s on a ControlPlane named production", after.Finalizers, FinalizerControlPlane)
	}
}

func TestASecondControlPlaneInTheSameNamespaceDoesNotInstall(t *testing.T) {
	holder := localControlPlane()
	holder.Name = "production"
	holder.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	second := localControlPlane()
	second.Name = "staging"
	second.CreationTimestamp = metav1.NewTime(time.Now())

	c := newClient(t, holder, second)
	recorder := &recordingRecorder{}
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), Recorder: recorder, Prober: &stubProber{ready: true}}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(second)}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(second), &after); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(after.Status.Message, "production") || recorder.count(DuplicateControlPlane) == 0 {
		t.Errorf("status.message = %q, want the holder named and a DuplicateControlPlane event", after.Status.Message)
	}
}

// An older ControlPlane that never held the install (a leftover the old name
// gate ignored) does not take it from the one that carries the finalizer.
func TestAnOlderLeftoverDoesNotTakeTheInstall(t *testing.T) {
	leftover := localControlPlane()
	leftover.Name = "leftover"
	leftover.CreationTimestamp = metav1.NewTime(time.Now().Add(-24 * time.Hour))
	installed := localControlPlane()
	installed.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	installed.Finalizers = []string{FinalizerControlPlane}

	r := &ControlPlaneReconciler{Client: newClient(t, leftover, installed), Scheme: testScheme(t)}
	key, err := r.deploymentHolder(context.Background())
	if err != nil {
		t.Fatalf("deploymentHolder: %v", err)
	}
	if key.Name != installed.Name {
		t.Errorf("the holder is %s, want %s, which already holds the install", key.Name, installed.Name)
	}
}
