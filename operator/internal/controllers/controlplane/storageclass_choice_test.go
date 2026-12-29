// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Choosing the class of the control plane's volumes from the environment
// allowlist of design-controlplane-storage.md §6.6. Scenarios U-41 to U-47,
// U-76 to U-78, U-80 to U-83, U-104 to U-108, and U-229 to U-234 of
// test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// envNode is a node an installer of the distribution marked with key, in the
// cloud providerID names. One node decides the environment as well as several.
func envNode(key, providerID string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "a"}, Spec: corev1.NodeSpec{ProviderID: providerID}}
	if key != "" {
		n.Labels = map[string]string{key: "x"}
	}
	return n
}

// gkeClass is GKE's own class of its persistent-disk driver.
const gkeClass = "standard-rwo"

var (
	gkeNode       = envNode("cloud.google.com/gke-nodepool", "gce://p/us-central1-a/a")
	aksNode       = envNode("kubernetes.azure.com/agentpool", "azure:///subscriptions/s/a")
	okeNode       = envNode("oke.oraclecloud.com/pool.name", "oci://ocid1.instance.a")
	vanillaNode   = envNode("", "")
	talosNode     = envNode("talos.dev/owned-labels", "")
	openShiftNode = func(providerID string) *corev1.Node {
		return envNode("node.openshift.io/os_id", providerID)
	}
)

// class is a StorageClass of provisioner, marked default when def is set,
// created at the given minute.
func class(name, provisioner string, def bool, minute int) *storagev1.StorageClass {
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.NewTime(time.Unix(0, 0).Add(time.Duration(minute) * time.Minute)),
		},
		Provisioner: provisioner,
	}
	if def {
		sc.Annotations = map[string]string{defaultClassAnnotation: "true"}
	}
	return sc
}

func chooseClass(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, openShift bool, objs ...client.Object) classChoice {
	t.Helper()
	c := newClient(t, append([]client.Object{cp}, objs...)...)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t), OpenShift: openShift}
	got, err := r.chooseStorageClass(context.Background(), cp)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAClassAlreadyDecidedIsNotChosenAgain(t *testing.T) { // U-41, U-42, U-45
	stated := localControlPlane()
	stated.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{StorageClassName: "fast"}
	recorded := localControlPlane()
	recorded.Status.StorageClassName = "earlier"
	database := &unstructured.Unstructured{}
	database.SetGroupVersionKind(fdbClusterGVK)
	database.SetNamespace(testNamespace)
	database.SetName(ComponentFDBCluster)

	for name, tc := range map[string]struct {
		cp   *simplyblockv1alpha2.ControlPlane
		objs []client.Object
		uses string
	}{
		"named in the spec":       {stated, nil, "fast"},
		"recorded in status":      {recorded, nil, "earlier"},
		"database already exists": {localControlPlane(), []client.Object{database}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			if got := chooseClass(t, tc.cp, false, append(tc.objs, vanillaNode)...); got != (classChoice{}) {
				t.Fatalf("choice = %+v, want none", got)
			}
			if got := storageClassOf(tc.cp); got != tc.uses {
				t.Fatalf("class used = %q, want %q", got, tc.uses)
			}
		})
	}
}

func TestEKSKeepsItsGP3Path(t *testing.T) { // U-44
	got := chooseClass(t, localControlPlane(), false, eksNode("a"))
	if !got.viaEBS || got.name == LocalStorageClassName {
		t.Fatalf("choice = %+v, want the EBS path", got)
	}
}

// Regression: #1167: on EKS the operator created simplyblock-gp3 and used it
// beside a default class of any other kind.
func TestEKSUsesTheClustersDefaultClass(t *testing.T) { // U-229
	for name, tc := range map[string]struct {
		classes []client.Object
		want    string
	}{
		"gp2 of the EBS CSI driver": {[]client.Object{class("gp2", "ebs.csi.aws.com", true, 1)}, "gp2"},
		"another driver's":          {[]client.Object{class("longhorn", "driver.longhorn.io", true, 1)}, "longhorn"},
		"the default over a gp3 class that is not": {[]client.Object{
			gp3Class("team-gp3", false), class("io2", "ebs.csi.aws.com", true, 1)}, "io2"},
		"two defaults, the newer": {[]client.Object{
			class("old", "ebs.csi.aws.com", true, 1), class("new", "driver.longhorn.io", true, 2)}, "new"},
	} {
		t.Run(name, func(t *testing.T) {
			got := chooseClass(t, localControlPlane(), false, append(tc.classes, eksNode("a"))...)
			if got.viaEBS || got.name != tc.want {
				t.Fatalf("choice = %+v, want %s", got, tc.want)
			}
		})
	}
}

// A default class that cannot hold the control plane's volumes leaves the gp3
// path in place: simplyblock's own classes need a running control plane, and a
// class without a provisioner creates no volume.
func TestEKSPassesOverADefaultClassItCannotUse(t *testing.T) { // U-230
	renamed := class("renamed-driver", "csi.example.com", true, 1)
	renamed.Parameters = map[string]string{"cluster_id": "7d1a3c1e-0000-4000-8000-000000000000"}
	for name, unusable := range map[string]*storagev1.StorageClass{
		"a pool's class":                       class("simplyblock-pool1", "csi.simplyblock.io", true, 2),
		"a pool's class under another driver":  renamed,
		"the control plane's local class":      class(LocalStorageClassName, LocalStorageDriverName, true, 2),
		"a class that provisions nothing":      class("manual", "kubernetes.io/no-provisioner", true, 2),
		"a class that is not marked a default": class("longhorn", "driver.longhorn.io", false, 2),
	} {
		t.Run(name, func(t *testing.T) {
			if got := chooseClass(t, localControlPlane(), false, eksNode("a"), unusable); !got.viaEBS || got.name != "" {
				t.Fatalf("choice = %+v, want the gp3 path", got)
			}
		})
	}
	t.Run("an older default is used instead", func(t *testing.T) {
		got := chooseClass(t, localControlPlane(), false, eksNode("a"),
			class("simplyblock-pool1", "csi.simplyblock.io", true, 2), class("gp2", "ebs.csi.aws.com", true, 1))
		if got.viaEBS || got.name != "gp2" {
			t.Fatalf("choice = %+v, want gp2", got)
		}
	})
}

// Regression: #1168: an encrypted class on the cluster was passed over, so the
// control plane's volumes could be claimed unencrypted from the default class.
func TestEKSPrefersAnEncryptedClass(t *testing.T) { // U-233
	const ebs = "ebs.csi.aws.com"
	for name, tc := range map[string]struct {
		classes    []client.Object
		want       string
		wantDriver bool
	}{
		"over an unencrypted default": {[]client.Object{
			class("gp2", ebs, true, 1), encrypted(class("secure", ebs, false, 1))}, "secure", true},
		"over another driver's default": {[]client.Object{
			class("longhorn", "driver.longhorn.io", true, 1), encrypted(class("secure", ebs, false, 1))}, "secure", true},
		"without a default": {[]client.Object{encrypted(class("secure", ebs, false, 1))}, "secure", true},
		"the default of several": {[]client.Object{
			encrypted(class("alpha", ebs, false, 1)), encrypted(class("zeta", ebs, true, 1))}, "zeta", true},
		"the first by name of several": {[]client.Object{
			encrypted(class("zeta", ebs, false, 2)), encrypted(class("alpha", ebs, false, 1))}, "alpha", true},
		"of the in-tree provisioner": {[]client.Object{
			encrypted(class("secure", "kubernetes.io/aws-ebs", false, 1))}, "secure", true},
		"of EKS Auto Mode, which brings its own driver": {[]client.Object{
			encrypted(class("auto", "ebs.csi.eks.amazonaws.com", false, 1))}, "auto", false},
	} {
		t.Run(name, func(t *testing.T) {
			got := chooseClass(t, localControlPlane(), false, append(tc.classes, eksNode("a"))...)
			if got.viaEBS || got.name != tc.want || got.needsEBSDriver() != tc.wantDriver {
				t.Fatalf("choice = %+v, want %s with the EBS driver needed = %v", got, tc.want, tc.wantDriver)
			}
		})
	}
}

// Only an EBS class that states encrypted: "true" counts as encrypted.
func TestEKSDoesNotTakeAnotherClassForEncrypted(t *testing.T) { // U-234
	no := class("plain", "ebs.csi.aws.com", false, 1)
	no.Parameters = map[string]string{"encrypted": "false"}
	for name, other := range map[string]*storagev1.StorageClass{
		"encrypted: false":   no,
		"another driver's":   encrypted(class("longhorn", "driver.longhorn.io", false, 1)),
		"simplyblock's pool": encrypted(class("simplyblock-pool1", "csi.simplyblock.io", false, 1)),
	} {
		t.Run(name, func(t *testing.T) {
			got := chooseClass(t, localControlPlane(), false, eksNode("a"), other, class("gp2", "ebs.csi.aws.com", true, 1))
			if got.viaEBS || got.name != "gp2" {
				t.Fatalf("choice = %+v, want the default class gp2", got)
			}
		})
	}
}

func encrypted(sc *storagev1.StorageClass) *storagev1.StorageClass {
	sc.Parameters = map[string]string{"encrypted": "true"}
	return sc
}

func gp3Class(name string, def bool) *storagev1.StorageClass {
	sc := class(name, "ebs.csi.aws.com", def, 1)
	sc.Parameters = map[string]string{"type": "gp3"}
	return sc
}

func TestTheAllowlistChoosesThePlatformsClass(t *testing.T) {
	for _, tc := range []struct {
		id, name  string
		openShift bool
		objs      []client.Object
		want      string
	}{
		{"U-43", "vanilla", false, []client.Object{vanillaNode}, LocalStorageClassName},
		{"U-43", "Talos", false, []client.Object{talosNode}, LocalStorageClassName},
		{"U-76", "GKE default of its driver", false, []client.Object{
			gkeNode, class(gkeClass, "pd.csi.storage.gke.io", true, 1)}, gkeClass},
		{"U-76", "GKE default under another name", false, []client.Object{
			gkeNode, class(gkeClass, "pd.csi.storage.gke.io", false, 1),
			class("premium", "pd.csi.storage.gke.io", true, 2)}, "premium"},
		{"U-77", "AKS default of another driver", false, []client.Object{
			aksNode, class("longhorn", "driver.longhorn.io", true, 1),
			class("managed-csi", "disk.csi.azure.com", false, 1)}, "managed-csi"},
		{"U-78", "OKE", false, []client.Object{
			okeNode, class("oci-bv", "blockvolume.csi.oraclecloud.com", false, 1)}, "oci-bv"},
		{"U-80", "vanilla with Longhorn as default", false, []client.Object{
			vanillaNode, class("longhorn", "driver.longhorn.io", true, 1)}, LocalStorageClassName},
		{"U-81", "GKE without a class of its driver", false, []client.Object{
			gkeNode, class("standard", "kubernetes.io/no-provisioner", true, 1)}, LocalStorageClassName},
		{"U-81", "GKE whose fallback is another driver's", false, []client.Object{
			gkeNode, class(gkeClass, "driver.longhorn.io", false, 1)}, LocalStorageClassName},
		{"U-82", "two defaults, the newer decides", false, []client.Object{
			gkeNode, class("old", "pd.csi.storage.gke.io", true, 1),
			class("new", "pd.csi.storage.gke.io", true, 2)}, "new"},
		{"U-82", "two defaults, the newer is another driver's", false, []client.Object{
			gkeNode, class("old", "pd.csi.storage.gke.io", true, 1),
			class("new", "driver.longhorn.io", true, 2),
			class(gkeClass, "pd.csi.storage.gke.io", false, 1)}, gkeClass},
		{"U-83", "vanilla without a default", false, []client.Object{
			vanillaNode, class("x", "driver.longhorn.io", false, 1)}, LocalStorageClassName},
		{"U-104", "OpenShift on AWS", true, []client.Object{
			openShiftNode("aws:///us-east-1a/i-1"), class("gp3-csi", "ebs.csi.aws.com", true, 1)}, "gp3-csi"},
		{"U-105", "OpenShift on GCE", true, []client.Object{
			openShiftNode("gce://p/z/a"), class("odf", "openshift-storage.rbd.csi.ceph.com", true, 1),
			class("standard-csi", "pd.csi.storage.gke.io", false, 1)}, "standard-csi"},
		{"U-106", "vanilla on AWS", false, []client.Object{
			envNode("", "aws:///us-east-1a/i-1"), class("gp3", "ebs.csi.aws.com", true, 1)}, LocalStorageClassName},
		{"U-107", "OpenShift on bare metal", true, []client.Object{
			openShiftNode(""), class("gp3-csi", "ebs.csi.aws.com", true, 1)}, LocalStorageClassName},
		{"U-108", "EKS without a providerID", false, []client.Object{
			envNode("eks.amazonaws.com/nodegroup", "")}, LocalStorageClassName},
	} {
		t.Run(tc.id+" "+tc.name, func(t *testing.T) {
			got := chooseClass(t, localControlPlane(), tc.openShift, tc.objs...)
			if got.viaEBS || got.name != tc.want {
				t.Fatalf("choice = %+v, want %s", got, tc.want)
			}
		})
	}
}

func TestOnlyTheLocalClassBringsTheDriver(t *testing.T) { // U-46, U-47
	cp := localControlPlane()
	if usesLocalStorage(cp) {
		t.Fatal("a control plane with no class uses the driver")
	}
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{StorageClassName: LocalStorageClassName}
	if !usesLocalStorage(cp) {
		t.Fatal("the spec names the driver's class and the driver is not used")
	}
	cp.Spec.Source.Local.FoundationDB.StorageClassName = "fast"
	cp.Status.StorageClassName = LocalStorageClassName
	if usesLocalStorage(cp) {
		t.Fatal("the spec names another class and the driver is used")
	}
}
