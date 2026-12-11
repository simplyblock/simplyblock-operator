// Validation of the S3 pool rules compiled into the StoragePool CRD schema, run
// against a real apiserver the way stripe_cel_test.go runs the striping rules.
// They repeat what would otherwise fail later and silently: a striped pNFS
// claim is refused by the CSI driver, a bucket's claim never binds under
// WaitForFirstConsumer, and a pool that becomes S3 after its class was written
// keeps a class that provisions block volumes.

package pool

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func TestS3PoolRulesInTheSchema(t *testing.T) {
	if err := simplyblockv1alpha2.AddToScheme(scheme.Scheme); err != nil {
		t.Fatal(err)
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
		BinaryAssetsDirectory: envtestAssets(),
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test apiserver: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })
	apiClient, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	newS3Pool := func(mutate func(*simplyblockv1alpha2.StoragePoolSpec)) *simplyblockv1alpha2.StoragePool {
		spec := simplyblockv1alpha2.StoragePoolSpec{ClusterRef: testCluster, EnableS3: true}
		if mutate != nil {
			mutate(&spec)
		}
		return &simplyblockv1alpha2.StoragePool{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "s3-", Namespace: "default"},
			Spec:       spec,
		}
	}

	t.Run("on create", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mutate func(*simplyblockv1alpha2.StoragePoolSpec)
			denial string
		}{
			{name: "an S3 pool"},
			{name: "an S3 pool with a class block", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{}
			}},
			{name: "an S3 pool binding Immediate", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{VolumeBindingMode: storagev1.VolumeBindingImmediate}
			}},
			{name: "an S3 pool with a width of 1", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{StripeWidth: ptr.To[int32](1)}
			}},
			{name: "a block pool waiting for its first consumer", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.EnableS3 = false
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
					VolumeBindingMode: storagev1.VolumeBindingWaitForFirstConsumer}
			}},

			{name: "an S3 pool waiting for its first consumer", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.StorageClass = &simplyblockv1alpha2.PoolStorageClass{
					VolumeBindingMode: storagev1.VolumeBindingWaitForFirstConsumer}
			}, denial: "an S3 pool's class binds Immediate"},
			{name: "a striped S3 pool", mutate: func(s *simplyblockv1alpha2.StoragePoolSpec) {
				s.VolumeDefaults = &simplyblockv1alpha2.VolumeDefaults{StripeWidth: ptr.To[int32](2)}
			}, denial: "an S3 pool cannot be striped"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				err := apiClient.Create(ctx, newS3Pool(tc.mutate))
				switch {
				case tc.denial != "" && err == nil:
					t.Fatal("expected the apiserver to reject the pool, but it was accepted")
				case tc.denial != "" && !strings.Contains(err.Error(), tc.denial):
					t.Fatalf("rejected for the wrong reason: %v", err)
				case tc.denial == "" && err != nil:
					t.Fatalf("expected the apiserver to accept the pool, got: %v", err)
				}
			})
		}
	})

	t.Run("on update", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			from, to bool
		}{
			{name: "a block pool turned into an S3 pool", from: false, to: true},
			{name: "an S3 pool turned into a block pool", from: true, to: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool := newS3Pool(func(s *simplyblockv1alpha2.StoragePoolSpec) { s.EnableS3 = tc.from })
				if err := apiClient.Create(ctx, pool); err != nil {
					t.Fatalf("creating the pool: %v", err)
				}
				pool.Spec.EnableS3 = tc.to
				err := apiClient.Update(ctx, pool)
				switch {
				case err == nil:
					t.Fatal("expected the apiserver to reject the change, but it was accepted")
				case !strings.Contains(err.Error(), "enableS3 is fixed at creation"):
					t.Fatalf("rejected for the wrong reason: %v", err)
				}
			})
		}
	})
}
