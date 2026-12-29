// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Installs every add-on against a real API server as a user holding the
// generated manager role and nothing else. The fake client of the other tests
// checks neither permissions nor whether a namespaced object names a namespace,
// and an add-on that fails on either one never installs.

package prerequisites

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	operatorNamespace = "simplyblock"
	operatorUser      = "simplyblock-operator"
)

// clientsForOperator starts an API server and returns an administrator's client
// and one restricted to config/rbac/role.yaml.
func clientsForOperator(t *testing.T) (admin, operator client.Client) {
	t.Helper()
	env := &envtest.Environment{BinaryAssetsDirectory: envtestAssets()}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("starting the test API server: %v", err)
	}
	t.Cleanup(func() { _ = env.Stop() })

	if admin, err = client.New(cfg, client.Options{Scheme: clientgoscheme.Scheme}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	create := func(o client.Object) {
		if err := admin.Create(ctx, o); err != nil {
			t.Fatalf("creating %T %s: %v", o, o.GetName(), err)
		}
	}
	create(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: operatorNamespace}})

	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	subjects := []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: operatorUser}}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	for {
		role := &unstructured.Unstructured{}
		if err := dec.Decode(&role.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if len(role.Object) == 0 {
			continue
		}
		ref := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: role.GetKind(), Name: role.GetName()}
		meta := metav1.ObjectMeta{Name: role.GetName()}
		if role.GetKind() == "ClusterRole" {
			create(role)
			create(&rbacv1.ClusterRoleBinding{ObjectMeta: meta, RoleRef: ref, Subjects: subjects})
			continue
		}
		// Kustomize and the chart move the Role to the operator's namespace.
		role.SetNamespace(operatorNamespace)
		create(role)
		meta.Namespace = operatorNamespace
		create(&rbacv1.RoleBinding{ObjectMeta: meta, RoleRef: ref, Subjects: subjects})
	}

	restricted := rest.CopyConfig(cfg)
	restricted.Impersonate = rest.ImpersonationConfig{UserName: operatorUser}
	if operator, err = client.New(restricted, client.Options{Scheme: clientgoscheme.Scheme}); err != nil {
		t.Fatal(err)
	}
	return admin, operator
}

// envtestAssets finds the binaries `make setup-envtest` downloads, for a run
// that sets no KUBEBUILDER_ASSETS.
func envtestAssets() string {
	base := filepath.Join("..", "..", "..", ".bin", "k8s")
	entries, err := os.ReadDir(base)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.IsDir() {
			return filepath.Join(base, e.Name())
		}
	}
	return ""
}

// Regression: 2026-12-24-eks-ebs-driver-install — on EKS without the EBS CSI
// driver, a control plane never installed. The operator may not write a
// DaemonSet in kube-system (since #1201), and the driver's manifest carried
// Helm test objects that name no namespace (since #867).
func TestEveryAddOnInstallsWithTheManagerRole(t *testing.T) {
	ctx := context.Background()
	admin, operator := clientsForOperator(t)
	opts := InstallOptions{Namespace: operatorNamespace}
	for _, p := range All() {
		t.Run(p.Name, func(t *testing.T) {
			if err := p.Install(ctx, operator, opts); err != nil {
				t.Fatal(err)
			}
			// A second pass is what an upgrade does: it patches what exists.
			if err := p.Install(ctx, operator, opts); err != nil {
				t.Fatalf("installing again: %v", err)
			}
			objs, err := p.objects(opts)
			if err != nil {
				t.Fatal(err)
			}
			for _, o := range objs {
				got := &unstructured.Unstructured{}
				got.SetGroupVersionKind(o.GroupVersionKind())
				if err := admin.Get(ctx, client.ObjectKeyFromObject(o), got); err != nil {
					t.Errorf("%s %s was not written: %v", o.GetKind(), o.GetName(), err)
				}
			}
		})
	}
}

// Regression: 2026-12-24-eks-ebs-driver-install — a manifest rendered from a
// Helm chart kept the chart's test hooks, which Helm runs on `helm test` and
// the operator would apply as part of the add-on.
func TestNoManifestCarriesAHelmTestHook(t *testing.T) {
	for _, p := range All() {
		objs, err := p.Objects()
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range objs {
			if hook := o.GetAnnotations()["helm.sh/hook"]; hook != "" {
				t.Errorf("%s: %s %s is a Helm %s hook", p.Name, o.GetKind(), o.GetName(), hook)
			}
		}
	}
}
