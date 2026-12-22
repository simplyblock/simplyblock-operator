// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Alertmanager beside the control plane's Prometheus. Prometheus evaluates
// the install's rules (prometheus_rules.go, prometheus_state_rules.go,
// prometheus_reconcile_rules.go) and sends what fires here. The Alertmanager
// groups and deduplicates the alerts, applies silences and inhibitions, and
// delivers them to receivers.
//
// It runs through the same prometheus-operator as Prometheus, so it is applied
// and gated with it: where the cluster serves no Alertmanager kind, the install
// leaves it out (prometheusGated), and on OpenShift it names the
// prometheus-operator the operator installs (openShiftPrometheus).
//
// Receivers are the administrator's (ControlPlaneAlerting).
// spec.source.local.alerting.receivers names channels, which the operator
// writes as AlertmanagerConfigs (alertmanager_receivers.go).
// spec.source.local.alerting.configSecretRef replaces the whole configuration.
// Without it, the operator writes a default that delivers nowhere. Either way
// the prometheus-operator merges in every AlertmanagerConfig in the namespace
// labelled storage.simplyblock.io/alertmanager=simplyblock, the receivers' and
// any the administrator writes.

package controlplane

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

var alertmanagerGVK = schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: "Alertmanager"}

const (
	// alertmanagerImage is upstream's, mirrored to simplyblock's registry with
	// `skopeo copy --all`, which keeps the upstream digest it is pinned by.
	alertmanagerImage   = "quay.io/simplyblock-io/alertmanager:v0.28.1@sha256:27c475db5fb156cab31d5c18a4251ac7ed567746a2483ff264516437a39b15ba"
	alertmanagerVersion = "v0.28.1"

	// alertmanagerName is the Alertmanager resource. The prometheus-operator
	// derives its StatefulSet's name from it.
	alertmanagerName        = "simplyblock"
	alertmanagerStatefulSet = "alertmanager-" + alertmanagerName
	alertmanagerPort        = 9093

	// alertmanagerConfigSecret holds the default configuration, under
	// alertmanagerConfigKey, the key the prometheus-operator reads.
	alertmanagerConfigSecret = "simplyblock-alertmanager-config"
	alertmanagerConfigKey    = "alertmanager.yaml"

	// alertmanagerConfigLabel selects the AlertmanagerConfigs merged into the
	// default configuration.
	alertmanagerConfigLabel = "storage.simplyblock.io/alertmanager"

	// nullReceiver delivers nowhere. An alert routed to it still shows in the
	// Alertmanager's UI and API, and can be silenced there.
	nullReceiver = "null"
)

// inhibition mutes the target alerts while a source alert fires with the same
// values for every equal label: the cause is alerted on, its symptoms are not.
type inhibition struct {
	sources, targets []string
	equal            []string
	// targetKinds narrows the targets to the alerts of the control plane's
	// feed with one of these kinds (alert_feed.go). Empty means every alert
	// of targets.
	targetKinds []string
}

// inhibitions are the symptoms the default configuration mutes. Each names
// alerts the install ships, which TestEveryInhibitionNamesAnAlertTheInstallShips
// holds it to.
var inhibitions = []inhibition{
	// A failing device by SMART is past a warning.
	{
		sources: []string{"SimplyblockStorageDeviceSMARTFailing"},
		targets: []string{"SimplyblockStorageDeviceSMARTWarning"},
		equal:   []string{"cluster", "node", "device"},
	},
	// A failed device is past degraded, slow or failing.
	{
		sources: []string{"SimplyblockStorageDeviceFailed"},
		targets: []string{"SimplyblockStorageDeviceDegraded", "SimplyblockStorageDeviceSlow",
			"SimplyblockStorageDeviceSMARTFailing", "SimplyblockStorageDeviceSMARTWarning"},
		equal: []string{"cluster", "node", "device"},
	},
	// A node that is down is past degraded, and its networks and devices with
	// it: its devices read Degraded or Unknown for as long as it is down.
	{
		sources: []string{"SimplyblockStorageNodeFailed", "SimplyblockStorageNodeOffline"},
		targets: []string{"SimplyblockStorageNodeDegraded", "SimplyblockStorageNodeNetworkDetached",
			"SimplyblockStorageNodeHostUnreachable", "SimplyblockStorageDeviceDegraded"},
		equal: []string{"cluster", "node"},
	},
	// A cluster that serves no I/O, or no writes, is past degraded. These
	// read the management API, whose cluster label is the cluster's id.
	{
		sources: []string{"SimplyblockStorageClusterSuspended", "SimplyblockStorageClusterReadOnly"},
		targets: []string{"SimplyblockStorageClusterDegraded"},
		equal:   []string{"cluster"},
	},
	// The states the control plane's alert feed has and the operator alerts
	// on too: the operator's alert mutes the feed's for the same object, by
	// the names the feed's rule takes from the info gauges, or by the
	// cluster's id where both read the management API.
	{
		sources: []string{"SimplyblockStorageNodeOffline"},
		targets: []string{feedAlertName}, targetKinds: []string{"node_offline"},
		equal: []string{"node"},
	},
	// The control plane's unreachable and down are the Failed phase.
	{
		sources: []string{"SimplyblockStorageNodeFailed"},
		targets: []string{feedAlertName}, targetKinds: []string{"node_down", "node_unavailable"},
		equal: []string{"node"},
	},
	{
		sources: []string{"SimplyblockStorageDeviceFailed", "SimplyblockStorageDeviceDegraded"},
		targets: []string{feedAlertName}, targetKinds: []string{"device_unavailable"},
		equal: []string{"node", "device"},
	},
	{
		sources: []string{"SimplyblockStorageDeviceSlow"},
		targets: []string{feedAlertName}, targetKinds: []string{"device_slow"},
		equal: []string{"node", "device"},
	},
	{
		sources: []string{"SimplyblockStorageDeviceSMARTFailing", "SimplyblockStorageDeviceSMARTWarning"},
		targets: []string{feedAlertName}, targetKinds: []string{"device_unhealthy"},
		equal: []string{"node", "device"},
	},
	{
		sources: []string{"SimplyblockStorageClusterDegraded"},
		targets: []string{feedAlertName}, targetKinds: []string{"cluster_degraded"},
		equal: []string{"cluster"},
	},
	{
		sources: []string{"SimplyblockStorageClusterSuspended"},
		targets: []string{feedAlertName}, targetKinds: []string{"cluster_suspended"},
		equal: []string{"cluster"},
	},
	{
		sources: []string{"SimplyblockClusterCapacityCritical"},
		targets: []string{feedAlertName}, targetKinds: []string{"cluster_capacity_critical"},
		equal: []string{"cluster"},
	},
	// The operator's reconciles wait on a control plane that does not answer,
	// and the requests it still took on its way down were slow or failed.
	{
		sources: []string{"SimplyblockControlPlaneNotReady"},
		targets: []string{"SimplyblockOperatorReconcileSlow", "SimplyblockOperatorReconcileErrors",
			"SimplyblockOperatorWorkqueueBacklog", "SimplyblockOperatorWorkqueueLatencyHigh",
			"SimplyblockControlPlaneComponentNotReady",
			"SimplyblockAPIRequestLatencyHigh", "SimplyblockAPIErrorRateHigh"},
		equal: []string{"namespace"},
	},
}

// alertnameMatcher matches any of names.
func alertnameMatcher(names []string) string {
	return labelMatcher("alertname", names)
}

// labelMatcher matches label being any of values.
func labelMatcher(label string, values []string) string {
	if len(values) == 1 {
		return fmt.Sprintf("%s=%q", label, values[0])
	}
	return fmt.Sprintf("%s=~%q", label, strings.Join(values, "|"))
}

// defaultAlertmanagerConfiguration routes every alert to nullReceiver, grouped
// per alert and cluster, and inhibits the symptoms of what is already alerted.
// The prometheus-operator merges the selected AlertmanagerConfigs' routes
// ahead of this route, so a receiver added there gets the alerts it matches.
func defaultAlertmanagerConfiguration() string {
	var b strings.Builder
	b.WriteString(`route:
  receiver: "` + nullReceiver + `"
  group_by: [alertname, cluster, namespace]
  group_wait: 30s
  group_interval: 5m
  repeat_interval: 4h
receivers:
- name: "` + nullReceiver + `"
inhibit_rules:
`)
	for _, in := range inhibitions {
		fmt.Fprintf(&b, "- source_matchers: [%s]\n", quoteYAML(alertnameMatcher(in.sources)))
		targets := quoteYAML(alertnameMatcher(in.targets))
		if len(in.targetKinds) > 0 {
			targets += ", " + quoteYAML(labelMatcher("kind", in.targetKinds))
		}
		fmt.Fprintf(&b, "  target_matchers: [%s]\n", targets)
		fmt.Fprintf(&b, "  equal: [%s]\n", strings.Join(in.equal, ", "))
	}
	return b.String()
}

// quoteYAML is s as a single-quoted YAML scalar, which needs no escape but a
// doubled single quote.
func quoteYAML(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// alertmanagerObjects are the default configuration, unless the
// administrator's replaces it, the Alertmanager, its Service and its
// disruption budget.
func alertmanagerObjects(cp *simplyblockv1alpha2.ControlPlane) []client.Object {
	ns := cp.Namespace
	objects := make([]client.Object, 0, 4)
	if cp.Spec.Source.Local.AlertmanagerConfigSecret() == "" {
		objects = append(objects, alertmanagerDefaultConfig(ns))
	}
	objects = append(objects, alertmanagerResource(cp), alertmanagerService(ns), alertmanagerDisruptionBudget(ns))
	return append(objects, alertReceiverObjects(cp)...)
}

func alertmanagerDefaultConfig(namespace string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: alertmanagerConfigSecret, Namespace: namespace},
		StringData: map[string]string{alertmanagerConfigKey: defaultAlertmanagerConfiguration()},
	}
}

// alertmanagerResource is the Alertmanager: two replicas on different hosts,
// which gossip silences and the notification log to each other, so one can
// restart without an alert delivered twice or a silence lost. Both keep that
// state in memory; it is lost only when both restart at once.
func alertmanagerResource(cp *simplyblockv1alpha2.ControlPlane) *unstructured.Unstructured {
	local := cp.Spec.Source.Local
	configSecret := local.AlertmanagerConfigSecret()
	if configSecret == "" {
		configSecret = alertmanagerConfigSecret
	}
	spec := map[string]any{
		"replicas":        int64(2),
		"affinity":        toUnstructured(spreadAcrossHosts(ComponentAlertmanager)),
		"image":           image(alertmanagerImage),
		"version":         alertmanagerVersion,
		"imagePullPolicy": string(pullPolicyOf(local)),
		"securityContext": map[string]any{
			"runAsUser": int64(65534), "runAsGroup": int64(65534), "fsGroup": int64(65534), "runAsNonRoot": true,
		},
		"podMetadata": map[string]any{
			"labels":      map[string]any{appLabel: ComponentAlertmanager},
			"annotations": map[string]any{utils.AnnotationLogCollector: "true"},
		},
		"configSecret": configSecret,
		"alertmanagerConfigSelector": map[string]any{
			"matchLabels": map[string]any{alertmanagerConfigLabel: alertmanagerName},
		},
		// Several install alerts aggregate the namespace label away, so a
		// route narrowed to this namespace would never see them.
		"alertmanagerConfigMatcherStrategy": map[string]any{"type": "None"},
		"resources":                         resources("10m", "64Mi", "200m", "256Mi"),
	}
	if len(local.NodeSelector) > 0 {
		spec["nodeSelector"] = toUnstructured(local.NodeSelector)
	}
	if len(local.Tolerations) > 0 {
		spec["tolerations"] = toUnstructured(local.Tolerations)
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	u.SetGroupVersionKind(alertmanagerGVK)
	u.SetNamespace(cp.Namespace)
	u.SetName(alertmanagerName)
	return u
}

// alertmanagerService is where Prometheus sends its alerts and where the UI
// and API are reached.
func alertmanagerService(namespace string) *corev1.Service {
	labels := map[string]string{appLabel: ComponentAlertmanager}
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentAlertmanager, Namespace: namespace, Labels: labels},
		Spec: corev1.ServiceSpec{
			Selector: labels,
			Ports: []corev1.ServicePort{
				{Name: "web", Port: alertmanagerPort, TargetPort: intstr.FromString("web")},
			},
		},
	}
}

// alertmanagerDisruptionBudget lets a drain take one replica at a time.
func alertmanagerDisruptionBudget(namespace string) *policyv1.PodDisruptionBudget {
	return &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: ComponentAlertmanager, Namespace: namespace},
		Spec: policyv1.PodDisruptionBudgetSpec{
			MaxUnavailable: ptr.To(intstr.FromInt32(1)),
			Selector:       &metav1.LabelSelector{MatchLabels: map[string]string{appLabel: ComponentAlertmanager}},
		},
	}
}

// prometheusAlerting is the Prometheus resource's spec.alerting: every alert
// goes to the Alertmanager's Service.
func prometheusAlerting(namespace string) map[string]any {
	return map[string]any{"alertmanagers": []any{map[string]any{
		"namespace": namespace, "name": ComponentAlertmanager, "port": "web", "apiVersion": "v2",
	}}}
}
