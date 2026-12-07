// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What this package's envtest-backed tests need to find a real apiserver, and
// nothing else.
//
// Some of the tests here cannot run against a fake client: the CRD's CEL rules
// are evaluated by the apiserver, and structural defaulting only happens there
// too. That second half is the reason this suite exists at all — a field a fake
// client reports as false may be a field the apiserver never stored, and the
// difference is invisible until a CEL rule tries to read it.
//
// Everything else in this package is driven with a fake client, which is where
// the reconciler's stepwise behavior is provable and where the bulk of the
// coverage is.
//
// One apiserver serves all of them. It is started on the first test that asks
// for one and stopped when the package's tests finish, rather than started per
// test: envtest costs several seconds to come up, and four of them in one
// package is most of the package's runtime for no extra coverage.

package deployment

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

var (
	sharedEnvOnce   sync.Once
	sharedEnv       *envtest.Environment
	sharedEnvClient client.Client
	sharedEnvErr    error
)

// TestMain stops the shared apiserver once, after every test that used it.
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
// Only v1alpha2 is exercised through it. The CRDs carry a conversion webhook
// that envtest does not run, so a read at any other version would fail on an
// unreachable webhook rather than on anything the test is about — and v1alpha2
// is the storage version, which is what makes reading it need no conversion at
// all.
func apiServer(t *testing.T) client.Client {
	t.Helper()
	sharedEnvOnce.Do(func() {
		if err := simplyblockv1alpha2.AddToScheme(scheme.Scheme); err != nil {
			sharedEnvErr = err
			return
		}
		sharedEnv = &envtest.Environment{
			CRDDirectoryPaths: []string{
				filepath.Join("..", "..", "..", "config", "crd", "bases"),
			},
			ErrorIfCRDPathMissing: true,
			BinaryAssetsDirectory: getFirstFoundEnvTestBinaryDir(),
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

// getFirstFoundEnvTestBinaryDir locates the envtest asset binaries.
//
// controller-runtime normally passes them through KUBEBUILDER_ASSETS, which the
// Makefile sets. This is what makes the same test runnable straight from an
// editor, and it reads the shared repository-root .bin that
// `make setup-envtest` populates.
func getFirstFoundEnvTestBinaryDir() string {
	basePath := filepath.Join("..", "..", "..", "..", ".bin", "k8s")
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
