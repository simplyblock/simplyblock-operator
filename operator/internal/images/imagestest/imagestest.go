// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package imagestest builds an images.Resolver over the repository's base
// file for the tests of the packages that deploy images, so they resolve
// exactly what the operator ships. It is imported by tests only.
package imagestest

import (
	"context"
	"path/filepath"
	"runtime"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/simplyblock/atlas/inventory"

	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// OperatorImage is the operator image a test resolver takes the images this
// repository builds from, unless the test names another.
const OperatorImage = "quay.io/simplyblock-io/simplyblock-operator:v26.4.0"

// BaseFile is the path of images.yaml at the repository root.
func BaseFile() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "images.yaml")
}

// NothingServed is a NewestFunc for a cluster that serves no version of any
// group an entry names.
func NothingServed(context.Context, string, ...string) (string, error) { return "", nil }

// EveryResourceServed is a ServedFunc for a cluster that serves every resource
// of each version it serves, so the version Newest answers decides alone.
func EveryResourceServed(context.Context, schema.GroupVersionResource) (bool, error) {
	return true, nil
}

// Resolver returns a resolver over the base file on Vanilla, Upstream,
// serving nothing, with OperatorImage, after edit adjusts the configuration.
func Resolver(t testing.TB, edit ...func(*images.Config)) *images.Resolver {
	t.Helper()
	r, err := newResolver(edit...)
	if err != nil {
		t.Fatalf("build the image resolver: %v", err)
	}
	return r
}

// MustResolver is Resolver for a TestMain, which has no testing.TB. It panics
// on an error, which only a broken base file causes.
func MustResolver(edit ...func(*images.Config)) *images.Resolver {
	r, err := newResolver(edit...)
	if err != nil {
		panic(err)
	}
	return r
}

func newResolver(edit ...func(*images.Config)) (*images.Resolver, error) {
	cfg := images.Config{
		ListPath:      BaseFile(),
		Distribution:  inventory.DistributionVanilla,
		OperatorImage: OperatorImage,
		Newest:        NothingServed,
		Served:        EveryResourceServed,
	}
	for _, e := range edit {
		e(&cfg)
	}
	return images.NewResolver(cfg)
}
