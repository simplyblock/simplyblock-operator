// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the control plane's volumes on Amazon EKS: before the database
// exists, the operator brings the EBS CSI driver and a gp3 class of it and
// records the class; a stated class, another distribution, or a database that
// exists already keeps the behavior from before.

package controlplane

import (
	"context"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

func eksNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{"eks.amazonaws.com/nodegroup": "system"},
		},
		Spec: corev1.NodeSpec{ProviderID: "aws:///us-east-1a/i-" + name},
	}
}

func plainNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func wantedNames(cp *simplyblockv1alpha2.ControlPlane, chooseEBSClass bool) []string {
	wanted := wantedPrerequisites(cp, classChoice{viaEBS: chooseEBSClass}, false)
	names := make([]string, 0, len(wanted))
	for _, w := range wanted {
		names = append(names, w.Name)
	}
	return names
}

func chooses(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, objs ...client.Object) bool {
	t.Helper()
	c := newClient(t, append([]client.Object{cp}, objs...)...)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	got, err := r.chooseStorageClass(context.Background(), cp)
	if err != nil {
		t.Fatal(err)
	}
	return got.viaEBS
}

// On EKS the driver and the class replace local-path; elsewhere nothing changes.
func TestEKSWantsTheEBSDriverAndAGP3ClassInsteadOfLocalPath(t *testing.T) {
	cp := localControlPlane()

	eks := wantedNames(cp, true)
	for _, want := range []string{prerequisites.EBSCSIDriver.Name, prerequisites.EBSStorageClass.Name} {
		if !slices.Contains(eks, want) {
			t.Errorf("on EKS, %s is not wanted: %v", want, eks)
		}
	}
	if slices.Contains(eks, prerequisites.LocalPathProvisioner.Name) {
		t.Errorf("on EKS, local-path is still wanted: %v", eks)
	}

	// Off EKS the control plane's local storage driver serves the volumes,
	// installed by the install steps rather than as a prerequisite.
	other := wantedNames(cp, false)
	if slices.Contains(other, prerequisites.LocalPathProvisioner.Name) || slices.Contains(other, prerequisites.EBSCSIDriver.Name) {
		t.Errorf("off EKS, wanted = %v, want neither local-path nor the EBS driver", other)
	}
}

func TestTheEBSClassIsChosenOnlyOnEKSBeforeTheDatabaseExists(t *testing.T) {
	database := &unstructured.Unstructured{}
	database.SetGroupVersionKind(fdbClusterGVK)
	database.SetNamespace(testNamespace)
	database.SetName(ComponentFDBCluster)

	stated := localControlPlane()
	stated.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{StorageClassName: "fast"}
	chosen := localControlPlane()
	chosen.Status.StorageClassName = "ebs-gp3"

	for _, tc := range []struct {
		name string
		cp   *simplyblockv1alpha2.ControlPlane
		objs []client.Object
		want bool
	}{
		{"a fresh EKS cluster", localControlPlane(), []client.Object{eksNode("a"), eksNode("b")}, true},
		{"another distribution", localControlPlane(), []client.Object{plainNode("a")}, false},
		{"a class stated in the spec", stated, []client.Object{eksNode("a")}, false},
		{"a class chosen before", chosen, []client.Object{eksNode("a")}, false},
		{"a database that exists already", localControlPlane(), []client.Object{eksNode("a"), database}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := chooses(t, tc.cp, tc.objs...); got != tc.want {
				t.Errorf("viaEBS = %v, want %v", got, tc.want)
			}
		})
	}
}

// A gp3 class that exists under another name is used: nothing is created, the
// class is recorded, and the database's volumes are claimed from it.
func TestAnExistingGP3ClassIsRecordedAndUsed(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	existing := &storagev1.StorageClass{
		ObjectMeta:  metav1.ObjectMeta{Name: "team-gp3"},
		Provisioner: prerequisites.EBSCSIProvisioner,
		Parameters:  map[string]string{"type": "gp3"},
	}
	driver := &storagev1.CSIDriver{ObjectMeta: metav1.ObjectMeta{Name: prerequisites.EBSCSIProvisioner}}
	c := newClient(t, cp, eksNode("a"), existing, driver)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)}); err != nil {
		t.Fatal(err)
	}

	var after simplyblockv1alpha2.ControlPlane
	if err := c.Get(ctx, client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.StorageClassName != "team-gp3" {
		t.Errorf("status.storageClassName = %q, want team-gp3", after.Status.StorageClassName)
	}
	var ours storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "simplyblock-gp3"}, &ours); err == nil {
		t.Error("simplyblock-gp3 was created beside an existing gp3 class")
	}
	var localPath storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "local-path"}, &localPath); err == nil {
		t.Error("local-path was installed on EKS")
	}
	if claim := volumeClaimSpec(storageClassOf(&after)); claim["storageClassName"] != "team-gp3" {
		t.Errorf("the database's claim names %v, want team-gp3", claim["storageClassName"])
	}
}

// On a fresh EKS cluster without a driver, ours and its class are installed,
// and the install holds until the class is recorded on a later pass.
func TestAFreshEKSClusterGetsTheDriverAndTheClass(t *testing.T) {
	ctx := context.Background()
	cp := localControlPlane()
	c := newClient(t, cp, eksNode("a"))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(cp)}); err != nil {
		t.Fatal(err)
	}
	var driver storagev1.CSIDriver
	if err := c.Get(ctx, client.ObjectKey{Name: prerequisites.EBSCSIProvisioner}, &driver); err != nil {
		t.Errorf("the EBS CSI driver was not installed: %v", err)
	}
	var class storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: "simplyblock-gp3"}, &class); err != nil {
		t.Errorf("the gp3 class was not created: %v", err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := c.Get(ctx, client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Status.StorageClassName != "simplyblock-gp3" {
		t.Errorf("status.storageClassName = %q, want simplyblock-gp3", after.Status.StorageClassName)
	}
}

// Regression: #1167: with a default class on the cluster, simplyblock-gp3 was
// created and used all the same. The default class is recorded and no class is
// created. The EBS CSI driver is installed only for a class it serves, the
// in-tree gp2 class included, whose claims Kubernetes hands to that driver.
func TestADefaultClassOnEKSIsRecordedAndNoneIsCreated(t *testing.T) { // U-231
	for name, tc := range map[string]struct {
		provisioner string
		wantDriver  bool
	}{
		"another driver's class":      {"driver.longhorn.io", false},
		"a class of the EBS driver":   {prerequisites.EBSCSIProvisioner, true},
		"the in-tree EBS provisioner": {"kubernetes.io/aws-ebs", true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cp := localControlPlane()
			c := newClient(t, cp, eksNode("a"), class("theirs", tc.provisioner, true, 1))
			r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
			if _, message, err := r.ensurePrerequisites(ctx, cp); err != nil {
				t.Fatalf("ensurePrerequisites: %v (%s)", err, message)
			}
			if done, held, err := r.performInstallStep(ctx, cp, stepApplyingStorage); err != nil || !done {
				t.Fatalf("done = %v, held = %q, err = %v", done, held, err)
			}
			var after simplyblockv1alpha2.ControlPlane
			if err := c.Get(ctx, client.ObjectKeyFromObject(cp), &after); err != nil {
				t.Fatal(err)
			}
			if after.Status.StorageClassName != "theirs" {
				t.Errorf("status.storageClassName = %q, want theirs", after.Status.StorageClassName)
			}
			var classes storagev1.StorageClassList
			if err := c.List(ctx, &classes); err != nil {
				t.Fatal(err)
			}
			if len(classes.Items) != 1 {
				t.Errorf("%d StorageClasses, want the default class alone", len(classes.Items))
			}
			var driver storagev1.CSIDriver
			err := c.Get(ctx, client.ObjectKey{Name: prerequisites.EBSCSIProvisioner}, &driver)
			if got := err == nil; got != tc.wantDriver {
				t.Errorf("EBS CSI driver installed = %v, want %v", got, tc.wantDriver)
			}
		})
	}
}

// A default class of the EBS CSI driver holds the install while the driver is
// missing and its install is turned off, and is not recorded.
func TestADefaultClassOnEKSWaitsForItsDriver(t *testing.T) { // U-232
	ctx := context.Background()
	off := false
	cp := localControlPlane()
	cp.Spec.Source.Local.Prerequisites.InstallEBSCSIDriver = &off
	c := newClient(t, cp, eksNode("a"), class("gp2", prerequisites.EBSCSIProvisioner, true, 1))
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	held, message, err := r.ensurePrerequisites(ctx, cp)
	if err != nil {
		t.Fatal(err)
	}
	if !held || !strings.Contains(message, prerequisites.EBSCSIDriver.Name) {
		t.Errorf("held = %v (%q), want a hold naming the driver", held, message)
	}
	if strings.Contains(message, prerequisites.EBSStorageClass.Name) {
		t.Errorf("the hold names the gp3 class too: %q", message)
	}
	if cp.Status.StorageClassName != "" {
		t.Errorf("status.storageClassName = %q before the driver exists", cp.Status.StorageClassName)
	}
}
