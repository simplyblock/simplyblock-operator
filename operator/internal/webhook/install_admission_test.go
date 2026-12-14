// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What a fresh install's own objects must survive: admission, on a cluster where
// the operator serving the webhooks is part of the same install and is not up
// yet.
//
// The chart renders a SimplyblockDriver beside the Deployment that validates it
// (design-simplyblockdriver.md §8), so on a first install the API server is asked
// to admit that object seconds after the webhook configuration is registered and
// roughly a minute before the operator answers on the service. Whether that
// succeeds is decided by one field of the generated configuration, which is why
// this test reads the generated file rather than a copy of it.
//
// It lives beside the validators rather than under a chart test because the field
// it pins is written as a kubebuilder marker in this package, and `helm-sync`
// copies it into the chart from here.

package webhook

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	admissionv1 "k8s.io/api/admission/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var (
	sharedEnvOnce   sync.Once
	sharedEnv       *envtest.Environment
	sharedEnvClient client.Client
	sharedEnvErr    error
)

// TestMain stops the shared apiserver once, after every test that used one.
func TestMain(m *testing.M) {
	code := m.Run()
	if sharedEnv != nil {
		_ = sharedEnv.Stop()
	}
	os.Exit(code)
}

// apiServer returns a client against a real apiserver with this repository's
// CRDs installed, starting one on first use.
//
// A real one is the point here: admission is the apiserver's, and a fake client
// admits everything, so the behavior this file is about is invisible below this
// level.
func apiServer(t *testing.T) client.Client {
	t.Helper()
	sharedEnvOnce.Do(func() {
		if err := simplyblockv1alpha2.AddToScheme(scheme.Scheme); err != nil {
			sharedEnvErr = err
			return
		}
		sharedEnv = &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true,
			BinaryAssetsDirectory: envTestBinaryDir(),
		}
		cfg, err := sharedEnv.Start()
		if err != nil {
			sharedEnvErr = err
			return
		}
		sharedEnvClient, sharedEnvErr = client.New(cfg, client.Options{Scheme: scheme.Scheme})
	})
	if sharedEnvErr != nil {
		t.Fatalf("starting the test apiserver: %v", sharedEnvErr)
	}
	return sharedEnvClient
}

// envTestBinaryDir locates the envtest asset binaries in the repository-root
// .bin that `make setup-envtest` populates, so that the test runs from an editor
// as well as from the Makefile.
func envTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "..", ".bin", "k8s")
	entries, err := os.ReadDir(basePath)
	if err != nil {
		logf.Log.Error(err, "the envtest assets could not be read", "path", basePath)
		return ""
	}
	for _, entry := range entries {
		if entry.IsDir() {
			return filepath.Join(basePath, entry.Name())
		}
	}
	return ""
}

// registerGeneratedWebhooks applies the webhook configurations exactly as
// `make manifests` generates them, and points nothing at a running server.
//
// The generated clientConfig names a service in a namespace neither of which
// exists here, which is the same condition a first install is in: the
// configuration is registered, and the endpoint behind it is not there yet. What
// the apiserver does about that is the failurePolicy's answer, and that is the
// field under test.
func registerGeneratedWebhooks(t *testing.T, c client.Client) {
	t.Helper()
	t.Cleanup(registerGeneratedWebhooksUntilCleanup(t, c))
}

// registerGeneratedWebhooksUntilCleanup registers the same configurations and
// returns the function that removes them, for a test that has to clean up its
// own objects without the webhooks in the way.
func registerGeneratedWebhooksUntilCleanup(t *testing.T, c client.Client) func() {
	t.Helper()
	var registered []client.Object
	unregister := func() {
		for _, object := range registered {
			_ = c.Delete(context.Background(), object)
		}
		registered = nil
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "webhook", "manifests.yaml"))
	if err != nil {
		t.Fatalf("reading the generated webhook manifests: %v", err)
	}

	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		object := &unstructured.Unstructured{}
		if err := decoder.Decode(object); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("decoding the generated webhook manifests: %v", err)
		}
		if len(object.Object) == 0 {
			continue
		}
		if err := c.Create(context.Background(), object); err != nil {
			unregister()
			t.Fatalf("registering %s/%s: %v", object.GetKind(), object.GetName(), err)
		}
		registered = append(registered, object)
	}
	return unregister
}

// TestBootstrapDriverIsAdmittedWhileTheOperatorIsNotServing covers the object the
// chart writes on a first install.
//
// Regression: 2026-09-20-fresh-install-blocked-by-driver-webhook — a first
// `helm install` of the chart failed with `Internal error occurred: failed
// calling webhook "vsimplyblockdriver.simplyblock.io": no endpoints available for
// service "simplyblock-operator-webhook-service"`. The release stopped at the
// SimplyblockDriver, which left a cluster carrying an operator, a control plane,
// and no CSI driver, and the install had to be run a second time to complete.
func TestBootstrapDriverIsAdmittedWhileTheOperatorIsNotServing(t *testing.T) {
	c := apiServer(t)
	registerGeneratedWebhooks(t, c)

	driver := &simplyblockv1alpha2.SimplyblockDriver{
		ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: "default"},
	}
	if err := c.Create(context.Background(), driver); err != nil {
		t.Fatalf("the chart's SimplyblockDriver was refused while the operator was not serving, "+
			"which is every first install of the chart: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), driver) })
}

// TestBootstrapControlPlaneIsAdmittedWhileTheOperatorIsNotServing covers the
// other object the chart writes on a first install. The operator-namespace rule
// (#204) routes ControlPlane creates to the operator, so the same failurePolicy
// question the driver answers applies to it.
func TestBootstrapControlPlaneIsAdmittedWhileTheOperatorIsNotServing(t *testing.T) {
	c := apiServer(t)
	registerGeneratedWebhooks(t, c)

	controlPlane := &simplyblockv1alpha2.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: "simplyblock", Namespace: "default"},
		Spec: simplyblockv1alpha2.ControlPlaneSpec{
			Source: simplyblockv1alpha2.ControlPlaneSource{Local: &simplyblockv1alpha2.LocalControlPlane{Image: "registry.example/cp:1"}},
		},
	}
	if err := c.Create(context.Background(), controlPlane); err != nil {
		t.Fatalf("the chart's ControlPlane was refused while the operator was not serving, "+
			"which is every first install of the chart: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), controlPlane) })
}

// TestAStorageClusterIsDeletedWhileTheOperatorIsNotServing covers an uninstall
// that removes the operator before the clusters. The delete check refuses
// deleting a supercluster that members still name, and a delete refused for
// want of the operator would strand every cluster behind a webhook nothing
// answers, so that check fails open.
func TestAStorageClusterIsDeletedWhileTheOperatorIsNotServing(t *testing.T) {
	c := apiServer(t)
	cluster := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "uninstalled", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			Supercluster: &simplyblockv1alpha2.SuperclusterSpec{},
		},
	}
	if err := c.Create(context.Background(), cluster); err != nil {
		t.Fatalf("create the cluster: %v", err)
	}
	registerGeneratedWebhooks(t, c)

	if err := c.Delete(context.Background(), cluster); err != nil {
		t.Errorf("deleting a StorageCluster was refused while the operator was not serving: %v", err)
	}
}

// TestFinalizersAreRemovedWhileTheOperatorIsNotServing covers an uninstall that
// removes the operator before the ControlPlane and the NFSExports, both of which
// carry a finalizer. Removing a finalizer is an UPDATE, and the
// operator-managed-fields webhook fails closed on UPDATE, so without a
// condition that keeps metadata-only updates off it the finalizer could never be
// removed and the namespace would hang until the webhook configuration was
// deleted by hand. A spec change is still sent to the webhook, and refused while
// nothing answers it.
func TestFinalizersAreRemovedWhileTheOperatorIsNotServing(t *testing.T) {
	c := apiServer(t)
	for _, tc := range []struct {
		name       string
		object     client.Object
		changeSpec func(client.Object)
	}{
		{
			name: "ControlPlane",
			object: &simplyblockv1alpha2.ControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: "uninstalled", Namespace: "default", Finalizers: []string{"storage.simplyblock.io/test"}},
				Spec: simplyblockv1alpha2.ControlPlaneSpec{
					Source: simplyblockv1alpha2.ControlPlaneSource{Local: &simplyblockv1alpha2.LocalControlPlane{Image: "registry.example/cp:1"}},
				},
			},
			changeSpec: func(o client.Object) {
				o.(*simplyblockv1alpha2.ControlPlane).Spec.Source.Local.Image = "registry.example/cp:2"
			},
		},
		{
			name: "NFSExport",
			object: &simplyblockv1alpha2.NFSExport{
				ObjectMeta: metav1.ObjectMeta{Name: "uninstalled", Namespace: "default", Finalizers: []string{"storage.simplyblock.io/test"}},
				Spec:       simplyblockv1alpha2.NFSExportSpec{VolumeRef: "6c8060e8-0000-4000-8000-000000000001:pool:6c8060e8-0000-4000-8000-000000000002", ExportPath: "/var/lib/simplyblock/exports/uninstalled", SizeBytes: 1 << 30},
			},
			changeSpec: func(o client.Object) { o.(*simplyblockv1alpha2.NFSExport).Spec.SizeBytes = 2 << 30 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := c.Create(context.Background(), tc.object); err != nil {
				t.Fatalf("create: %v", err)
			}
			unregister := registerGeneratedWebhooksUntilCleanup(t, c)

			edited := tc.object.DeepCopyObject().(client.Object)
			tc.changeSpec(edited)
			if err := c.Update(context.Background(), edited); err == nil {
				t.Errorf("a spec change was admitted while the operator was not serving, so it never reached the webhook")
			}

			tc.object.SetFinalizers(nil)
			if err := c.Update(context.Background(), tc.object); err != nil {
				t.Errorf("removing the finalizer was refused while the operator was not serving: %v", err)
			}
			unregister()
			_ = c.Delete(context.Background(), tc.object)
		})
	}
}

// I-70: the §4.5 supercluster, created through a real apiserver, reads back
// with every field the schema defaults set, and the validator admits the
// object exactly as read. The validator answers what the apiserver sends after
// defaulting, so a default the supercluster rules refuse would make every
// supercluster unadmittable.
func TestTheExampleSuperclusterReadsBackDefaultedAndIsAdmitted(t *testing.T) {
	c := apiServer(t)
	example := &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "prod-example", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageClusterSpec{
			Supercluster: &simplyblockv1alpha2.SuperclusterSpec{
				Placement: &simplyblockv1alpha2.SuperclusterPlacement{
					Strategy: simplyblockv1alpha2.PlacementMostAvailableCapacity,
				},
			},
			WarningThreshold:  &simplyblockv1alpha2.CapacityThresholdSpec{Capacity: ptrTo(int64(80))},
			CriticalThreshold: &simplyblockv1alpha2.CapacityThresholdSpec{Capacity: ptrTo(int64(90))},
		},
	}
	if err := c.Create(context.Background(), example); err != nil {
		t.Fatalf("create the example supercluster: %v", err)
	}
	t.Cleanup(func() { _ = c.Delete(context.Background(), example) })

	read := &unstructured.Unstructured{}
	read.SetGroupVersionKind(simplyblockv1alpha2.GroupVersion.WithKind("StorageCluster"))
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(example), read); err != nil {
		t.Fatalf("read the example back: %v", err)
	}
	spec, _, _ := unstructured.NestedMap(read.Object, "spec")
	for field := range storageClusterSpecDefaultsForTest(t) {
		if _, set := spec[field]; !set {
			t.Errorf("spec.%s reads back unset, want its schema default", field)
		}
	}

	validator := &StorageClusterValidator{Client: c, Decoder: admission.NewDecoder(scheme.Scheme)}
	encoded, err := read.MarshalJSON()
	if err != nil {
		t.Fatalf("encode the example: %v", err)
	}
	response := validator.Handle(context.Background(), admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create, Namespace: read.GetNamespace(), Name: read.GetName(),
		Object: runtime.RawExtension{Raw: encoded},
	}})
	wantAllowed(t, response, "the example supercluster as the apiserver stored it")
}

func ptrTo[T any](v T) *T { return &v }
