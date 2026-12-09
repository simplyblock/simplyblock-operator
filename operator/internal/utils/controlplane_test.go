// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which ControlPlane FindControlPlane returns from a namespace.

package utils

import (
	"context"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func aControlPlane(name string, age time.Duration, installed bool) *simplyblockv1alpha2.ControlPlane {
	cp := &simplyblockv1alpha2.ControlPlane{ObjectMeta: metav1.ObjectMeta{
		Name: name, Namespace: "simplyblock", CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
	}}
	if installed {
		cp.Finalizers = []string{ControlPlaneFinalizer}
	}
	return cp
}

func findIn(t *testing.T, objects ...client.Object) (*simplyblockv1alpha2.ControlPlane, error) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	return FindControlPlane(context.Background(), c, "simplyblock")
}

func TestFindControlPlane(t *testing.T) {
	for name, tc := range map[string]struct {
		objects []client.Object
		want    string
	}{
		"the only one":            {[]client.Object{aControlPlane("production", time.Hour, false)}, "production"},
		"the oldest of several":   {[]client.Object{aControlPlane("a", time.Minute, false), aControlPlane("b", time.Hour, false)}, "b"},
		"the name breaks a tie":   {[]client.Object{aControlPlane("b", time.Hour, false), aControlPlane("a", time.Hour, false)}, "a"},
		"the installed one first": {[]client.Object{aControlPlane("leftover", 24 * time.Hour, false), aControlPlane("simplyblock", time.Hour, true)}, "simplyblock"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := findIn(t, tc.objects...)
			if err != nil || got.Name != tc.want {
				t.Errorf("found %v, %v; want %s", got, err, tc.want)
			}
		})
	}
}

func TestFindControlPlaneWithNoneIsNotFound(t *testing.T) {
	if _, err := findIn(t); !apierrors.IsNotFound(err) {
		t.Errorf("err = %v, want NotFound", err)
	}
}
