// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The coordinator count in the ControlPlane the chart hands this reconciler,
// rendered the way `helm upgrade` renders it: against a cluster, so the
// template's lookups answer.
//
// The reconciler applies the rendered ControlPlane with ForceOwnership whenever
// it changes, which is every chart version, so whatever count the chart renders
// on an upgrade is the count the control plane is scaled to. A count changed on
// the ControlPlane itself has to survive that unless the release changed the
// chart's own redundancyMode: otherwise a seed installed at one coordinator and
// grown to three is shrunk back to one by the next upgrade.

package bootstrap

import (
	"os"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"
)

const chartPath = "../../../../helm-charts/charts/simplyblock-operator"

// clusterClients answers the chart's lookups from a fake cluster. Every lookup
// the chart makes is by name, so a kind the fake does not hold answers
// NotFound, which lookup renders as nothing.
type clusterClients struct{ client dynamic.Interface }

func (c clusterClients) GetClientFor(apiVersion, kind string) (dynamic.NamespaceableResourceInterface, bool, error) {
	gv, err := schema.ParseGroupVersion(apiVersion)
	if err != nil {
		return nil, false, err
	}
	return c.client.Resource(gv.WithResource(strings.ToLower(kind) + "s")), true, nil
}

// liveControlPlane is the ControlPlane as it runs, at a coordinator count.
func liveControlPlane(replicas int64) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("storage.simplyblock.io/v1alpha2")
	obj.SetKind("ControlPlane")
	obj.SetName("simplyblock")
	obj.SetNamespace(ns)
	_ = unstructured.SetNestedField(obj.Object, replicas, "spec", "source", "local", "foundationDB", "replicas")
	return obj
}

// previousRender is the bootstrap ConfigMap the previous release left, holding
// the ControlPlane that release's chart rendered at a coordinator count.
func previousRender(replicas string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("ConfigMap")
	obj.SetName("simplyblock-bootstrap-objects")
	obj.SetNamespace(ns)
	_ = unstructured.SetNestedStringMap(obj.Object, map[string]string{
		"controlplane.yaml": "# rendered by the previous release\n" +
			"apiVersion: storage.simplyblock.io/v1alpha2\nkind: ControlPlane\n" +
			"metadata:\n  name: simplyblock\n" +
			"spec:\n  source:\n    local:\n      foundationDB:\n        replicas: " + replicas + "\n",
	}, "data")
	return obj
}

// renderedReplicas renders the chart with redundancyMode set, as an install or
// an upgrade against the given cluster, and returns the coordinator count of
// the ControlPlane in the bootstrap ConfigMap.
func renderedReplicas(t *testing.T, mode string, upgrade bool, cluster ...runtime.Object) int64 {
	t.Helper()
	if _, err := os.Stat(chartPath); err != nil {
		t.Skipf("the chart is not beside this checkout: %v", err)
	}
	chart, err := loader.Load(chartPath)
	if err != nil {
		t.Fatalf("load the chart: %v", err)
	}
	// TLS is on by default and the chart refuses a cluster that does not
	// serve cert-manager's API, as the CI render states with --api-versions.
	caps := chartutil.DefaultCapabilities.Copy()
	caps.APIVersions = append(caps.APIVersions, "cert-manager.io/v1")
	values, err := chartutil.ToRenderValues(chart, map[string]any{
		"controlplane": map[string]any{"foundationdb": map[string]any{"redundancyMode": mode}},
	}, chartutil.ReleaseOptions{
		Name: "simplyblock-operator", Namespace: ns, Revision: 2, IsInstall: !upgrade, IsUpgrade: upgrade,
	}, caps)
	if err != nil {
		t.Fatalf("render values: %v", err)
	}
	out, err := engine.RenderWithClientProvider(chart, values,
		clusterClients{dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), cluster...)})
	if err != nil {
		t.Fatalf("render the chart: %v", err)
	}

	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal([]byte(out["simplyblock-operator/templates/bootstrap-objects.yaml"]), &cm); err != nil {
		t.Fatalf("parse the bootstrap ConfigMap: %v", err)
	}
	var cp map[string]any
	if err := yaml.Unmarshal([]byte(cm.Data["controlplane.yaml"]), &cp); err != nil {
		t.Fatalf("parse the rendered ControlPlane: %v", err)
	}
	replicas, found, err := unstructured.NestedFieldNoCopy(cp, "spec", "source", "local", "foundationDB", "replicas")
	if err != nil || !found {
		t.Fatalf("the rendered ControlPlane carries no foundationDB.replicas (found %v, err %v):\n%s",
			found, err, cm.Data["controlplane.yaml"])
	}
	switch n := replicas.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	default:
		t.Fatalf("foundationDB.replicas is a %T: %v", replicas, replicas)
		return 0
	}
}

// A seed installed with redundancyMode single and grown to three on the
// ControlPlane keeps three through an upgrade that leaves redundancyMode as it
// was: rendering one would hand the FoundationDB operator a 3 to 1 shrink
// nobody asked for.
func TestAnUpgradeKeepsACountChangedOnTheControlPlane(t *testing.T) {
	got := renderedReplicas(t, "single", true, liveControlPlane(3), previousRender("1"))
	if got != 3 {
		t.Errorf("the upgrade rendered %d coordinators, want the 3 the live ControlPlane was grown to", got)
	}
}

// An upgrade from a release whose render is not on record keeps the live count
// too: without it the chart cannot tell a changed redundancyMode from one left
// alone, and keeping the count is the choice that scales nothing.
func TestAnUpgradeWithoutAPreviousRenderKeepsTheLiveCount(t *testing.T) {
	got := renderedReplicas(t, "single", true, liveControlPlane(3))
	if got != 3 {
		t.Errorf("the upgrade rendered %d coordinators, want the live 3 kept", got)
	}
}

// A release that changes redundancyMode asks for the count it stands for: the
// chart's value moved, and that is the change the upgrade is for.
func TestAnUpgradeThatChangesRedundancyModeRendersItsCount(t *testing.T) {
	got := renderedReplicas(t, "triple", true, liveControlPlane(3), previousRender("3"))
	if got != 5 {
		t.Errorf("the upgrade to triple rendered %d coordinators, want 5", got)
	}
}

// An install renders the count redundancyMode stands for: there is nothing
// live to keep.
func TestAnInstallRendersTheCountOfRedundancyMode(t *testing.T) {
	for mode, want := range map[string]int64{"single": 1, "double": 3, "triple": 5} {
		if got := renderedReplicas(t, mode, false); got != want {
			t.Errorf("redundancyMode %s rendered %d coordinators on install, want %d", mode, got, want)
		}
	}
}
