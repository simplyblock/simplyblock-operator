// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The receivers named on the ControlPlane (spec.source.local.alerting.receivers),
// written as AlertmanagerConfigs the Alertmanager selects. They are what lets a
// Helm value or an OLM form field get the install's alerts to a channel, with
// nothing written by hand.
//
// Each receiver is an AlertmanagerConfig of its own. The prometheus-operator
// drops an AlertmanagerConfig whole when it cannot build it, a missing Secret
// key included, so one receiver's mistake leaves the others delivering. Its
// route matches the receiver's severities. The prometheus-operator puts it ahead
// of the default route with continue set, so every receiver gets what it
// matches and the default grouping and inhibition still apply.
//
// A receiver taken off the ControlPlane has its AlertmanagerConfig deleted
// (removeRetiredReceivers). The operator knows its own by alertReceiverLabel; an
// AlertmanagerConfig an administrator writes carries no such label and is left
// alone.

package controlplane

import (
	"context"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

var alertmanagerConfigGVK = schema.GroupVersionKind{
	Group: "monitoring.coreos.com", Version: "v1alpha1", Kind: "AlertmanagerConfig",
}

const (
	// alertReceiverLabel marks an AlertmanagerConfig the operator wrote for a
	// receiver, with the receiver's name.
	alertReceiverLabel = "storage.simplyblock.io/alert-receiver"

	// receiverConfigPrefix starts the name of a receiver's AlertmanagerConfig.
	receiverConfigPrefix = "simplyblock-alerts-"
)

// The severities the install's rules fire with.
const (
	severityCritical = "critical"
	severityWarning  = "warning"
)

// defaultSeverities are what a receiver that names none gets.
var defaultSeverities = []string{severityCritical, severityWarning}

// receiverConfigName is the AlertmanagerConfig the receiver name is written to.
func receiverConfigName(name string) string {
	return receiverConfigPrefix + name
}

// alertReceiverObjects are the AlertmanagerConfigs of the ControlPlane's receivers.
func alertReceiverObjects(cp *simplyblockv1alpha2.ControlPlane) []client.Object {
	receivers := cp.Spec.Source.Local.AlertReceivers()
	objects := make([]client.Object, 0, len(receivers))
	for i := range receivers {
		objects = append(objects, alertReceiverConfig(cp.Namespace, &receivers[i]))
	}
	return objects
}

func alertReceiverConfig(namespace string, r *simplyblockv1alpha2.AlertReceiver) *unstructured.Unstructured {
	severities := r.Severities
	if len(severities) == 0 {
		severities = defaultSeverities
	}
	u := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"route": map[string]any{
			"receiver": r.Name,
			"matchers": []any{map[string]any{
				"name": "severity", "matchType": "=~", "value": strings.Join(severities, "|"),
			}},
		},
		"receivers": []any{receiverBlock(r)},
	}}}
	u.SetGroupVersionKind(alertmanagerConfigGVK)
	u.SetNamespace(namespace)
	u.SetName(receiverConfigName(r.Name))
	u.SetLabels(map[string]string{alertmanagerConfigLabel: alertmanagerName, alertReceiverLabel: r.Name})
	return u
}

// receiverBlock is the receiver in the AlertmanagerConfig's terms: one
// integration of the receiver's one channel.
func receiverBlock(r *simplyblockv1alpha2.AlertReceiver) map[string]any {
	integration := map[string]any{"sendResolved": r.SendResolved == nil || *r.SendResolved}
	var kind string
	switch {
	case r.Slack != nil:
		kind = "slackConfigs"
		integration["apiURL"] = secretKeyOf(r.Slack.WebhookURL)
		if r.Slack.Channel != "" {
			integration["channel"] = r.Slack.Channel
		}
	case r.MSTeams != nil:
		// The v2 integration posts adaptive cards to a Workflows webhook. The
		// connector webhooks the first one posts to are retired.
		kind = "msteamsv2Configs"
		integration["webhookURL"] = secretKeyOf(r.MSTeams.WebhookURL)
	case r.Email != nil:
		kind = "emailConfigs"
		integration["to"] = r.Email.To
		integration["from"] = r.Email.From
		integration["smarthost"] = r.Email.Smarthost
		if r.Email.AuthUsername != "" {
			integration["authUsername"] = r.Email.AuthUsername
		}
		if r.Email.AuthPassword != nil {
			integration["authPassword"] = secretKeyOf(*r.Email.AuthPassword)
		}
		if r.Email.RequireTLS != nil {
			integration["requireTLS"] = *r.Email.RequireTLS
		}
	case r.PagerDuty != nil:
		kind = "pagerdutyConfigs"
		integration["routingKey"] = secretKeyOf(r.PagerDuty.RoutingKey)
	case r.Webhook != nil:
		kind = "webhookConfigs"
		integration["urlSecret"] = secretKeyOf(r.Webhook.URL)
	default:
		// Admission refuses a receiver without a channel. One that got past
		// it delivers nowhere, as an AlertmanagerConfig receiver without
		// integrations does.
		return map[string]any{"name": r.Name}
	}
	return map[string]any{"name": r.Name, kind: []any{integration}}
}

func secretKeyOf(ref simplyblockv1alpha2.AlertSecretKeyRef) map[string]any {
	return map[string]any{"name": ref.Name, "key": ref.Key}
}

// removeRetiredReceivers deletes the AlertmanagerConfig of every receiver the
// ControlPlane no longer names. A cluster that serves no AlertmanagerConfig
// kind has none to delete.
func (r *ControlPlaneReconciler) removeRetiredReceivers(ctx context.Context, cp *simplyblockv1alpha2.ControlPlane) error {
	wanted := map[string]bool{}
	for _, receiver := range cp.Spec.Source.Local.AlertReceivers() {
		wanted[receiverConfigName(receiver.Name)] = true
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(alertmanagerConfigGVK.GroupVersion().WithKind(alertmanagerConfigGVK.Kind + "List"))
	err := r.List(ctx, list, client.InNamespace(cp.Namespace), client.HasLabels{alertReceiverLabel})
	if meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("list the receivers' AlertmanagerConfigs: %w", err)
	}
	for i := range list.Items {
		item := &list.Items[i]
		if wanted[item.GetName()] {
			continue
		}
		if err := client.IgnoreNotFound(r.Delete(ctx, item)); err != nil {
			return fmt.Errorf("remove AlertmanagerConfig %s: %w", item.GetName(), err)
		}
	}
	return nil
}
