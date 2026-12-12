// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which rollout: Upgrade entries wait for the upgrade operation
// (design-image-list.md §8.5).

package imagelist

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

	atlaskube "github.com/simplyblock/atlas/kube"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/images/imagestest"
)

const (
	ultraNew = "quay.io/simplyblock-io/ultra:26.4.1@sha256:1111111111111111111111111111111111111111111111111111111111111111"
	ultraOld = "quay.io/simplyblock-io/ultra:26.4.0@sha256:2222222222222222222222222222222222222222222222222222222222222222"
	agentNew = "quay.io/simplyblock-io/simplyblock:26.4.1@sha256:3333333333333333333333333333333333333333333333333333333333333333"
	agentOld = "quay.io/simplyblock-io/simplyblock:26.4.0@sha256:4444444444444444444444444444444444444444444444444444444444444444"
)

func upgradeEntry(image string) images.Resolution {
	return images.Resolution{Image: image, Rollout: images.RolloutUpgrade, From: images.SourceDefault}
}

func resolutions() images.Resolutions {
	return images.Resolutions{Images: map[images.Name]images.Resolution{
		images.Name(images.Ultra):     upgradeEntry(ultraNew),
		images.Name(images.NodeAgent): upgradeEntry(agentNew),
		images.CSIProvisioner:         {Image: "registry.example.com/p:v1", Rollout: images.RolloutAuto},
	}}
}

func TestAnUltraTheNodesDoNotRunIsPending(t *testing.T) { // I-09, I-28
	all := resolutions()
	pending := markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew, ultraOld}}})
	if !all.Images[images.Name(images.Ultra)].Pending || len(pending) != 1 || pending[0] != (pendingKey{name: images.Name(images.Ultra)}) {
		t.Errorf("pending = %v, ultra = %+v", pending, all.Images[images.Name(images.Ultra)])
	}
	all = resolutions()
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew, ultraNew}}})
	if all.Images[images.Name(images.Ultra)].Pending {
		t.Error("ultra is pending although every node runs it")
	}
}

func TestAClusterKeysPendingIsRecordedForThatClusterAlone(t *testing.T) { // I-20
	all := resolutions()
	keyed := upgradeEntry(ultraOld)
	keyed.From = images.SourceClusterOverride
	all.Clusters = map[string]map[images.Name]images.Resolution{"storage/a": {images.Name(images.Ultra): keyed}}
	pending := markPending(&all, []observed{
		{cluster: "storage/a", nodeSpdk: []string{ultraNew}},
		{cluster: "storage/b", nodeSpdk: []string{ultraNew}},
	})
	if !all.Clusters["storage/a"][images.Name(images.Ultra)].Pending || all.Images[images.Name(images.Ultra)].Pending {
		t.Errorf("a = %+v, installation = %+v", all.Clusters["storage/a"], all.Images[images.Name(images.Ultra)])
	}
	if len(pending) != 1 || pending[0].cluster != "storage/a" {
		t.Errorf("pending = %v", pending)
	}
}

// The storage-node DaemonSet rolls a new node agent image itself, so the
// node agent is never recorded as waiting for the upgrade operation.
func TestTheNodeAgentIsNeverPending(t *testing.T) {
	all := resolutions()
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew}}})
	if all.Images[images.Name(images.NodeAgent)].Pending {
		t.Error("node-agent is pending while its DaemonSet rolls")
	}
}

func TestAnAutoEntryIsNeverPending(t *testing.T) { // I-48
	all := resolutions()
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew}}})
	if all.Images[images.CSIProvisioner].Pending {
		t.Error("a rollout: Auto entry is pending")
	}
}

func TestAnUnreportedImageIsNotPending(t *testing.T) {
	all := resolutions()
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{""}}})
	if all.Images[images.Name(images.Ultra)].Pending {
		t.Error("a node that reports no image made ultra pending")
	}
}

// pendingWorld is a StorageCluster with one node reporting reported as its
// SPDK image, a node pinning its own, and the cluster's storage-node pods.
func pendingWorld(t *testing.T, reported string) client.Client {
	t.Helper()
	cluster := &simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "a"}}
	follows := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "n1"}}
	follows.Spec.ClusterRef = "a"
	follows.Status.SpdkImage = reported
	pinned := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "n2"}}
	pinned.Spec.ClusterRef = "a"
	pinned.Spec.Config.SpdkImage = "registry.example.com/ultra:own"
	pinned.Status.SpdkImage = "registry.example.com/ultra:own"
	labels := map[string]string{"app": "storage-a"}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: atlaskube.StorageNodeSetDaemonSetName("a")},
		Spec:       appsv1.DaemonSetSpec{Selector: &metav1.LabelSelector{MatchLabels: labels}},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "agent-1", Labels: labels},
		Spec: corev1.PodSpec{
			InitContainers: []corev1.Container{{Name: "config", Image: agentOld}},
			Containers:     []corev1.Container{{Name: "agent", Image: agentOld}},
		},
	}
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{clientgoscheme.AddToScheme, simplyblockv1alpha2.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	overrides := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "simplyblock", Name: images.OverridesConfigMap},
		Data:       map[string]string{images.OverridesKey: "images:\n  ultra: " + ultraNew + "\n"},
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, follows, pinned, ds, pod, overrides).Build()
}

func TestTheReconcilerObservesTheNodes(t *testing.T) {
	r := &Reconciler{Client: pendingWorld(t, ultraOld)}
	got, err := r.observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].cluster != "storage/a" {
		t.Fatalf("observed = %+v", got)
	}
	if len(got[0].nodeSpdk) != 1 || got[0].nodeSpdk[0] != ultraOld {
		t.Errorf("nodeSpdk = %v, want the one node that follows the cluster", got[0].nodeSpdk)
	}
}

func TestAPendingEntryIsRecordedReportedAndCounted(t *testing.T) { // I-09, I-19
	c := pendingWorld(t, ultraOld)
	recorder := events.NewFakeRecorder(100)
	resolver := imagestest.Resolver(t, func(cfg *images.Config) {
		cfg.Overrides = &images.ConfigMapOverrides{Reader: c, Namespace: "simplyblock"}
	})
	r := &Reconciler{Client: c, Images: resolver, Namespace: "simplyblock", Recorder: recorder}
	req := reconcile.Request{NamespacedName: client.ObjectKey{Namespace: "simplyblock", Name: images.ImagesConfigMap}}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "simplyblock", Name: images.ImagesConfigMap}, cm); err != nil {
		t.Fatal(err)
	}
	var resolved resolvedRecord
	if err := yaml.Unmarshal([]byte(cm.Data[images.ResolvedKey]), &resolved); err != nil {
		t.Fatal(err)
	}
	if ultra := resolved.Images[images.Name(images.Ultra)]; ultra.From != images.SourceOverride || ultra.Image != ultraNew {
		t.Errorf("resolved ultra = %+v, want the override", ultra)
	}
	if !resolved.Images[images.Name(images.Ultra)].Pending || resolved.Images[images.Name(images.NodeAgent)].Pending {
		t.Errorf("resolved ultra = %+v, node-agent = %+v, want ultra alone pending",
			resolved.Images[images.Name(images.Ultra)], resolved.Images[images.Name(images.NodeAgent)])
	}
	var got []string
	for len(recorder.Events) > 0 {
		got = append(got, <-recorder.Events)
	}
	if countReason(got, "ImageChangePending") != 1 {
		t.Errorf("events = %v, want ImageChangePending for ultra", got)
	}
	if v := testutil.ToFloat64(pendingState.WithLabelValues(string(images.Ultra), "")); v != 1 {
		t.Errorf("simplyblock_images_pending_state for ultra = %v, want 1", v)
	}
	if _, err := r.Reconcile(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(recorder.Events) != 0 {
		t.Error("an entry still pending was reported again")
	}
}

// The SPDK proxy is pending as ultra is: on the proxy images the nodes report,
// of the nodes that state no proxy image of their own.
func TestASPDKProxyTheNodesDoNotRunIsPending(t *testing.T) {
	all := resolutions()
	all.Images[images.Name(images.SPDKProxy)] = upgradeEntry(agentNew)
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew}, nodeProxy: []string{agentOld}}})
	if !all.Images[images.Name(images.SPDKProxy)].Pending {
		t.Error("spdk-proxy is not pending although a node runs another proxy image")
	}
	all = resolutions()
	all.Images[images.Name(images.SPDKProxy)] = upgradeEntry(agentNew)
	markPending(&all, []observed{{cluster: "storage/a", nodeSpdk: []string{ultraNew}, nodeProxy: []string{agentNew}}})
	if all.Images[images.Name(images.SPDKProxy)].Pending {
		t.Error("spdk-proxy is pending although every node runs it")
	}
}

// A cluster stating its own SPDK or proxy image runs it by its own choice, and
// its nodes are not on the installation's resolution: they make neither entry
// pending.
func TestAClusterStatingItsOwnImagesIsNotObserved(t *testing.T) {
	cluster := &simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "a"}}
	cluster.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{
		SpdkImage: "registry.example.com/ultra:cluster", SpdkProxyImage: "registry.example.com/proxy:cluster",
	}
	node := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Namespace: "storage", Name: "n1"}}
	node.Spec.ClusterRef = "a"
	node.Status.SpdkImage, node.Status.SpdkProxyImage = "registry.example.com/ultra:cluster", "registry.example.com/proxy:cluster"
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	r := &Reconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, node).Build()}
	got, err := r.observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].nodeSpdk) != 0 || len(got[0].nodeProxy) != 0 {
		t.Errorf("observed = %+v, want no node images for a cluster stating its own", got)
	}
}
