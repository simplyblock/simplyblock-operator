// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether a StoragePool may state ext4. The driver no longer creates it, so a
// new pool is refused. A pool that already states it has to stay updatable, or
// the operator could not write its finalizers and annotations anymore.

package bases

import (
	"context"
	"strings"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func poolWithFilesystem(filesystem string) *simplyblockv1alpha2.StoragePool {
	return &simplyblockv1alpha2.StoragePool{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "pool-", Namespace: "default"},
		Spec: simplyblockv1alpha2.StoragePoolSpec{
			ClusterRef:     "cluster-1",
			VolumeDefaults: &simplyblockv1alpha2.VolumeDefaults{Filesystem: filesystem},
		},
	}
}

// eventually retries f, because an API server applies a changed CRD a moment
// after it accepts it.
func eventually(t *testing.T, what string, f func() error) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if err = f(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}

func TestStoragePoolRefusesExt4OnlyWhenItIsNew(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{simplyblockv1alpha2.AddToScheme, apiextensionsv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	// An API server of its own: the test changes the CRD the others share.
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{"storage.simplyblock.io_storagepools.yaml"},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: envtestAssets(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test API server: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	// setRule installs the CRD with or without the rule, the latter being the
	// CRD of a release that still created ext4.
	var rules apiextensionsv1.ValidationRules
	setRule := func(on bool) {
		eventually(t, "update the CRD", func() error {
			crd := &apiextensionsv1.CustomResourceDefinition{}
			if err := c.Get(ctx, client.ObjectKey{Name: "storagepools.storage.simplyblock.io"}, crd); err != nil {
				return err
			}
			for i := range crd.Spec.Versions {
				defaults := crd.Spec.Versions[i].Schema.OpenAPIV3Schema.Properties["spec"].Properties["volumeDefaults"]
				filesystem := defaults.Properties["filesystem"]
				if on {
					filesystem.XValidations = rules
				} else {
					rules, filesystem.XValidations = filesystem.XValidations, nil
				}
				defaults.Properties["filesystem"] = filesystem
			}
			return c.Update(ctx, crd)
		})
	}

	if err := c.Create(ctx, poolWithFilesystem("xfs")); err != nil {
		t.Fatalf("create an xfs pool: %v", err)
	}
	err = c.Create(ctx, poolWithFilesystem("ext4"))
	if err == nil || !strings.Contains(err.Error(), "ext4 is no longer supported") {
		t.Fatalf("create an ext4 pool: %v, want it refused", err)
	}

	setRule(false)
	existing := &simplyblockv1alpha2.StoragePool{}
	eventually(t, "create an ext4 pool under the earlier CRD", func() error {
		existing = poolWithFilesystem("ext4")
		return c.Create(ctx, existing)
	})
	setRule(true)
	eventually(t, "wait for the rule", func() error {
		err := c.Create(ctx, poolWithFilesystem("ext4"), client.DryRunAll)
		if err != nil && strings.Contains(err.Error(), "ext4 is no longer supported") {
			return nil
		}
		return context.DeadlineExceeded
	})

	existing.Labels = map[string]string{"touched": "true"}
	existing.Finalizers = []string{"storage.simplyblock.io/test"}
	if err := c.Update(ctx, existing); err != nil {
		t.Errorf("update an existing ext4 pool: %v", err)
	}
}
