// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The objects of the control plane's local storage driver, as built: placement,
// the plugin's pod, its RBAC, the CSIDriver, the class, and the admission
// policy that reserves it. Scenarios U-48 to U-60, U-95, and U-96 of
// test-plan-controlplane-storage.md.

package controlplane

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/csisidecars"
	"github.com/simplyblock/simplyblock-operator/internal/ownimage"
)

const testOperatorImage = "quay.io/simplyblock-io/simplyblock-operator:v26.4.0"

var testOperatorSubject = rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "simplyblock-operator", Namespace: "simplyblock"}

func storageDaemonSetFor(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, volumeNodes ...string) *appsv1.DaemonSet {
	t.Helper()
	t.Setenv(ownimage.Env, testOperatorImage)
	ds, err := localStorageDaemonSet(cp, volumeNodes)
	if err != nil {
		t.Fatal(err)
	}
	return ds
}

func containerNamed(t *testing.T, ds *appsv1.DaemonSet, name string) corev1.Container {
	t.Helper()
	for _, c := range ds.Spec.Template.Spec.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no container %s in %v", name, ds.Spec.Template.Spec.Containers)
	return corev1.Container{}
}

func requiredTerms(ds *appsv1.DaemonSet) []corev1.NodeSelectorTerm {
	a := ds.Spec.Template.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	return a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
}

func placedControlPlane(cpSelector, fdbSelector map[string]string) *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Spec.Source.Local.NodeSelector = cpSelector
	if fdbSelector != nil {
		cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{NodeSelector: fdbSelector}
	}
	return cp
}

func TestThePluginRunsWhereEitherPlacementRuns(t *testing.T) { // U-48
	cp := placedControlPlane(map[string]string{"role": "cp"}, map[string]string{"role": "fdb"})
	terms := requiredTerms(storageDaemonSetFor(t, cp))
	if len(terms) != 2 {
		t.Fatalf("terms = %+v, want one per placement", terms)
	}
	want := []corev1.NodeSelectorRequirement{{Key: "role", Operator: corev1.NodeSelectorOpIn, Values: []string{"cp"}}}
	if !reflect.DeepEqual(terms[0].MatchExpressions, want) {
		t.Errorf("control plane term = %+v, want %+v", terms[0].MatchExpressions, want)
	}
	if terms[1].MatchExpressions[0].Values[0] != "fdb" {
		t.Errorf("FoundationDB term = %+v", terms[1].MatchExpressions)
	}
}

func TestAnUnconstrainedPlacementPlacesThePluginEverywhere(t *testing.T) { // U-49
	for name, cp := range map[string]*simplyblockv1alpha2.ControlPlane{
		"control plane unset": placedControlPlane(nil, map[string]string{"role": "fdb"}),
		"both unset":          placedControlPlane(nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			if a := storageDaemonSetFor(t, cp).Spec.Template.Spec.Affinity; a != nil {
				t.Fatalf("affinity = %+v, want none", a)
			}
		})
	}
	// The FoundationDB processes fall back to the control plane's selector when
	// they have none, so that alone constrains both, and one term serves both.
	cp := placedControlPlane(map[string]string{"role": "cp"}, nil)
	if terms := requiredTerms(storageDaemonSetFor(t, cp)); len(terms) != 1 {
		t.Fatalf("terms = %+v, want the control plane's selector once", terms)
	}
}

func TestNodesHoldingVolumesKeepThePlugin(t *testing.T) { // U-50
	cp := placedControlPlane(map[string]string{"role": "cp"}, map[string]string{"role": "fdb"})
	terms := requiredTerms(storageDaemonSetFor(t, cp, "worker-2", "worker-1", "worker-2"))
	if len(terms) != 3 {
		t.Fatalf("terms = %+v, want the two placements and the volume holders", terms)
	}
	want := []corev1.NodeSelectorRequirement{{
		Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"worker-1", "worker-2"},
	}}
	if !reflect.DeepEqual(terms[2].MatchFields, want) {
		t.Fatalf("holder term = %+v, want %+v", terms[2].MatchFields, want)
	}

	for _, term := range requiredTerms(storageDaemonSetFor(t, cp)) {
		if len(term.MatchFields) > 0 {
			t.Fatalf("a holder term without volumes: %+v", term)
		}
	}
}

func TestThePluginToleratesBothPlacements(t *testing.T) { // U-51
	shared := corev1.Toleration{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "cp", Effect: corev1.TaintEffectNoSchedule}
	fdbOnly := corev1.Toleration{Key: "fdb", Operator: corev1.TolerationOpExists}
	cp := localControlPlane()
	cp.Spec.Source.Local.Tolerations = []corev1.Toleration{shared}
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{Tolerations: []corev1.Toleration{shared, fdbOnly}}

	got := storageDaemonSetFor(t, cp).Spec.Template.Spec.Tolerations
	if want := []corev1.Toleration{shared, fdbOnly}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tolerations = %+v, want %+v", got, want)
	}
}

func TestOnlyThePluginContainerIsPrivileged(t *testing.T) { // U-52
	ds := storageDaemonSetFor(t, localControlPlane())
	spec := ds.Spec.Template.Spec
	if spec.PriorityClassName != "system-node-critical" {
		t.Errorf("priority class = %q", spec.PriorityClassName)
	}
	if spec.HostNetwork || spec.HostPID {
		t.Error("the plugin uses a host namespace")
	}
	plugin := containerNamed(t, ds, localStoragePluginContainer)
	if plugin.SecurityContext == nil || !ptr.Deref(plugin.SecurityContext.Privileged, false) {
		t.Fatalf("plugin security context = %+v, want privileged", plugin.SecurityContext)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range plugin.VolumeMounts {
		mounts[m.MountPath] = m
	}
	for _, path := range []string{"/var/lib/kubelet/pods", "/var/lib/kubelet/plugins"} {
		if p := mounts[path].MountPropagation; p == nil || *p != corev1.MountPropagationBidirectional {
			t.Errorf("%s propagation = %v, want Bidirectional", path, p)
		}
	}
	for _, path := range []string{"/dev", localStorageRoot} {
		if _, ok := mounts[path]; !ok {
			t.Errorf("no mount at %s", path)
		}
	}
	for _, path := range []string{"/lib/modules", hostEtcMount} {
		if !mounts[path].ReadOnly {
			t.Errorf("%s is not read-only: %+v", path, mounts[path])
		}
	}
	for _, name := range []string{"csi-provisioner", "node-driver-registrar"} {
		c := containerNamed(t, ds, name)
		if c.SecurityContext != nil && ptr.Deref(c.SecurityContext.Privileged, false) {
			t.Errorf("%s is privileged", name)
		}
	}
	if img := containerNamed(t, ds, "csi-provisioner").Image; img != csisidecars.Provisioner {
		t.Errorf("provisioner image = %s", img)
	}
	prov := containerNamed(t, ds, "csi-provisioner").Args
	for _, arg := range []string{"--node-deployment=true", "--enable-capacity=true", "--extra-create-metadata=true"} {
		if !slices.Contains(prov, arg) {
			t.Errorf("provisioner args %q lack %s", prov, arg)
		}
	}
}

func TestThePluginIsConfiguredForTheControlPlane(t *testing.T) { // U-53, U-95
	cp := localControlPlane()
	args := containerNamed(t, storageDaemonSetFor(t, cp), localStoragePluginContainer).Args
	for _, want := range []string{
		"--allowed-namespace=" + testNamespace,
		"--reserve-percent=15",
		"--root=" + localStorageRoot,
		"--endpoint=unix:///csi/csi.sock",
		"--node-id=$(NODE_NAME)",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("args %q lack %s", args, want)
		}
	}

	cp.Spec.Source.Local.LocalStorage = &simplyblockv1alpha2.ControlPlaneLocalStorage{ReservePercent: ptr.To(int32(0))}
	args = containerNamed(t, storageDaemonSetFor(t, cp), localStoragePluginContainer).Args
	if !slices.Contains(args, "--reserve-percent=0") {
		t.Errorf("args %q, want --reserve-percent=0", args)
	}
}

func TestAChangedReserveChangesOnlyTheArgument(t *testing.T) { // U-96
	before := storageDaemonSetFor(t, localControlPlane())
	cp := localControlPlane()
	cp.Spec.Source.Local.LocalStorage = &simplyblockv1alpha2.ControlPlaneLocalStorage{ReservePercent: ptr.To(int32(30))}
	after := storageDaemonSetFor(t, cp)

	beforePlugin := containerNamed(t, before, localStoragePluginContainer)
	afterPlugin := containerNamed(t, after, localStoragePluginContainer)
	i := slices.Index(beforePlugin.Args, "--reserve-percent=15")
	if i < 0 || afterPlugin.Args[i] != "--reserve-percent=30" {
		t.Fatalf("args %q -> %q, want the reserve argument changed in place", beforePlugin.Args, afterPlugin.Args)
	}
	afterPlugin.Args[i] = beforePlugin.Args[i]
	if !reflect.DeepEqual(before.Spec.Template, after.Spec.Template) {
		t.Fatal("the pod template differs in more than the reserve argument")
	}
}

func TestThePluginImageIsTheOperatorsDriverSibling(t *testing.T) { // U-54
	ds := storageDaemonSetFor(t, localControlPlane())
	plugin := containerNamed(t, ds, localStoragePluginContainer)
	if plugin.Image != "quay.io/simplyblock-io/spdkcsi:v26.4.0" {
		t.Errorf("image = %s", plugin.Image)
	}
	if !reflect.DeepEqual(plugin.Command, []string{"/app/controlplane-storage"}) {
		t.Errorf("command = %q", plugin.Command)
	}

	t.Setenv(ownimage.Env, "")
	_, err := localStorageDaemonSet(localControlPlane(), nil)
	if err == nil || !strings.Contains(err.Error(), ownimage.Env) {
		t.Fatalf("err = %v, want one naming %s", err, ownimage.Env)
	}
}

func TestTheNamespaceAllowsThePrivilegedPlugin(t *testing.T) { // U-55
	ns := localStorageNamespace(false)
	if ns.Name != LocalStorageNamespace || ns.Labels["pod-security.kubernetes.io/enforce"] != "privileged" {
		t.Fatalf("namespace = %s %v", ns.Name, ns.Labels)
	}
	if _, ok := ns.Labels["security.openshift.io/scc.podSecurityLabelSync"]; ok {
		t.Error("the OpenShift opt-out is set off OpenShift")
	}
	if localStorageNamespace(true).Labels["security.openshift.io/scc.podSecurityLabelSync"] != "false" {
		t.Error("the OpenShift opt-out is missing on OpenShift")
	}
}

func TestTheCSIDriverIsTheDesigns(t *testing.T) { // U-56
	d := localStorageCSIDriver()
	want := storagev1.CSIDriverSpec{
		AttachRequired:       ptr.To(false),
		PodInfoOnMount:       ptr.To(false),
		StorageCapacity:      ptr.To(true),
		FSGroupPolicy:        ptr.To(storagev1.FileFSGroupPolicy),
		SELinuxMount:         ptr.To(false),
		VolumeLifecycleModes: []storagev1.VolumeLifecycleMode{storagev1.VolumeLifecyclePersistent},
	}
	if d.Name != LocalStorageDriverName || !reflect.DeepEqual(d.Spec, want) {
		t.Fatalf("CSIDriver %s = %+v, want %+v", d.Name, d.Spec, want)
	}
}

func TestTheClassIsLocalAndNeverDefault(t *testing.T) { // U-57
	sc := localStorageClass()
	if sc.Name != LocalStorageClassName || sc.Provisioner != LocalStorageDriverName {
		t.Fatalf("class %s from %s", sc.Name, sc.Provisioner)
	}
	if ptr.Deref(sc.VolumeBindingMode, "") != storagev1.VolumeBindingWaitForFirstConsumer ||
		ptr.Deref(sc.ReclaimPolicy, "") != corev1.PersistentVolumeReclaimDelete ||
		ptr.Deref(sc.AllowVolumeExpansion, true) {
		t.Fatalf("class = %+v", sc)
	}
	if _, ok := sc.Annotations[defaultClassAnnotation]; ok {
		t.Fatal("the class is marked default")
	}
}

func TestADefaultMarkOnTheClassIsRemoved(t *testing.T) { // U-58
	marked := localStorageClass()
	marked.Annotations = map[string]string{defaultClassAnnotation: "true", "keep": "me"}
	c := newClient(t, marked)
	ctx := context.Background()
	if err := unmarkLocalStorageClassDefault(ctx, c); err != nil {
		t.Fatal(err)
	}
	var got storagev1.StorageClass
	if err := c.Get(ctx, client.ObjectKey{Name: LocalStorageClassName}, &got); err != nil {
		t.Fatal(err)
	}
	if _, ok := got.Annotations[defaultClassAnnotation]; ok || got.Annotations["keep"] != "me" {
		t.Fatalf("annotations = %v, want the default mark gone and the rest kept", got.Annotations)
	}

	// Nothing to remove, and no class at all, are both fine.
	if err := unmarkLocalStorageClassDefault(ctx, c); err != nil {
		t.Fatal(err)
	}
	if err := unmarkLocalStorageClassDefault(ctx, newClient(t)); err != nil {
		t.Fatal(err)
	}
}

func TestThePolicyExemptsOnlyTheControlPlanesNamespace(t *testing.T) { // U-59
	binding := localStoragePolicyBinding(testNamespace)
	sel := binding.Spec.MatchResources.NamespaceSelector
	want := &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
		Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpNotIn, Values: []string{testNamespace},
	}}}
	if !reflect.DeepEqual(sel, want) {
		t.Fatalf("namespace selector = %+v, want %+v", sel, want)
	}
	if binding.Spec.PolicyName != localStoragePolicy().Name {
		t.Fatalf("binding names %s", binding.Spec.PolicyName)
	}
	rules := localStoragePolicy().Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || !slices.Contains(rules[0].Resources, "persistentvolumeclaims") ||
		!slices.Equal(rules[0].Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create}) {
		t.Fatalf("policy rules = %+v, want creates of claims", rules)
	}
}

func TestTheSCCBindingIsBuiltOnOpenShiftOnly(t *testing.T) { // U-60
	t.Setenv(ownimage.Env, testOperatorImage)
	for _, openShift := range []bool{false, true} {
		objects, err := localStorageObjects(localControlPlane(), openShift, nil, testOperatorSubject)
		if err != nil {
			t.Fatal(err)
		}
		var binding *rbacv1.RoleBinding
		for _, o := range objects {
			if rb, ok := o.(*rbacv1.RoleBinding); ok && rb.Name == "controlplane-storage-scc-privileged" {
				binding = rb
			}
		}
		if (binding != nil) != openShift {
			t.Fatalf("OpenShift %v: SCC binding built %v", openShift, binding != nil)
		}
		if binding != nil && binding.RoleRef.Name != "system:openshift:scc:privileged" {
			t.Fatalf("SCC binding refers to %s", binding.RoleRef.Name)
		}
	}
}

func TestThePolicyIsAppliedBeforeTheClass(t *testing.T) {
	t.Setenv(ownimage.Env, testOperatorImage)
	objects, err := localStorageObjects(localControlPlane(), false, nil, testOperatorSubject)
	if err != nil {
		t.Fatal(err)
	}
	index := func(kind string) int {
		return slices.IndexFunc(objects, func(o client.Object) bool {
			return strings.HasSuffix(reflect.TypeOf(o).Elem().Name(), kind)
		})
	}
	if p, c := index("ValidatingAdmissionPolicy"), index("StorageClass"); p < 0 || c < 0 || p > c {
		t.Fatalf("policy at %d, class at %d", p, c)
	}
	if index("Namespace") != 0 {
		t.Fatal("the namespace is not applied first")
	}
	if r, d := index("Role"), index("DaemonSet"); r < 0 || r > d {
		t.Fatalf("installer role at %d, DaemonSet at %d", r, d)
	}
}

// The operator writes DaemonSets in its own namespace only (#204), so it grants
// itself the plugin's DaemonSet in the plugin's namespace and nothing more.
func TestTheOperatorMayWriteOnlyThePluginsDaemonSet(t *testing.T) {
	operator := rbacv1.Subject{Kind: rbacv1.ServiceAccountKind, Name: "simplyblock-operator", Namespace: "simplyblock"}
	role, binding := localStorageInstallerRole(), localStorageInstallerBinding(operator)
	if role.Namespace != LocalStorageNamespace || binding.Namespace != LocalStorageNamespace {
		t.Fatalf("role in %s, binding in %s", role.Namespace, binding.Namespace)
	}
	want := []rbacv1.PolicyRule{{
		APIGroups: []string{"apps"}, Resources: []string{"daemonsets"},
		ResourceNames: []string{localStorageName}, Verbs: []string{"update", "patch", "delete"},
	}, {
		APIGroups: []string{"apps"}, Resources: []string{"daemonsets"}, Verbs: []string{"create"},
	}}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Fatalf("rules = %+v, want %+v", role.Rules, want)
	}
	if binding.RoleRef.Name != role.Name || !reflect.DeepEqual(binding.Subjects, []rbacv1.Subject{operator}) {
		t.Fatalf("binding = %+v", binding)
	}
}

// external-provisioner answers a ResourceExhausted on a WaitForFirstConsumer
// claim by removing the claim's selected-node annotation, so the scheduler
// picks another node. That is an update of the claim (U-122).
func TestThePluginCanSendAClaimBackToTheScheduler(t *testing.T) {
	var verbs []string
	for _, rule := range localStorageClusterRole().Rules {
		if slices.Contains(rule.Resources, "persistentvolumeclaims") {
			verbs = append(verbs, rule.Verbs...)
		}
	}
	if !slices.Contains(verbs, "update") {
		t.Fatalf("persistentvolumeclaims verbs = %v, want update", verbs)
	}
}

// Talos mounts /etc read-only and has no /etc/modprobe.d. A host path without
// a type is created when it is missing, so a mount of that directory keeps the
// plugin's container from starting there. The host's /etc, which every node
// has, is mounted instead, and must exist (U-127).
func TestThePluginMountsTheHostsEtcAndNothingBelowIt(t *testing.T) {
	ds := storageDaemonSetFor(t, localControlPlane())
	var etc *corev1.HostPathVolumeSource
	for _, v := range ds.Spec.Template.Spec.Volumes {
		switch {
		case v.HostPath == nil:
		case strings.HasPrefix(v.HostPath.Path, "/etc/"):
			t.Errorf("volume %s mounts the host's %s", v.Name, v.HostPath.Path)
		case v.HostPath.Path == "/etc":
			etc = v.HostPath
		}
	}
	if etc == nil || etc.Type == nil || *etc.Type != corev1.HostPathDirectory {
		t.Fatalf("the host's /etc is not mounted as an existing directory: %+v", etc)
	}
}

// The plugin runs from the operator's tag, which on a development build is a
// moving one, so it is pulled the way the control plane's own images are
// (U-129).
func TestThePluginIsPulledLikeTheControlPlane(t *testing.T) {
	for _, policy := range []corev1.PullPolicy{corev1.PullAlways, corev1.PullIfNotPresent} {
		cp := localControlPlane()
		cp.Spec.Source.Local.ImagePullPolicy = policy
		c := containerNamed(t, storageDaemonSetFor(t, cp), localStoragePluginContainer)
		if c.ImagePullPolicy != policy {
			t.Errorf("spec policy %s: plugin pulls %q", policy, c.ImagePullPolicy)
		}
	}
}
