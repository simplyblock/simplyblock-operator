// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the manager-wide reconcile concurrency: a controller that sets no
// MaxConcurrentReconciles of its own runs the manager's default number of
// workers, the flag overrides that default, and a controller that pins its own
// value keeps it.

package main

import (
	"context"
	"flag"
	"testing"

	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/simplyblock-operator/internal/controllers/testsupport"
)

// controllerConfigFromArgs parses args the way main does and returns the
// config.Controller the manager is built with.
func controllerConfigFromArgs(t *testing.T, args ...string) config.Controller {
	t.Helper()
	fs := flag.NewFlagSet("operator", flag.ContinueOnError)
	n := bindConcurrencyFlag(fs)
	if err := fs.Parse(args); err != nil {
		t.Fatalf("parse %v: %v", args, err)
	}
	cfg, err := controllerDefaults(*n)
	if err != nil {
		t.Fatalf("controllerDefaults(%d): %v", *n, err)
	}
	return cfg
}

// workersOf builds a ConfigMap controller named name, with opts as its own
// options, under a manager carrying cfg, and returns how many workers it got.
func workersOf(t *testing.T, cfg config.Controller, name string, opts controller.Options) int {
	t.Helper()
	workers := testsupport.Workers(t, scheme, cfg, func(mgr ctrl.Manager) error {
		return ctrl.NewControllerManagedBy(mgr).
			For(&corev1.ConfigMap{}).
			Named(name).
			WithOptions(opts).
			Complete(reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
				return reconcile.Result{}, nil
			}))
	})
	return workers[name]
}

func TestAControllerThatSetsNoConcurrencyRunsTheManagerDefault(t *testing.T) {
	cfg := controllerConfigFromArgs(t)

	if got := workersOf(t, cfg, "concurrency-default", controller.Options{}); got != defaultMaxConcurrentReconciles {
		t.Errorf("workers = %d, want the manager default %d", got, defaultMaxConcurrentReconciles)
	}
	if defaultMaxConcurrentReconciles <= 1 {
		t.Errorf("default = %d, want more than one worker", defaultMaxConcurrentReconciles)
	}
}

func TestTheFlagOverridesTheManagerDefault(t *testing.T) {
	cfg := controllerConfigFromArgs(t, "--max-concurrent-reconciles=9")

	if got := workersOf(t, cfg, "concurrency-flag", controller.Options{}); got != 9 {
		t.Errorf("workers = %d, want 9 from the flag", got)
	}
}

func TestAControllerThatPinsItsConcurrencyKeepsIt(t *testing.T) {
	cfg := controllerConfigFromArgs(t, "--max-concurrent-reconciles=9")

	if got := workersOf(t, cfg, "concurrency-pinned", controller.Options{MaxConcurrentReconciles: 1}); got != 1 {
		t.Errorf("workers = %d, want the controller's own 1", got)
	}
}

func TestANonPositiveConcurrencyIsRefused(t *testing.T) {
	for _, n := range []int{0, -1} {
		if _, err := controllerDefaults(n); err == nil {
			t.Errorf("controllerDefaults(%d) = nil error, want a refusal", n)
		}
	}
}
