// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The receivers an administrator names on the ControlPlane: each becomes an
// AlertmanagerConfig the Alertmanager selects, so a Helm value or an OLM form
// field is all it takes to get the install's alerts to Slack, Teams, email,
// PagerDuty, or a webhook.

package controlplane

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func withReceivers(receivers ...simplyblockv1alpha2.AlertReceiver) *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Spec.Source.Local.Alerting = &simplyblockv1alpha2.ControlPlaneAlerting{Receivers: receivers}
	return cp
}

// urlKey is the Secret key the tests keep webhook URLs under.
const urlKey = "url"

func secretKey(name, key string) simplyblockv1alpha2.AlertSecretKeyRef {
	return simplyblockv1alpha2.AlertSecretKeyRef{Name: name, Key: key}
}

func slackReceiver(name string) simplyblockv1alpha2.AlertReceiver {
	return simplyblockv1alpha2.AlertReceiver{
		Name:  name,
		Slack: &simplyblockv1alpha2.SlackAlertReceiver{WebhookURL: secretKey("slack-webhook", urlKey), Channel: "#storage"},
	}
}

func receiverConfigs(objects []client.Object) []*unstructured.Unstructured {
	var out []*unstructured.Unstructured
	for _, o := range objects {
		if u, ok := o.(*unstructured.Unstructured); ok && u.GroupVersionKind() == alertmanagerConfigGVK {
			out = append(out, u)
		}
	}
	return out
}

// receiverOf is the one receiver block of a receiver's AlertmanagerConfig.
func receiverOf(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, name string) map[string]any {
	t.Helper()
	cfg := findUnstructured(t, managementAPIObjects(cp), alertmanagerConfigGVK.Kind, receiverConfigName(name))
	receivers, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "receivers")
	if len(receivers) != 1 {
		t.Fatalf("receivers %v, want the one receiver", receivers)
	}
	r := receivers[0].(map[string]any)
	if r["name"] != name {
		t.Errorf("receiver name %v, want %s", r["name"], name)
	}
	return r
}

// integrationOf is the single integration of the given kind in a receiver.
func integrationOf(t *testing.T, receiver map[string]any, kind string) map[string]any {
	t.Helper()
	list, ok := receiver[kind].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("%s is %v, want one entry in %v", kind, receiver[kind], receiver)
	}
	return list[0].(map[string]any)
}

func TestNoReceiversWriteNoAlertmanagerConfig(t *testing.T) {
	if got := receiverConfigs(managementAPIObjects(localControlPlane())); len(got) != 0 {
		t.Errorf("an install without receivers writes %d AlertmanagerConfigs", len(got))
	}
}

// Each receiver is an AlertmanagerConfig of its own: the prometheus-operator
// drops an AlertmanagerConfig whole when a Secret it names is missing, and one
// receiver's mistake must not silence the others.
func TestEachReceiverIsAnAlertmanagerConfigTheAlertmanagerSelects(t *testing.T) {
	cp := withReceivers(slackReceiver("oncall"), slackReceiver("team"))
	configs := receiverConfigs(managementAPIObjects(cp))
	if len(configs) != 2 {
		t.Fatalf("%d AlertmanagerConfigs, want one per receiver", len(configs))
	}
	for _, name := range []string{"oncall", "team"} {
		cfg := findUnstructured(t, managementAPIObjects(cp), alertmanagerConfigGVK.Kind, "simplyblock-alerts-"+name)
		if cfg.GetNamespace() != testNamespace {
			t.Errorf("%s: namespace %q", name, cfg.GetNamespace())
		}
		labels := cfg.GetLabels()
		if labels[alertmanagerConfigLabel] != alertmanagerName {
			t.Errorf("%s: labels %v, the Alertmanager does not select it", name, labels)
		}
		if labels[alertReceiverLabel] != name {
			t.Errorf("%s: labels %v, the operator cannot tell it wrote it", name, labels)
		}
		if route, _, _ := unstructured.NestedString(cfg.Object, "spec", "route", "receiver"); route != name {
			t.Errorf("%s: routes to %q", name, route)
		}
	}
}

func severityMatcher(t *testing.T, cp *simplyblockv1alpha2.ControlPlane, name string) map[string]any {
	t.Helper()
	cfg := findUnstructured(t, managementAPIObjects(cp), alertmanagerConfigGVK.Kind, receiverConfigName(name))
	matchers, _, _ := unstructured.NestedSlice(cfg.Object, "spec", "route", "matchers")
	if len(matchers) != 1 {
		t.Fatalf("matchers %v, want the severity matcher alone", matchers)
	}
	return matchers[0].(map[string]any)
}

func TestAReceiverGetsCriticalAndWarningAlertsByDefault(t *testing.T) {
	m := severityMatcher(t, withReceivers(slackReceiver("oncall")), "oncall")
	if m["name"] != "severity" || m["matchType"] != "=~" || m["value"] != "critical|warning" {
		t.Errorf("matcher %v, want severity=~critical|warning", m)
	}
}

func TestAReceiverGetsOnlyTheSeveritiesItNames(t *testing.T) {
	r := slackReceiver("pager")
	r.Severities = []string{severityCritical}
	m := severityMatcher(t, withReceivers(r), "pager")
	if m["name"] != "severity" || m["matchType"] != "=~" || m["value"] != severityCritical {
		t.Errorf("matcher %v, want severity=~critical", m)
	}
}

func TestASlackReceiverPostsThroughItsWebhook(t *testing.T) {
	slack := integrationOf(t, receiverOf(t, withReceivers(slackReceiver("oncall")), "oncall"), "slackConfigs")
	if slack["channel"] != "#storage" {
		t.Errorf("channel %v", slack["channel"])
	}
	if ref, _ := slack["apiURL"].(map[string]any); ref["name"] != "slack-webhook" || ref["key"] != urlKey {
		t.Errorf("apiURL %v, want the Secret key slack-webhook/url", slack["apiURL"])
	}
	if slack["sendResolved"] != true {
		t.Errorf("sendResolved %v, want true by default", slack["sendResolved"])
	}
}

func TestASlackReceiverWithoutAChannelUsesTheWebhooksOwn(t *testing.T) {
	r := slackReceiver("oncall")
	r.Slack.Channel = ""
	slack := integrationOf(t, receiverOf(t, withReceivers(r), "oncall"), "slackConfigs")
	if _, set := slack["channel"]; set {
		t.Errorf("channel %v set, want the webhook's default", slack["channel"])
	}
}

func TestAReceiverCanLeaveResolvedAlertsOut(t *testing.T) {
	r := slackReceiver("oncall")
	r.SendResolved = ptr.To(false)
	slack := integrationOf(t, receiverOf(t, withReceivers(r), "oncall"), "slackConfigs")
	if slack["sendResolved"] != false {
		t.Errorf("sendResolved %v, want false", slack["sendResolved"])
	}
}

// Teams takes a Workflows webhook, the msteamsv2 integration. The connector
// webhooks the older msteams integration posts to are retired.
func TestATeamsReceiverPostsAdaptiveCardsToAWorkflow(t *testing.T) {
	r := simplyblockv1alpha2.AlertReceiver{
		Name:    "teams",
		MSTeams: &simplyblockv1alpha2.MSTeamsAlertReceiver{WebhookURL: secretKey("teams-webhook", urlKey)},
	}
	receiver := receiverOf(t, withReceivers(r), "teams")
	if _, old := receiver["msteamsConfigs"]; old {
		t.Error("Teams is configured as a retired connector webhook")
	}
	teams := integrationOf(t, receiver, "msteamsv2Configs")
	if ref, _ := teams["webhookURL"].(map[string]any); ref["name"] != "teams-webhook" || ref["key"] != urlKey {
		t.Errorf("webhookURL %v", teams["webhookURL"])
	}
	if teams["sendResolved"] != true {
		t.Errorf("sendResolved %v", teams["sendResolved"])
	}
}

func TestAnEmailReceiverSendsThroughItsSMTPServer(t *testing.T) {
	r := simplyblockv1alpha2.AlertReceiver{
		Name: "mail",
		Email: &simplyblockv1alpha2.EmailAlertReceiver{
			To: "storage@example.com", From: "alerts@example.com", Smarthost: "smtp.example.com:587",
			AuthUsername: "alerts", AuthPassword: ptr.To(secretKey("smtp", "password")),
			RequireTLS: ptr.To(false),
		},
	}
	mail := integrationOf(t, receiverOf(t, withReceivers(r), "mail"), "emailConfigs")
	for field, want := range map[string]any{
		"to": "storage@example.com", "from": "alerts@example.com", "smarthost": "smtp.example.com:587",
		"authUsername": "alerts", "requireTLS": false, "sendResolved": true,
	} {
		if mail[field] != want {
			t.Errorf("%s %v, want %v", field, mail[field], want)
		}
	}
	if ref, _ := mail["authPassword"].(map[string]any); ref["name"] != "smtp" || ref["key"] != "password" {
		t.Errorf("authPassword %v", mail["authPassword"])
	}
}

func TestAnEmailReceiverWithoutAuthenticationSendsNoCredentials(t *testing.T) {
	r := simplyblockv1alpha2.AlertReceiver{
		Name: "mail",
		Email: &simplyblockv1alpha2.EmailAlertReceiver{
			To: "storage@example.com", From: "alerts@example.com", Smarthost: "relay:25",
		},
	}
	mail := integrationOf(t, receiverOf(t, withReceivers(r), "mail"), "emailConfigs")
	for _, field := range []string{"authUsername", "authPassword", "requireTLS"} {
		if _, set := mail[field]; set {
			t.Errorf("%s set to %v, want it left out", field, mail[field])
		}
	}
}

func TestAPagerDutyReceiverOpensIncidentsWithItsRoutingKey(t *testing.T) {
	r := simplyblockv1alpha2.AlertReceiver{
		Name:      "pd",
		PagerDuty: &simplyblockv1alpha2.PagerDutyAlertReceiver{RoutingKey: secretKey("pagerduty", "routing-key")},
	}
	pd := integrationOf(t, receiverOf(t, withReceivers(r), "pd"), "pagerdutyConfigs")
	if ref, _ := pd["routingKey"].(map[string]any); ref["name"] != "pagerduty" || ref["key"] != "routing-key" {
		t.Errorf("routingKey %v", pd["routingKey"])
	}
}

func TestAWebhookReceiverPostsToTheURLInItsSecret(t *testing.T) {
	r := simplyblockv1alpha2.AlertReceiver{
		Name:    "hook",
		Webhook: &simplyblockv1alpha2.WebhookAlertReceiver{URL: secretKey("hook", urlKey)},
	}
	hook := integrationOf(t, receiverOf(t, withReceivers(r), "hook"), "webhookConfigs")
	if ref, _ := hook["urlSecret"].(map[string]any); ref["name"] != "hook" || ref["key"] != urlKey {
		t.Errorf("urlSecret %v", hook["urlSecret"])
	}
	if _, set := hook["url"]; set {
		t.Error("the URL is written in plain text")
	}
}

// The prometheus-operator merges AlertmanagerConfigs into an administrator's
// own configuration too, so receivers work alongside one.
func TestReceiversAreWrittenAlongsideAConfigurationSecret(t *testing.T) {
	cp := withReceivers(slackReceiver("oncall"))
	cp.Spec.Source.Local.Alerting.ConfigSecretRef = &corev1.LocalObjectReference{Name: "my-alertmanager"}
	if got := receiverConfigs(managementAPIObjects(cp)); len(got) != 1 {
		t.Errorf("%d AlertmanagerConfigs, want the receiver's", len(got))
	}
}

// receiversClient serves the AlertmanagerConfig kind, or not.
func receiversClient(t *testing.T, served bool, objects ...client.Object) client.Client {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	kinds := []schema.GroupVersionKind{prometheusGVK, alertmanagerGVK}
	if served {
		kinds = append(kinds, alertmanagerConfigGVK)
	}
	for _, gvk := range kinds {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithRESTMapper(mapper).WithObjects(objects...).Build()
}

func liveReceiverConfig(name string, labels map[string]string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(alertmanagerConfigGVK)
	u.SetNamespace(testNamespace)
	u.SetName(name)
	u.SetLabels(labels)
	return u
}

func exists(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(alertmanagerConfigGVK)
	return c.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, u) == nil
}

// A receiver taken off the ControlPlane stops receiving: its AlertmanagerConfig
// is deleted. One the administrator wrote is theirs, and stays.
func TestARemovedReceiversAlertmanagerConfigIsDeleted(t *testing.T) {
	cp := withReceivers(slackReceiver("oncall"))
	selected := map[string]string{alertmanagerConfigLabel: alertmanagerName}
	c := receiversClient(t, true,
		liveReceiverConfig("simplyblock-alerts-oncall",
			map[string]string{alertmanagerConfigLabel: alertmanagerName, alertReceiverLabel: "oncall"}),
		liveReceiverConfig("simplyblock-alerts-old",
			map[string]string{alertmanagerConfigLabel: alertmanagerName, alertReceiverLabel: "old"}),
		liveReceiverConfig("storage-oncall", selected),
	)
	r := &ControlPlaneReconciler{Client: c, Scheme: testScheme(t)}
	if err := r.removeRetiredReceivers(context.Background(), cp); err != nil {
		t.Fatal(err)
	}
	if exists(t, c, "simplyblock-alerts-old") {
		t.Error("the removed receiver's AlertmanagerConfig is still there")
	}
	if !exists(t, c, "simplyblock-alerts-oncall") {
		t.Error("a receiver still on the ControlPlane lost its AlertmanagerConfig")
	}
	if !exists(t, c, "storage-oncall") {
		t.Error("the administrator's own AlertmanagerConfig was deleted")
	}
}

func TestRemovingReceiversNeedsNoAlertmanagerConfigKind(t *testing.T) {
	r := &ControlPlaneReconciler{Client: receiversClient(t, false), Scheme: testScheme(t)}
	if err := r.removeRetiredReceivers(context.Background(), localControlPlane()); err != nil {
		t.Errorf("a cluster without the AlertmanagerConfig kind fails the removal: %v", err)
	}
}

// A cluster that serves Alertmanager but not AlertmanagerConfig is left without
// the receivers rather than failing every apply after them.
func TestReceiversAreLeftOutWhereTheirKindIsNotServed(t *testing.T) {
	cp := withReceivers(slackReceiver("oncall"))
	r := &ControlPlaneReconciler{Client: receiversClient(t, false), Scheme: testScheme(t)}
	objects, err := r.prometheusGated(context.Background(), cp, managementAPIObjects(cp))
	if err != nil {
		t.Fatal(err)
	}
	if got := receiverConfigs(objects); len(got) != 0 {
		t.Errorf("%d AlertmanagerConfigs kept for a cluster that cannot take them", len(got))
	}
}
