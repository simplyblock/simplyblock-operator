// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Alertmanager beside the control plane's Prometheus: it receives every
// alert the install's rules fire, groups and deduplicates them, and delivers
// them to the receivers the administrator configures.

package controlplane

import (
	"os"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func alertmanagerOf(t *testing.T, cp *simplyblockv1alpha2.ControlPlane) *unstructured.Unstructured {
	t.Helper()
	return findUnstructured(t, managementAPIObjects(cp), "Alertmanager", alertmanagerName)
}

func TestTheInstallRunsAnAlertmanagerBesidePrometheus(t *testing.T) {
	am := alertmanagerOf(t, localControlPlane())
	if am.GroupVersionKind() != alertmanagerGVK {
		t.Fatalf("kind %v", am.GroupVersionKind())
	}
	if am.GetNamespace() != testNamespace {
		t.Errorf("namespace %q, want %q", am.GetNamespace(), testNamespace)
	}
	if v, _, _ := unstructured.NestedString(am.Object, "spec", "version"); v != alertmanagerVersion {
		t.Errorf("version %q, want %q", v, alertmanagerVersion)
	}
	if img, _, _ := unstructured.NestedString(am.Object, "spec", "image"); img != alertmanagerImage {
		t.Errorf("image %q, want %q", img, alertmanagerImage)
	}
}

// Two replicas gossip silences and the notification log to each other, so one
// can restart, or its host fail, without an alert sent twice or a silence lost.
func TestTheAlertmanagerRunsAReplicaPerHost(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.Replicas = ptr.To(int32(1))
	am := alertmanagerOf(t, cp)
	if got, _, _ := unstructured.NestedInt64(am.Object, "spec", "replicas"); got != 2 {
		t.Errorf("replicas = %d, want 2", got)
	}
	terms, _, _ := unstructured.NestedSlice(am.Object,
		"spec", "affinity", "podAntiAffinity", "requiredDuringSchedulingIgnoredDuringExecution")
	if len(terms) != 1 || terms[0].(map[string]any)["topologyKey"] != corev1.LabelHostname {
		t.Errorf("replicas are not required on different hosts: %v", terms)
	}
	pdb := findTyped[*policyv1.PodDisruptionBudget](t, managementAPIObjects(cp), ComponentAlertmanager)
	if pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.IntValue() != 1 {
		t.Errorf("disruption budget %+v, want one replica at a time", pdb.Spec)
	}
	if pdb.Spec.Selector.MatchLabels[appLabel] != ComponentAlertmanager {
		t.Errorf("disruption budget selects %v", pdb.Spec.Selector.MatchLabels)
	}
}

func TestTheAlertmanagerRunsWhereTheControlPlaneRuns(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.NodeSelector = map[string]string{"role": "control"}
	cp.Spec.Source.Local.Tolerations = []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}
	am := alertmanagerOf(t, cp)
	if sel, _, _ := unstructured.NestedStringMap(am.Object, "spec", "nodeSelector"); sel["role"] != "control" {
		t.Errorf("nodeSelector %v", sel)
	}
	if tol, _, _ := unstructured.NestedSlice(am.Object, "spec", "tolerations"); len(tol) != 1 {
		t.Errorf("tolerations %v", tol)
	}
	labels, _, _ := unstructured.NestedStringMap(am.Object, "spec", "podMetadata", "labels")
	if labels[appLabel] != ComponentAlertmanager {
		t.Errorf("pod labels %v, want %s=%s", labels, appLabel, ComponentAlertmanager)
	}
}

// Prometheus sends its alerts to the Alertmanager's Service, which selects
// the Alertmanager's pods on the port they serve.
func TestPrometheusSendsItsAlertsToTheAlertmanager(t *testing.T) {
	objects := managementAPIObjects(localControlPlane())
	prom := findUnstructured(t, objects, "Prometheus", prometheusName)
	targets, _, _ := unstructured.NestedSlice(prom.Object, "spec", "alerting", "alertmanagers")
	if len(targets) != 1 {
		t.Fatalf("alerting targets %v, want the one Alertmanager", targets)
	}
	target := targets[0].(map[string]any)
	if target["name"] != ComponentAlertmanager || target["namespace"] != testNamespace || target["port"] != "web" {
		t.Errorf("Prometheus sends to %v, want Service %s/%s port web", target, testNamespace, ComponentAlertmanager)
	}

	svc := findTyped[*corev1.Service](t, objects, ComponentAlertmanager)
	if svc.Spec.Selector[appLabel] != ComponentAlertmanager {
		t.Errorf("Service selects %v", svc.Spec.Selector)
	}
	if len(svc.Spec.Ports) != 1 || svc.Spec.Ports[0].Name != "web" || svc.Spec.Ports[0].Port != 9093 {
		t.Errorf("Service ports %+v, want web 9093", svc.Spec.Ports)
	}
}

// alertmanagerConfig is the default configuration the install writes.
type alertmanagerConfig struct {
	Route struct {
		Receiver       string   `json:"receiver"`
		GroupBy        []string `json:"group_by"`
		GroupWait      string   `json:"group_wait"`
		GroupInterval  string   `json:"group_interval"`
		RepeatInterval string   `json:"repeat_interval"`
	} `json:"route"`
	Receivers []struct {
		Name string `json:"name"`
	} `json:"receivers"`
	InhibitRules []struct {
		SourceMatchers []string `json:"source_matchers"`
		TargetMatchers []string `json:"target_matchers"`
		Equal          []string `json:"equal"`
	} `json:"inhibit_rules"`
}

func defaultAlertmanagerConfig(t *testing.T) alertmanagerConfig {
	t.Helper()
	secret := findTyped[*corev1.Secret](t, managementAPIObjects(localControlPlane()), alertmanagerConfigSecret)
	raw, ok := secret.StringData[alertmanagerConfigKey]
	if !ok {
		t.Fatalf("the Secret has no %s", alertmanagerConfigKey)
	}
	var cfg alertmanagerConfig
	if err := yaml.UnmarshalStrict([]byte(raw), &cfg); err != nil {
		t.Fatalf("the default configuration does not parse: %v\n%s", err, raw)
	}
	return cfg
}

// Without a configuration of its own, the Alertmanager runs one that delivers
// nowhere: the alerts show, grouped, in its UI and API, and a receiver is one
// AlertmanagerConfig away.
func TestTheDefaultConfigurationDeliversNowhere(t *testing.T) {
	am := alertmanagerOf(t, localControlPlane())
	if name, _, _ := unstructured.NestedString(am.Object, "spec", "configSecret"); name != alertmanagerConfigSecret {
		t.Errorf("configSecret %q, want the default %s", name, alertmanagerConfigSecret)
	}
	cfg := defaultAlertmanagerConfig(t)
	if cfg.Route.Receiver != nullReceiver {
		t.Errorf("route receiver %q, want %q", cfg.Route.Receiver, nullReceiver)
	}
	if len(cfg.Receivers) != 1 || cfg.Receivers[0].Name != nullReceiver {
		t.Errorf("receivers %+v, want only %q", cfg.Receivers, nullReceiver)
	}
	for _, label := range []string{"alertname", "cluster"} {
		if !slices.Contains(cfg.Route.GroupBy, label) {
			t.Errorf("alerts are not grouped by %s: %v", label, cfg.Route.GroupBy)
		}
	}
}

// An inhibition names alerts by name, so a renamed alert would silently stop
// inhibiting. Each name it matches is an alert the install ships.
func TestEveryInhibitionNamesAnAlertTheInstallShips(t *testing.T) {
	shipped := map[string]bool{}
	for _, o := range managementAPIObjects(localControlPlane()) {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GetKind() == prometheusRuleGVK.Kind {
			for name := range rulesOf(t, u) {
				shipped[name] = true
			}
		}
	}
	cfg := defaultAlertmanagerConfig(t)
	if len(cfg.InhibitRules) == 0 {
		t.Fatal("the default configuration inhibits nothing")
	}
	for _, rule := range cfg.InhibitRules {
		if len(rule.Equal) == 0 {
			t.Errorf("an inhibition with no equal labels mutes its targets everywhere: %+v", rule)
		}
		for _, m := range append(slices.Clone(rule.SourceMatchers), rule.TargetMatchers...) {
			for _, name := range alertNamesIn(m) {
				if !shipped[name] {
					t.Errorf("inhibition matcher %q names %s, which no rule ships", m, name)
				}
			}
		}
	}
}

// alertNamesIn is the alert names an alertname matcher names, which is every
// name in alertname="A" or alertname=~"A|B".
func alertNamesIn(matcher string) []string {
	rest, ok := strings.CutPrefix(matcher, "alertname")
	if !ok {
		return nil
	}
	rest = strings.TrimLeft(rest, "=~")
	return strings.Split(strings.Trim(rest, `"`), "|")
}

// A configuration Secret of the administrator's own replaces the default one.
func TestAConfigurationSecretReplacesTheDefault(t *testing.T) {
	cp := localControlPlane()
	cp.Spec.Source.Local.Alerting = &simplyblockv1alpha2.ControlPlaneAlerting{
		ConfigSecretRef: &corev1.LocalObjectReference{Name: "my-alertmanager"},
	}
	am := alertmanagerOf(t, cp)
	if name, _, _ := unstructured.NestedString(am.Object, "spec", "configSecret"); name != "my-alertmanager" {
		t.Errorf("configSecret %q, want my-alertmanager", name)
	}
	if findObject(managementAPIObjects(cp), alertmanagerConfigSecret) != nil {
		t.Error("the default configuration is written although the administrator's replaces it")
	}
}

// A receiver is added with an AlertmanagerConfig in the namespace. The
// install's alerts are aggregated over the namespace label in places, so the
// Alertmanager must not narrow such a route to alerts from its own namespace.
func TestAnAlertmanagerConfigAddsAReceiverForEveryAlert(t *testing.T) {
	am := alertmanagerOf(t, localControlPlane())
	sel, _, _ := unstructured.NestedStringMap(am.Object, "spec", "alertmanagerConfigSelector", "matchLabels")
	if sel[alertmanagerConfigLabel] != alertmanagerName {
		t.Errorf("selects AlertmanagerConfigs by %v, want %s=%s", sel, alertmanagerConfigLabel, alertmanagerName)
	}
	if s, _, _ := unstructured.NestedString(am.Object, "spec", "alertmanagerConfigMatcherStrategy", "type"); s != "None" {
		t.Errorf("matcher strategy %q, want None", s)
	}
}

func TestTheAlertmanagerImageIsListedForMirroring(t *testing.T) {
	raw, err := os.ReadFile("../../prerequisites/related-images.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(alertmanagerImage, "@sha256:") {
		t.Errorf("%s is not pinned by digest", alertmanagerImage)
	}
	if !strings.Contains(string(raw), alertmanagerImage) {
		t.Errorf("%s is missing from related-images.yaml", alertmanagerImage)
	}
	if !strings.Contains(alertmanagerImage, ":"+alertmanagerVersion+"@") {
		t.Errorf("%s is not version %s", alertmanagerImage, alertmanagerVersion)
	}
}

func TestTheAlertmanagerFollowsTheMirrorRegistry(t *testing.T) {
	SetImageMirrorRegistry("mirror.example:5000")
	t.Cleanup(func() { SetImageMirrorRegistry("") })
	am := alertmanagerOf(t, localControlPlane())
	if img, _, _ := unstructured.NestedString(am.Object, "spec", "image"); !strings.HasPrefix(img, "mirror.example:5000/simplyblock-io/") {
		t.Errorf("image %q does not follow the mirror", img)
	}
}

func TestTheAlertmanagerIsANonEssentialComponent(t *testing.T) {
	for _, comp := range componentTable {
		if comp.name == ComponentAlertmanager {
			if comp.essential || comp.kind != kindStatefulSet || comp.objectName() != alertmanagerStatefulSet {
				t.Errorf("Alertmanager is %+v, want a non-essential StatefulSet %s", comp, alertmanagerStatefulSet)
			}
			return
		}
	}
	t.Error("the Alertmanager is not in the component table")
}

// On OpenShift the platform runs a prometheus-operator of its own; the
// Alertmanager, like the Prometheus, names the one the operator installs.
func TestOnOpenShiftTheAlertmanagerNamesTheInstalledOperator(t *testing.T) {
	cp := localControlPlane()
	objects := openShiftPrometheus(cp, managementAPIObjects(cp))
	am := findUnstructured(t, objects, "Alertmanager", alertmanagerName)
	if am.GetAnnotations()[prometheusControllerIDAnnotation] == "" {
		t.Error("the Alertmanager names no prometheus-operator, so the platform's may take it")
	}
}

// Regression (cluster_81, 2026-12-16): a storage node shut down fired
// SimplyblockStorageNodeOffline, and ten minutes later one
// SimplyblockStorageDeviceDegraded per device of that node, which only repeat
// that the node is down.
func TestANodeThatIsDownMutesItsDevicesAlerts(t *testing.T) {
	for _, source := range []string{"SimplyblockStorageNodeOffline", "SimplyblockStorageNodeFailed"} {
		muted := false
		for _, in := range inhibitions {
			if slices.Contains(in.sources, source) && slices.Contains(in.targets, "SimplyblockStorageDeviceDegraded") &&
				slices.Equal(in.equal, []string{"cluster", "node"}) {
				muted = true
			}
		}
		if !muted {
			t.Errorf("%s does not mute SimplyblockStorageDeviceDegraded on the same node", source)
		}
	}
}
