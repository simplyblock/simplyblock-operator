// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The generic checks and rollout steps against a fake client: what they find,
// what they create, and that a rerun skips what an earlier run finished
// (design-release-upgrade.md §6.5 and §8, test plan U-47 and U-52 to U-57).

package releases

import (
	"context"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/simplyblock/atlas/crdtypes"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
)

const ns = "simplyblock"

func scopeWith(t *testing.T, objects ...client.Object) *upgrade.Scope {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme, apiextensionsv1.AddToScheme, simplyblockv1alpha2.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&simplyblockv1alpha2.StorageClusterOps{}, &simplyblockv1alpha2.ControlPlaneOps{}).Build()
	return upgrade.NewScope(c, ns, upgrade.StageReleaseRollout, upgrade.Options{}, logr.Discard(), nil)
}

func aCluster(name string, phase simplyblockv1alpha2.StorageClusterPhase) *simplyblockv1alpha2.StorageCluster {
	c := &simplyblockv1alpha2.StorageCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}}
	c.Status.Phase = phase
	return c
}

func aNode(name, cluster string, phase simplyblockv1alpha2.StorageNodePhase) *simplyblockv1alpha2.StorageNode {
	n := &simplyblockv1alpha2.StorageNode{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
		Spec: simplyblockv1alpha2.StorageNodeSpec{ClusterRef: cluster}}
	n.Status.Phase = phase
	n.Status.UUID = name + "-uuid"
	return n
}

func run(t *testing.T, s *upgrade.Scope, check func(context.Context, *upgrade.Scope) (upgrade.Findings, error)) upgrade.Findings {
	t.Helper()
	f, err := check(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// U-47: a cluster not online, a node not online, and a running operation each
// refuse the upgrade. A healthy deployment passes.
func TestTheGenericChecksRefuseAnUnhealthyDeployment(t *testing.T) {
	running := &simplyblockv1alpha2.StorageClusterOps{ObjectMeta: metav1.ObjectMeta{Name: "busy", Namespace: ns}}
	running.Status.Phase = simplyblockv1alpha2.StorageClusterOpsPhaseRunning
	s := scopeWith(t,
		aCluster("degraded", simplyblockv1alpha2.StorageClusterPhaseDegraded),
		aNode("down", "degraded", simplyblockv1alpha2.StorageNodePhaseOffline),
		running)

	for name, check := range map[string]func(context.Context, *upgrade.Scope) (upgrade.Findings, error){
		"clusters": clustersHealthy, "nodes": nodesOnline, "in flight": nothingInFlight,
	} {
		if f := run(t, s, check); !f.Blocked() {
			t.Errorf("%s: no refusal on an unhealthy deployment", name)
		}
	}

	healthy := scopeWith(t,
		aCluster("ok", simplyblockv1alpha2.StorageClusterPhaseOnline),
		aNode("up", "ok", simplyblockv1alpha2.StorageNodePhaseOnline))
	for name, check := range map[string]func(context.Context, *upgrade.Scope) (upgrade.Findings, error){
		"clusters": clustersHealthy, "nodes": nodesOnline, "in flight": nothingInFlight,
	} {
		if f := run(t, healthy, check); len(f) != 0 {
			t.Errorf("%s: %v on a healthy deployment", name, f)
		}
	}
}

// U-44: a deployment storing v1alpha1 is sent to the API migration first.
func TestAV1Alpha1StorageVersionIsRefused(t *testing.T) {
	crd := &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: "storageclusters.storage.simplyblock.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{Versions: []apiextensionsv1.CustomResourceDefinitionVersion{
			{Name: "v1alpha1", Storage: true}, {Name: "v1alpha2"},
		}},
	}
	if f := run(t, scopeWith(t, crd), noV1Alpha1Storage); !f.Blocked() {
		t.Error("a v1alpha1 storage version was not refused")
	}
	crd.Spec.Versions[0].Storage, crd.Spec.Versions[1].Storage = false, true
	if f := run(t, scopeWith(t, crd), noV1Alpha1Storage); len(f) != 0 {
		t.Errorf("%v on a v1alpha2 deployment", f)
	}
}

func fastOptions() Options {
	return Options{SimplyblockImage: "quay.io/simplyblock-io/simplyblock:26.4.0-beta7",
		Poll: time.Millisecond, Timeout: 50 * time.Millisecond, Settle: time.Nanosecond}
}

// sourceControlPlane is a local control plane still on the source release.
func sourceControlPlane() *simplyblockv1alpha2.ControlPlane {
	const image crdtypes.ImageReference = "quay.io/simplyblock-io/simplyblock:26.4.0-beta6.1"
	cp := &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{Name: controlPlaneName, Namespace: ns}}
	cp.Spec.Source.Local = &simplyblockv1alpha2.LocalControlPlane{Image: image}
	return cp
}

// U-52: no operation yet is a control-plane upgrade to create. U-53: one that
// succeeded is skipped.
func TestTheControlPlaneUpgradeIsCreatedOnceAndThenSkipped(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	st := upgradeControlPlane(target, fastOptions())
	s := scopeWith(t, sourceControlPlane())

	action, err := st.Describe(context.Background(), s, upgrade.TheUpgrade(ns))
	if err != nil || action == nil || action.Verb != upgrade.VerbCreate {
		t.Fatalf("action = %+v, %v; want the operation to create", action, err)
	}

	done := &simplyblockv1alpha2.ControlPlaneOps{ObjectMeta: metav1.ObjectMeta{Name: OperationName(target), Namespace: ns}}
	done.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded
	s = scopeWith(t, sourceControlPlane(), done)
	if action, err := st.Describe(context.Background(), s, upgrade.TheUpgrade(ns)); err != nil || action != nil {
		t.Errorf("action = %+v, %v; a succeeded upgrade is skipped on a rerun", action, err)
	}
}

// U-55: a failed operation stops the rollout with its message.
func TestAFailedOperationStopsTheRollout(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	failed := &simplyblockv1alpha2.ControlPlaneOps{ObjectMeta: metav1.ObjectMeta{Name: OperationName(target), Namespace: ns}}
	failed.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseFailed
	failed.Status.Message = "the control plane did not come up"
	s := scopeWith(t, sourceControlPlane(), failed)

	err := upgradeControlPlane(target, fastOptions()).Apply(context.Background(), s, upgrade.TheUpgrade(ns))
	if err == nil || !strings.Contains(err.Error(), "did not come up") {
		t.Errorf("err = %v, want the operation's failure carried", err)
	}
}

// The operator replaces the FoundationDB pods when it moves to the target, and
// the control plane is Degraded meanwhile. An operation created then spends its
// Preflight deadline on that, so the step holds the create until the control
// plane is Available.
func TestTheControlPlaneUpgradeWaitsForAnAvailableControlPlane(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	cp := sourceControlPlane()
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseDegraded
	s := scopeWith(t, cp)

	err := upgradeControlPlane(target, fastOptions()).Apply(context.Background(), s, upgrade.TheUpgrade(ns))
	if err == nil || !strings.Contains(err.Error(), "the control plane is Degraded") {
		t.Errorf("err = %v, want the wait for an Available control plane", err)
	}
	var ops simplyblockv1alpha2.ControlPlaneOpsList
	if err := s.Client.List(context.Background(), &ops, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(ops.Items) != 0 {
		t.Errorf("%d operations exist, want none before the control plane is Available", len(ops.Items))
	}
}

// An operation that failed in Preflight changed nothing, and it stays Failed
// for good: a rerun that waited on it could never pass. The rerun replaces it.
func TestAnOperationThatFailedInPreflightIsReplaced(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	cp := sourceControlPlane()
	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
	failed := &simplyblockv1alpha2.ControlPlaneOps{ObjectMeta: metav1.ObjectMeta{Name: OperationName(target), Namespace: ns}}
	failed.Status.Phase = simplyblockv1alpha2.ControlPlaneOpsPhaseFailed
	failed.Status.Step.State = string(simplyblockv1alpha2.ControlPlaneOpsStepPreflight)
	failed.Status.Message = "step Preflight outlived its deadline"
	s := scopeWith(t, cp, failed)

	err := upgradeControlPlane(target, fastOptions()).Apply(context.Background(), s, upgrade.TheUpgrade(ns))
	if err == nil || strings.Contains(err.Error(), "outlived its deadline") {
		t.Errorf("err = %v, want the wait for the new operation, not the old failure", err)
	}
	var ops simplyblockv1alpha2.ControlPlaneOps
	if err := s.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: OperationName(target)}, &ops); err != nil {
		t.Fatalf("read the operation: %v", err)
	}
	if ops.Status.Phase != "" || ops.Spec.Upgrade == nil {
		t.Errorf("operation = %+v, want a new Upgrade in place of the failed one", ops)
	}
}

// The control-plane step refuses to run without the target image.
func TestTheControlPlaneUpgradeNeedsTheTargetImage(t *testing.T) {
	s := scopeWith(t, sourceControlPlane())
	err := upgradeControlPlane(MustVersion("26.4.0-beta7"), Options{}).Validate(context.Background(), s, upgrade.TheUpgrade(ns))
	if err == nil || !strings.Contains(err.Error(), "--simplyblock-image") {
		t.Errorf("err = %v, want the missing flag named", err)
	}
}

// U-57: no clusters is nothing to roll.
func TestNoClustersIsNothingToRoll(t *testing.T) {
	action, err := rollStoragePlane(MustVersion("26.4.0-beta7"), fastOptions()).
		Describe(context.Background(), scopeWith(t), upgrade.TheUpgrade(ns))
	if err != nil || action != nil {
		t.Errorf("action = %+v, %v; want nothing", action, err)
	}
}

// The storage plane is not rolled before every node has resolved its desired
// image against what its cluster reports, and with --spdk-image not before the
// cluster reports that image.
func TestTheStoragePlaneWaitsForTheClustersToReportTheTarget(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	o := fastOptions()
	o.SpdkImage = "quay.io/simplyblock-io/ultra:26.4.0-beta7"

	cluster := aCluster("prod", simplyblockv1alpha2.StorageClusterPhaseOnline)
	cluster.Status.DefaultSpdkImage = "quay.io/simplyblock-io/ultra:26.4.0-beta6.1"
	node := aNode("n1", "prod", simplyblockv1alpha2.StorageNodePhaseOnline)
	node.Status.DesiredSpdkImage = cluster.Status.DefaultSpdkImage

	ok, why, err := clusterSettled(context.Background(), scopeWith(t, cluster, node), target, o, "prod")
	if err != nil || ok || !strings.Contains(why, "default SPDK image") {
		t.Errorf("settled = %v, %q, %v; want it waiting for the cluster to report the target", ok, why, err)
	}

	cluster.Status.DefaultSpdkImage = o.SpdkImage
	ok, why, err = clusterSettled(context.Background(), scopeWith(t, cluster, node), target, o, "prod")
	if err != nil || ok || !strings.Contains(why, "n1") {
		t.Errorf("settled = %v, %q, %v; want it waiting for the node to resolve", ok, why, err)
	}

	node.Status.DesiredSpdkImage = o.SpdkImage
	if ok, why, err := clusterSettled(context.Background(), scopeWith(t, cluster, node), target, o, "prod"); err != nil || !ok {
		t.Errorf("settled = %v, %q, %v; want it settled", ok, why, err)
	}
}

// A rolling restart that succeeded is not created again.
func TestASucceededRollingRestartIsSkipped(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	done := &simplyblockv1alpha2.StorageClusterOps{ObjectMeta: metav1.ObjectMeta{
		Name: OperationName(target, "prod", "restart"), Namespace: ns}}
	done.Status.Phase = simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded
	s := scopeWith(t, aCluster("prod", simplyblockv1alpha2.StorageClusterPhaseOnline), done)

	action, err := rollStoragePlane(target, fastOptions()).Describe(context.Background(), s, upgrade.TheUpgrade(ns))
	if err != nil || action != nil {
		t.Errorf("action = %+v, %v; a succeeded walk is skipped on a rerun", action, err)
	}
}

// The operator step reads the image tag and the rollout state.
func TestTheOperatorIsReadyAtTheTargetOnly(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	deployment := func(tag string, available int32) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: operatorDeployments[0], Namespace: ns}}
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: operatorContainer,
			Image: "quay.io/simplyblock-io/simplyblock-operator:" + tag}}
		d.Status.UpdatedReplicas, d.Status.AvailableReplicas = available, available
		return d
	}
	st := awaitOperator(target, fastOptions())
	for _, tc := range []struct {
		tag       string
		available int32
		ready     bool
	}{
		{"v26.4.0-beta6.2", 1, false},
		{"v26.4.0-beta7", 0, false},
		{"v26.4.0-beta7", 1, true},
	} {
		action, err := st.Describe(context.Background(), scopeWith(t, deployment(tc.tag, tc.available)), upgrade.TheUpgrade(ns))
		if err != nil || (action == nil) != tc.ready {
			t.Errorf("%s with %d available: action = %+v, %v; want ready=%v", tc.tag, tc.available, action, err, tc.ready)
		}
	}
}

func TestOperationNamesCarryTheRelease(t *testing.T) {
	if got := OperationName(MustVersion("26.4.0-beta7"), "prod", "restart"); got != "upgrade-26-4-0-beta7-prod-restart" {
		t.Errorf("name = %q", got)
	}
	if got := imageTag("registry:5000/ns/image:v1.2.3@sha256:abc"); got != "v1.2.3" {
		t.Errorf("tag = %q", got)
	}
	if got := imageTag("registry:5000/ns/image@sha256:abc"); got != "" {
		t.Errorf("tag of a digest-only reference = %q, want none", got)
	}
}

// Regression: the step passed while the old operator pod still ran and held
// the leader lease. Right after `helm upgrade` the new pod is the updated one
// and the old one is still available, so the available count alone is met.
func TestTheOperatorIsNotReadyWhileAnOldPodRemains(t *testing.T) {
	d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: operatorDeployments[0], Namespace: ns}}
	d.Spec.Template.Spec.Containers = []corev1.Container{{Name: operatorContainer,
		Image: "quay.io/simplyblock-io/simplyblock-operator:v26.4.0-beta7"}}
	d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas = 2, 1, 1

	action, err := awaitOperator(MustVersion("26.4.0-beta7"), fastOptions()).
		Describe(context.Background(), scopeWith(t, d), upgrade.TheUpgrade(ns))
	if err != nil || action == nil {
		t.Errorf("action = %+v, %v; the old pod is still running, so the operator is not the target yet", action, err)
	}
}

// Regression: on an OLM install the rollout stopped at its first step,
// `deployments.apps "simplyblock-operator" not found`. OLM names the
// Deployment after the CSV's install strategy and pins its image by digest
// alone, so the step has to find the operator under that name and read the
// release from the tag SB_OPERATOR_IMAGE still carries.
func TestTheOperatorInstalledByOLMIsAwaitedAtTheTarget(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	olmDeployment := func(tag string) *appsv1.Deployment {
		d := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Name: "simplyblock-operator-controller-manager", Namespace: ns}}
		d.Spec.Template.Spec.Containers = []corev1.Container{{Name: operatorContainer,
			Image: "quay.io/simplyblock-io/simplyblock-operator@sha256:55fa7e3f",
			Env: []corev1.EnvVar{{Name: "SB_OPERATOR_IMAGE",
				Value: "quay.io/simplyblock-io/simplyblock-operator:" + tag + "@sha256:55fa7e3f"}}}}
		d.Status.Replicas, d.Status.UpdatedReplicas, d.Status.AvailableReplicas = 1, 1, 1
		return d
	}
	for _, tc := range []struct {
		tag   string
		ready bool
	}{
		{"v26.4.0-beta6.2", false},
		{"v26.4.0-beta7", true},
	} {
		action, err := awaitOperator(target, fastOptions()).
			Describe(context.Background(), scopeWith(t, olmDeployment(tc.tag)), upgrade.TheUpgrade(ns))
		if err != nil || (action == nil) != tc.ready {
			t.Errorf("OLM operator at %s: action = %+v, %v; want ready=%v", tc.tag, action, err, tc.ready)
		}
	}
}

// upgradeRoleVerbs reads the verbs the chart's upgrade role grants on a
// resource, from the rules as the template writes them.
func upgradeRoleVerbs(t *testing.T, resource string) string {
	t.Helper()
	const path = "../../../../helm-charts/charts/simplyblock-operator/templates/upgrade.yaml"
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the chart's upgrade template: %v", err)
	}
	rule := regexp.MustCompile(`resources: \[([^\]]*)\]\s*\n\s*verbs: \[([^\]]*)\]`)
	var verbs []string
	for _, m := range rule.FindAllStringSubmatch(string(raw), -1) {
		if strings.Contains(m[1], `"`+resource+`"`) {
			verbs = append(verbs, m[2])
		}
	}
	return strings.Join(verbs, ", ")
}

// Regression: on OpenShift the rollout Job stopped at the pNFS step: `cannot set an
// ownerRef on a resource you can't delete`. OpenShift's admission
// refuses a change to an object's owner references from a caller that may not
// delete the object, and the role granted update alone on the Service and the
// EndpointSlice the step releases from the StatefulSet. The same role has to
// let a rerun delete a ControlPlaneOps that failed in Preflight.
func TestTheUpgradeRoleCoversWhatTheRolloutWrites(t *testing.T) {
	for _, c := range []struct{ resource, verb string }{
		{"services", "update"}, {"services", "delete"},
		{"endpointslices", "update"}, {"endpointslices", "delete"},
		{"controlplaneops", "create"}, {"controlplaneops", "delete"},
		{"configmaps", "get"}, // resolved.yaml of simplyblock-images, which the storage-plane gate reads
	} {
		if verbs := upgradeRoleVerbs(t, c.resource); !strings.Contains(verbs, `"`+c.verb+`"`) {
			t.Errorf("the upgrade role grants [%s] on %s, want %s among them", verbs, c.resource, c.verb)
		}
	}
}

// resolvedImages is simplyblock-images with resolved.yaml naming ultra for the
// installation, and for the cluster prod when prodUltra is set.
func resolvedImages(installationUltra, prodUltra string) *corev1.ConfigMap {
	return resolvedImagesOf("v26.4.0-beta7", installationUltra, prodUltra)
}

// resolvedImagesOf is resolvedImages as the given release's operator wrote it.
func resolvedImagesOf(release, installationUltra, prodUltra string) *corev1.ConfigMap {
	resolved := "release: " + release + "\nimages:\n  ultra:\n    image: " + installationUltra + "\n"
	if prodUltra != "" {
		resolved += "clusters:\n  " + ns + "/prod:\n    ultra:\n      image: " + prodUltra + "\n"
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "simplyblock-images"},
		Data:       map[string]string{"resolved.yaml": resolved},
	}
}

// From Phase 3 the image list's ultra decides above the control plane's
// default, so the gate waits for every node to resolve the image the operator
// records for its cluster (design-image-list.md §8.7).
func TestTheStoragePlaneWaitsForTheListsUltra(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	o := fastOptions()
	cluster := aCluster("prod", simplyblockv1alpha2.StorageClusterPhaseOnline)
	cluster.Status.DefaultSpdkImage = "quay.io/simplyblock-io/ultra:26.4.0-beta6.1"
	node := aNode("n1", "prod", simplyblockv1alpha2.StorageNodePhaseOnline)
	node.Status.DesiredSpdkImage = cluster.Status.DefaultSpdkImage
	listed := "quay.io/simplyblock-io/ultra:26.4.0@sha256:" + strings.Repeat("a", 64)
	keyed := "quay.io/simplyblock-io/ultra:26.4.1@sha256:" + strings.Repeat("b", 64)

	ok, why, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, resolvedImages(listed, "")), target, o, "prod")
	if err != nil || ok || !strings.Contains(why, "n1") {
		t.Errorf("settled = %v, %q, %v; want it waiting for the node to resolve the list's ultra", ok, why, err)
	}
	node.Status.DesiredSpdkImage = listed
	if ok, why, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, resolvedImages(listed, "")), target, o, "prod"); err != nil || !ok {
		t.Errorf("settled = %v, %q, %v; want it settled on the list's ultra", ok, why, err)
	}
	if ok, _, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, resolvedImages(listed, keyed)), target, o, "prod"); err != nil || ok {
		t.Errorf("settled = %v, %v; want it waiting for the cluster's own ultra", ok, err)
	}
}

// resolved.yaml from the previous release's operator does not decide: the gate
// waits until the target release's operator has recorded its images.
func TestTheStoragePlaneWaitsForTheTargetReleasesRecord(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	cluster := aCluster("prod", simplyblockv1alpha2.StorageClusterPhaseOnline)
	node := aNode("n1", "prod", simplyblockv1alpha2.StorageNodePhaseOnline)
	listed := "quay.io/simplyblock-io/ultra:26.4.0@sha256:" + strings.Repeat("a", 64)
	node.Status.DesiredSpdkImage = listed
	old := resolvedImagesOf("v26.4.0-beta6", listed, "")
	ok, why, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, old), target, fastOptions(), "prod")
	if err != nil || ok || !strings.Contains(why, "26.4.0-beta6") {
		t.Errorf("settled = %v, %q, %v; want it waiting for the target release's record", ok, why, err)
	}
}

// The proxy is held to its record as ultra is: a node whose desired proxy is
// not yet the recorded spdk-proxy has not resolved, and a restart now would
// carry the old proxy.
func TestTheStoragePlaneWaitsForTheListsProxy(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	cluster := aCluster("prod", simplyblockv1alpha2.StorageClusterPhaseOnline)
	node := aNode("n1", "prod", simplyblockv1alpha2.StorageNodePhaseOnline)
	listed := "quay.io/simplyblock-io/ultra:26.4.0@sha256:" + strings.Repeat("a", 64)
	proxy := "quay.io/simplyblock-io/simplyblock:26.4.0@sha256:" + strings.Repeat("c", 64)
	node.Status.DesiredSpdkImage = listed
	node.Status.DesiredSpdkProxyImage = "quay.io/simplyblock-io/simplyblock:26.3.0"
	record := resolvedImages(listed, "")
	record.Data["resolved.yaml"] += "  spdk-proxy:\n    image: " + proxy + "\n"

	ok, why, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, record), target, fastOptions(), "prod")
	if err != nil || ok || !strings.Contains(why, "n1") {
		t.Errorf("settled = %v, %q, %v; want it waiting for the node to resolve the recorded proxy", ok, why, err)
	}
	node.Status.DesiredSpdkProxyImage = proxy
	if ok, why, err := clusterSettled(t.Context(), scopeWith(t, cluster, node, record), target, fastOptions(), "prod"); err != nil || !ok {
		t.Errorf("settled = %v, %q, %v; want it settled on the recorded proxy", ok, why, err)
	}
}

// A ControlPlane pinning its image moves to the chart's target, compared with
// what runs: its status's record, which an upgrade moves before the spec.
func TestAPinnedControlPlaneComparesItsRunningImage(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	o := fastOptions()
	cp := sourceControlPlane()
	cp.Status.Image = o.SimplyblockImage
	st := upgradeControlPlane(target, o)
	if action, err := st.Describe(context.Background(), scopeWith(t, cp), upgrade.TheUpgrade(ns)); err != nil || action != nil {
		t.Errorf("action = %+v, %v; want none for a control plane already running the target", action, err)
	}
	cp.Status.Image = "quay.io/simplyblock-io/simplyblock:26.4.0-beta6.2"
	action, err := st.Describe(context.Background(), scopeWith(t, cp), upgrade.TheUpgrade(ns))
	if err != nil || action == nil || !strings.HasPrefix(action.Detail, cp.Status.Image+" -> ") {
		t.Errorf("action = %+v, %v; want it to name the running image", action, err)
	}
}

// A ControlPlane naming no image follows the image list, so the release
// upgrade moves it to what the target release's operator records for it, with
// the digest, channel, mirror, and override that record carries, never to the
// chart's repository and tag.
func TestAControlPlaneFollowingTheListMovesToItsRecordedImage(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	o := fastOptions()
	recorded := "registry.connect.redhat.com/simplyblock/control-plane:26.4.0@sha256:" + strings.Repeat("d", 64)
	record := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "simplyblock-images"},
		Data:       map[string]string{"resolved.yaml": "release: v26.4.0-beta7\nimages:\n  simplyblock:\n    image: " + recorded + "\n"},
	}
	cp := sourceControlPlane()
	cp.Spec.Source.Local.Image = ""
	cp.Status.Image = recorded
	st := upgradeControlPlane(target, o)
	if action, err := st.Describe(context.Background(), scopeWith(t, cp, record), upgrade.TheUpgrade(ns)); err != nil || action != nil {
		t.Errorf("action = %+v, %v; want none for a control plane on its recorded image", action, err)
	}

	cp.Status.Image = "quay.io/simplyblock-io/simplyblock:26.4.0-beta6.1"
	action, err := st.Describe(context.Background(), scopeWith(t, cp, record), upgrade.TheUpgrade(ns))
	if err != nil || action == nil || action.Detail != cp.Status.Image+" -> "+recorded {
		t.Errorf("action = %+v, %v; want a move to the recorded image", action, err)
	}

	cp.Status.Phase = simplyblockv1alpha2.ControlPlanePhaseAvailable
	s := scopeWith(t, cp, record)
	_ = upgradeControlPlane(target, o).Apply(context.Background(), s, upgrade.TheUpgrade(ns))
	ops := &simplyblockv1alpha2.ControlPlaneOps{}
	if err := s.Client.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: OperationName(target)}, ops); err != nil {
		t.Fatalf("the operation was not created: %v", err)
	}
	if ops.Spec.Upgrade != nil && ops.Spec.Upgrade.Image != "" {
		t.Errorf("spec.upgrade.image = %q, want none, so the operator moves to its own resolution", ops.Spec.Upgrade.Image)
	}
}

// A ControlPlane pinning its image is unpinned once the target release's
// operator has recorded what runs, so the control plane keeps running it and
// follows the image list from then on. Before the record, the step waits:
// dropping the pin first would let the operator resolve another image.
func TestAPinnedControlPlaneIsUnpinnedOnceItsImageIsRecorded(t *testing.T) {
	target := MustVersion("26.4.0-beta7")
	st := unpinControlPlane(target, fastOptions())
	cp := sourceControlPlane()
	if action, err := st.Describe(context.Background(), scopeWith(t, cp), upgrade.TheUpgrade(ns)); err != nil || action == nil {
		t.Fatalf("action = %+v, %v; want the pin to be removed", action, err)
	}

	s := scopeWith(t, cp)
	if err := st.Apply(context.Background(), s, upgrade.TheUpgrade(ns)); err == nil {
		t.Error("the pin was removed before the operator recorded what runs")
	}
	cp.Status.Image = string(cp.Spec.Source.Local.Image)
	s = scopeWith(t, cp)
	if err := st.Apply(context.Background(), s, upgrade.TheUpgrade(ns)); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	var after simplyblockv1alpha2.ControlPlane
	if err := s.Client.Get(context.Background(), client.ObjectKeyFromObject(cp), &after); err != nil {
		t.Fatal(err)
	}
	if after.Spec.Source.Local.Image != "" || after.Status.Image != cp.Status.Image {
		t.Errorf("spec image = %q, status.image = %q, want no pin and the recorded image kept",
			after.Spec.Source.Local.Image, after.Status.Image)
	}
	if action, err := st.Describe(context.Background(), s, upgrade.TheUpgrade(ns)); err != nil || action != nil {
		t.Errorf("action = %+v, %v; want none once unpinned", action, err)
	}
}
