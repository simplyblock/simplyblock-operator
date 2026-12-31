// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// buildDeployment, buildService, and the TLS provider dispatch between them
// (design-objectstore.md §4, §5), proved as pure functions: no cluster, no
// client.Client.

package objectstore

import (
	"maps"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"

	"github.com/simplyblock/atlas/bucketdelivery"
	"github.com/simplyblock/atlas/kube"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	testObjectStoreNamespace = "default"
	testObjectStoreOnlyName  = "team-a-store"
)

var testObjectStoreBuckets = simplyblockv1alpha2.ObjectStoreBuckets{
	StorageClassName: "simplyblock-pnfs",
	CapacityBytes:    10 << 30,
}

func testObjectStoreSpec(mutate ...func(*simplyblockv1alpha2.ObjectStore)) *simplyblockv1alpha2.ObjectStore {
	store := &simplyblockv1alpha2.ObjectStore{}
	store.Name = testObjectStoreOnlyName
	store.Namespace = testObjectStoreNamespace
	store.Spec = simplyblockv1alpha2.ObjectStoreSpec{
		Image:   "docker.io/simplyblock/gateway:main",
		Port:    9000,
		Buckets: testObjectStoreBuckets,
	}
	for _, m := range mutate {
		m(store)
	}
	return store
}

// Every gateway pod carries a hostPath volume DeliverBucket's own bind
// mounts need to reach it (design-bucket-provisioning.md §5.1, §5.4):
// without this, a bucket delivered after the pod started would never
// become visible inside it, since propagation has nothing to propagate
// into. The volume's path, its mount path, and GATEWAY_ROOT_DIR must all be
// the identical ObjectStore-scoped subdirectory (gatewayMountPrefix), not
// just the GATEWAY_ROOT_DIR env var alone.
//
// Regression: 2026-11-09-gateway-root-dir-not-created — live on cluster91,
// the gateway crashed on every start with "chdir .../simplyblock/
// simplyblock-s3: no such file or directory." GATEWAY_ROOT_DIR had been
// scoped to the per-ObjectStore subdirectory (tasks.md D4's MountPrefix
// fix), but the hostPath volume's own Path and the container's MountPath
// were left at the bare shared root, which DirectoryOrCreate does create —
// the deeper, scoped subdirectory it does not, since nothing else creates
// it either. The three paths have to agree, or the directory the gateway is
// told to chdir into may never exist.
func TestBuildDeploymentMountsTheBucketHostPathAtItsOwnObjectStoreScopedPath(t *testing.T) {
	store := testObjectStoreSpec()
	deployment := buildDeployment(store)
	wantPath := bucketdelivery.GatewayMountRoot + "/" + testObjectStoreNamespace + "/" + testObjectStoreOnlyName

	container := deployment.Spec.Template.Spec.Containers[0]
	var mount *corev1.VolumeMount
	for i := range container.VolumeMounts {
		if container.VolumeMounts[i].Name == bucketMountVolumeName {
			mount = &container.VolumeMounts[i]
		}
	}
	if mount == nil {
		t.Fatalf("no volume mount named %q, want the gateway container to carry it", bucketMountVolumeName)
	}
	if mount.MountPath != wantPath {
		t.Errorf("mount path = %q, want %q (this ObjectStore's own scoped subdirectory)", mount.MountPath, wantPath)
	}
	if mount.MountPropagation == nil || *mount.MountPropagation != corev1.MountPropagationHostToContainer {
		t.Errorf("mountPropagation = %v, want HostToContainer", mount.MountPropagation)
	}

	var volume *corev1.Volume
	for i := range deployment.Spec.Template.Spec.Volumes {
		if deployment.Spec.Template.Spec.Volumes[i].Name == bucketMountVolumeName {
			volume = &deployment.Spec.Template.Spec.Volumes[i]
		}
	}
	if volume == nil || volume.HostPath == nil || volume.HostPath.Path != wantPath {
		t.Fatalf("volume %q = %+v, want a hostPath volume at %q (DirectoryOrCreate, so it exists before the gateway chdirs into it)",
			bucketMountVolumeName, volume, wantPath)
	}
	if volume.HostPath.Type == nil || *volume.HostPath.Type != corev1.HostPathDirectoryOrCreate {
		t.Errorf("hostPath.type = %v, want DirectoryOrCreate: the scoped subdirectory does not pre-exist on a fresh node", volume.HostPath.Type)
	}

	var rootDir string
	for _, env := range container.Env {
		if env.Name == gatewayRootDirEnv {
			rootDir = env.Value
		}
	}
	if rootDir != wantPath {
		t.Errorf("%s = %q, want %q, identical to the volume's own path and mount path", gatewayRootDirEnv, rootDir, wantPath)
	}
}

// Regression: issues/19-mc-smoke-test-bucket-not-found.md, tasks.md D4 — two
// ObjectStores whose gateway pods land on the same node shared one flat
// GATEWAY_ROOT_DIR, so each gateway's posix backend (BucketLinks mode)
// listed every bucket delivered to that node for every ObjectStore, not only
// its own. Reproduced twice on independently fresh cluster91 deployments
// (mc test_rb against a fresh same-named bucket in a different ObjectStore).
func TestBuildDeploymentScopesGatewayRootDirPerObjectStore(t *testing.T) {
	storeA := testObjectStoreSpec(func(s *simplyblockv1alpha2.ObjectStore) { s.Namespace = "team-a"; s.Name = "store" })
	storeB := testObjectStoreSpec(func(s *simplyblockv1alpha2.ObjectStore) { s.Namespace = "team-b"; s.Name = "store" })

	rootDirOf := func(store *simplyblockv1alpha2.ObjectStore) string {
		deployment := buildDeployment(store)
		for _, env := range deployment.Spec.Template.Spec.Containers[0].Env {
			if env.Name == gatewayRootDirEnv {
				return env.Value
			}
		}
		return ""
	}

	rootDirA, rootDirB := rootDirOf(storeA), rootDirOf(storeB)
	if rootDirA == "" || rootDirB == "" {
		t.Fatalf("missing %s: storeA=%q storeB=%q", gatewayRootDirEnv, rootDirA, rootDirB)
	}
	if rootDirA == rootDirB {
		t.Fatalf("two ObjectStores in different namespaces, same name, both got %s=%q; "+
			"storeB's gateway would list storeA's buckets as its own", gatewayRootDirEnv, rootDirA)
	}
}

// D1 (tasks.md): a second gateway replica only buys availability if it can
// never land on the same node as the first — otherwise one node failure
// takes out every replica at once and the extra pod bought nothing. Required
// rather than preferred, matching spreadAcrossHosts's own reasoning in
// internal/controllers/controlplane/podspec.go: two instances on one
// machine survive a process crash and not the machine.
func TestBuildDeploymentRequiresGatewayReplicasOnDifferentNodes(t *testing.T) {
	store := testObjectStoreSpec()
	deployment := buildDeployment(store)

	affinity := deployment.Spec.Template.Spec.Affinity
	if affinity == nil || affinity.PodAntiAffinity == nil {
		t.Fatalf("pod template carries no PodAntiAffinity, want one keeping replicas off the same node")
	}
	required := affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if len(required) != 1 {
		t.Fatalf("RequiredDuringSchedulingIgnoredDuringExecution has %d terms, want exactly 1", len(required))
	}
	term := required[0]
	if term.TopologyKey != "kubernetes.io/hostname" {
		t.Errorf("topologyKey = %q, want kubernetes.io/hostname", term.TopologyKey)
	}
	if term.LabelSelector == nil || term.LabelSelector.MatchLabels[gatewayInstanceLabel] != store.Name {
		t.Errorf("labelSelector = %+v, want it to match this ObjectStore's own gateway pods (%s=%s)",
			term.LabelSelector, gatewayInstanceLabel, store.Name)
	}
	if len(affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution) != 0 {
		t.Errorf("also carries a Preferred rule; want only the Required one, so this is never silently soft")
	}
}

// Regression: review of #1364. A gateway pod does not mount its buckets
// through a claim: the S3Bucket controller delivers each bucket's pNFS
// volume to whichever nodes the gateway pods landed on, so the volume's node
// affinity never placed them. A gateway on a node whose kernel lacks the pNFS
// layout client served every byte through the metadata server, with nothing
// failing to say so. The gateway requires the label a pNFS volume does.
func TestBuildDeploymentRequiresANodeWhosePNFSClientCanOpenTheDevice(t *testing.T) {
	store := testObjectStoreSpec()
	store.Spec.NodeSelector = map[string]string{"node-role.example/storage": "s3"}
	spec := buildDeployment(store).Spec.Template.Spec

	if spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
		spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		t.Fatalf("pod template carries no required node affinity, want %s=true", kube.LabelPNFSClientCapable)
	}
	terms := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) == 0 {
		t.Fatal("required node affinity has no terms")
	}
	for i, term := range terms {
		found := false
		for _, expr := range term.MatchExpressions {
			if expr.Key == kube.LabelPNFSClientCapable && expr.Operator == corev1.NodeSelectorOpIn &&
				slices.Equal(expr.Values, []string{"true"}) {
				found = true
			}
		}
		if !found {
			t.Errorf("node selector term %d = %+v, want it to require %s=true", i, term, kube.LabelPNFSClientCapable)
		}
	}
	if spec.NodeSelector["node-role.example/storage"] != "s3" {
		t.Errorf("nodeSelector = %v, want the ObjectStore's own selector kept beside the requirement", spec.NodeSelector)
	}
	if spec.Affinity.PodAntiAffinity == nil {
		t.Error("the node requirement replaced the replicas' anti-affinity")
	}
}

// U-09: the pod template carries the label
// design-bucket-provisioning.md's S3BucketReconciler finds gateway pods by.
func TestBuildDeploymentCarriesTheGatewayInstanceLabel(t *testing.T) {
	store := testObjectStoreSpec()
	deployment := buildDeployment(store)

	got := deployment.Spec.Template.Labels[gatewayInstanceLabel]
	if got != store.Name {
		t.Errorf("pod template label %s = %q, want %q", gatewayInstanceLabel, got, store.Name)
	}
	if deployment.Spec.Selector.MatchLabels[gatewayInstanceLabel] != store.Name {
		t.Errorf("selector label %s = %q, want %q",
			gatewayInstanceLabel, deployment.Spec.Selector.MatchLabels[gatewayInstanceLabel], store.Name)
	}
}

// U-10: spec.envFrom is copied onto the gateway container's own envFrom
// unmodified.
func TestBuildDeploymentCopiesEnvFromUnmodified(t *testing.T) {
	envFrom := []corev1.EnvFromSource{
		{SecretRef: &corev1.SecretEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "team-a-store-vault-token"}}},
	}
	store := testObjectStoreSpec(func(o *simplyblockv1alpha2.ObjectStore) { o.Spec.EnvFrom = envFrom })

	deployment := buildDeployment(store)

	got := deployment.Spec.Template.Spec.Containers[0].EnvFrom
	if len(got) != 1 || got[0].SecretRef == nil || got[0].SecretRef.Name != "team-a-store-vault-token" {
		t.Errorf("gateway container envFrom = %+v, want %+v copied unmodified", got, envFrom)
	}
}

// U-11: spec.replicas unset requests the default of 2.
func TestBuildDeploymentDefaultsReplicasToTwo(t *testing.T) {
	store := testObjectStoreSpec()
	deployment := buildDeployment(store)

	if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 2 {
		t.Errorf("replicas = %v, want a pointer to 2", deployment.Spec.Replicas)
	}
}

// U-37: the PodDisruptionBudget allows one eviction at a time, lets unhealthy
// pods go regardless, and selects exactly the pods the Deployment's template
// labels.
func TestBuildPodDisruptionBudgetAllowsOneEvictionOfTheGatewayPods(t *testing.T) {
	store := testObjectStoreSpec()
	pdb := buildPodDisruptionBudget(store)
	deployment := buildDeployment(store)

	if pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.IntValue() != 1 {
		t.Errorf("maxUnavailable = %v, want 1", pdb.Spec.MaxUnavailable)
	}
	if pdb.Spec.UnhealthyPodEvictionPolicy == nil || *pdb.Spec.UnhealthyPodEvictionPolicy != policyv1.AlwaysAllow {
		t.Errorf("unhealthyPodEvictionPolicy = %v, want AlwaysAllow", pdb.Spec.UnhealthyPodEvictionPolicy)
	}
	if pdb.Spec.MinAvailable != nil {
		t.Errorf("minAvailable = %v, want unset", pdb.Spec.MinAvailable)
	}
	if !maps.Equal(pdb.Spec.Selector.MatchLabels, deployment.Spec.Template.Labels) {
		t.Errorf("selector = %v, want the pod template's labels %v",
			pdb.Spec.Selector.MatchLabels, deployment.Spec.Template.Labels)
	}
}

// U-12: the Service is ClusterIP, carries exactly spec.port, and selects the
// same label the Deployment's pod template carries.
func TestBuildServiceIsClusterIPOnSpecPortSelectingTheDeployment(t *testing.T) {
	store := testObjectStoreSpec()
	service := buildService(store)

	if service.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Errorf("Service type = %q, want ClusterIP", service.Spec.Type)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != store.Spec.Port {
		t.Errorf("Service ports = %+v, want exactly one port %d", service.Spec.Ports, store.Spec.Port)
	}
	if service.Spec.Selector[gatewayInstanceLabel] != store.Name {
		t.Errorf("Service selector %s = %q, want %q",
			gatewayInstanceLabel, service.Spec.Selector[gatewayInstanceLabel], store.Name)
	}
}

// U-13: spec.port at its minimum (1) and maximum (65535) are both carried
// through unchanged.
func TestBuildServicePortAtItsLimits(t *testing.T) {
	for _, port := range []int32{1, 65535} {
		store := testObjectStoreSpec(func(o *simplyblockv1alpha2.ObjectStore) { o.Spec.Port = port })
		service := buildService(store)
		if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != port {
			t.Errorf("port %d: Service ports = %+v, want exactly one port %d", port, service.Spec.Ports, port)
		}
	}
}

// U-14: the Service carries no TLS annotation, and the Certificate
// utils.BuildServiceServingCertificate builds names this ObjectStore's
// Service and Secret.
func TestBuildServiceCarriesNoTLSAnnotationAndACertificateIsBuilt(t *testing.T) {
	store := testObjectStoreSpec()
	service := buildService(store)

	if len(service.Annotations) != 0 {
		t.Errorf("Service annotations = %+v, want none", service.Annotations)
	}

	cert := utils.BuildServiceServingCertificate(store.Namespace, store.Name, tlsSecretName(store.Name))
	if cert.GetName() != store.Name || cert.GetNamespace() != store.Namespace {
		t.Errorf("Certificate = %s/%s, want %s/%s", cert.GetNamespace(), cert.GetName(), store.Namespace, store.Name)
	}
}

// The gateway creates and deletes S3Buckets for CreateBucket and DeleteBucket
// under its own identity, so every gateway pod runs as the ServiceAccount
// buildServiceAccount names.
func TestBuildDeploymentRunsAsTheGatewayServiceAccount(t *testing.T) {
	store := testObjectStoreSpec()
	deployment := buildDeployment(store)

	if got, want := deployment.Spec.Template.Spec.ServiceAccountName, buildServiceAccount(store).Name; got != want {
		t.Errorf("serviceAccountName = %q, want %q", got, want)
	}
}

// The gateway fills every S3Bucket it creates from these: which ObjectStore
// it serves, the namespace to create in, and spec.buckets.
func TestBuildDeploymentPassesTheBucketSettingsToTheGateway(t *testing.T) {
	store := testObjectStoreSpec()
	container := buildDeployment(store).Spec.Template.Spec.Containers[0]

	env := map[string]string{}
	for _, e := range container.Env {
		env[e.Name] = e.Value
	}
	for name, want := range map[string]string{
		gatewayObjectStoreEnv:         store.Name,
		gatewayNamespaceEnv:           store.Namespace,
		gatewayBucketStorageClassEnv:  "simplyblock-pnfs",
		gatewayBucketCapacityBytesEnv: "10737418240",
	} {
		if got, ok := env[name]; !ok || got != want {
			t.Errorf("%s = %q (set: %v), want %q", name, got, ok, want)
		}
	}
}

// issues/13: the gateway rejected every client that did not sign for
// us-east-1, with no field anywhere to configure another region, because
// GATEWAY_REGION did not exist. spec.region is that field.
func TestBuildDeploymentPassesTheRegionToTheGateway(t *testing.T) {
	store := testObjectStoreSpec(func(s *simplyblockv1alpha2.ObjectStore) {
		s.Spec.Region = "eu-central-1"
	})
	container := buildDeployment(store).Spec.Template.Spec.Containers[0]

	env := map[string]string{}
	for _, e := range container.Env {
		env[e.Name] = e.Value
	}
	if got, ok := env[gatewayRegionEnv]; !ok || got != "eu-central-1" {
		t.Errorf("%s = %q (set: %v), want eu-central-1", gatewayRegionEnv, got, ok)
	}
}

// The Service and the container port follow spec.port, so the gateway has to
// listen there too: it binds VGW_PORT, and left unset that is :9000, which no
// Service port pointed at when spec.port named another.
func TestBuildDeploymentTellsTheGatewayWhichPortToListenOn(t *testing.T) {
	store := testObjectStoreSpec(func(s *simplyblockv1alpha2.ObjectStore) {
		s.Spec.Port = 9443
	})
	container := buildDeployment(store).Spec.Template.Spec.Containers[0]

	env := map[string]string{}
	for _, e := range container.Env {
		env[e.Name] = e.Value
	}
	if got, ok := env["VGW_PORT"]; !ok || got != ":9443" {
		t.Errorf("VGW_PORT = %q (set: %v), want :9443", got, ok)
	}
	if got := container.Ports[0].ContainerPort; got != 9443 {
		t.Errorf("containerPort = %d, want 9443", got)
	}
}

// The gateway serves the certificate mounted from the TLS Secret
// cert-manager writes.
func TestBuildDeploymentPointsTheGatewayAtTheMountedCertificate(t *testing.T) {
	store := testObjectStoreSpec()
	container := buildDeployment(store).Spec.Template.Spec.Containers[0]

	env := map[string]string{}
	for _, e := range container.Env {
		env[e.Name] = e.Value
	}
	for name, want := range map[string]string{
		gatewayTLSCertFileEnv: tlsMountPath + "/tls.crt",
		gatewayTLSKeyFileEnv:  tlsMountPath + "/tls.key",
	} {
		if got, ok := env[name]; !ok || got != want {
			t.Errorf("%s = %q (set: %v), want %q", name, got, ok, want)
		}
	}
}

// The gateway's Role grants exactly what CreateBucket and DeleteBucket use,
// on S3Buckets only, and its RoleBinding binds it to the gateway's
// ServiceAccount and nothing else.
func TestBuildGatewayRBACGrantsOnlyTheBucketLifecycle(t *testing.T) {
	store := testObjectStoreSpec()
	sa := buildServiceAccount(store)
	role := buildRole(store)
	binding := buildRoleBinding(store)

	if sa.Namespace != store.Namespace || role.Namespace != store.Namespace || binding.Namespace != store.Namespace {
		t.Errorf("namespaces = %q/%q/%q, want all %q", sa.Namespace, role.Namespace, binding.Namespace, store.Namespace)
	}

	if len(role.Rules) != 1 {
		t.Fatalf("rules = %+v, want exactly one", role.Rules)
	}
	rule := role.Rules[0]
	if !slices.Equal(rule.APIGroups, []string{simplyblockv1alpha2.GroupVersion.Group}) ||
		!slices.Equal(rule.Resources, []string{"s3buckets"}) ||
		!slices.Equal(rule.Verbs, []string{"get", "create", "delete"}) {
		t.Errorf("rule = %+v, want get/create/delete on %s s3buckets", rule, simplyblockv1alpha2.GroupVersion.Group)
	}

	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name {
		t.Errorf("roleRef = %+v, want Role/%s", binding.RoleRef, role.Name)
	}
	if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != "ServiceAccount" ||
		binding.Subjects[0].Name != sa.Name || binding.Subjects[0].Namespace != sa.Namespace {
		t.Errorf("subjects = %+v, want only ServiceAccount %s/%s", binding.Subjects, sa.Namespace, sa.Name)
	}
}
