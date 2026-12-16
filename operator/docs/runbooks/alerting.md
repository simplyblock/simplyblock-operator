<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

<!--
Runbook: the Alertmanager beside the control plane's Prometheus, and how an
administrator gets the install's alerts delivered. Keep it in step with
operator/internal/controllers/controlplane/alertmanager.go.
-->

# Delivering alerts

The control plane's Prometheus evaluates the install's alert rules. They are
listed in [Storage state alerts](state-alerts.md) and
[Operator reconcile lag](reconcile-lag.md), plus the `simplyblock-problems`
rule. Prometheus sends every firing alert to an Alertmanager that the install
runs next to it. The Alertmanager groups and deduplicates the alerts, applies
silences and inhibitions, and delivers them to the receivers you configure.

The default configuration delivers to no receiver. Until you add one, firing
alerts are visible in the Alertmanager's UI and API, and nothing is sent.

## What runs

| Object                                                | What it is                                                          |
|-------------------------------------------------------|---------------------------------------------------------------------|
| Alertmanager `simplyblock`                            | Two replicas on different hosts, run by the prometheus-operator     |
| StatefulSet `alertmanager-simplyblock`                | Created by the prometheus-operator from that resource               |
| Service `simplyblock-alertmanager`, port `web` (9093) | Where Prometheus sends alerts, and where the UI and API are reached |
| PodDisruptionBudget `simplyblock-alertmanager`        | Lets a drain take one replica at a time                             |
| Secret `simplyblock-alertmanager-config`              | The default configuration, unless your own Secret replaces it       |

The Alertmanager runs wherever the install's Prometheus runs. It uses the same
node selector and tolerations as the control plane, and it is left out with
Prometheus on a cluster that serves no `monitoring.coreos.com` kinds.
`status.components` on the ControlPlane reports it. It is not essential, so
when it is down the ControlPlane is `Degraded`, not `Unavailable`.

The two replicas gossip silences and the notification log to each other. One
can restart, or lose its host, without an alert going out twice or a silence
being lost. That state is kept in memory, so it is lost only when both replicas
restart at the same time.

To reach the UI:

```bash
kubectl -n <namespace> port-forward svc/simplyblock-alertmanager 9093
```

## The default configuration

- **Routing.** Every alert goes to the `null` receiver, grouped by `alertname`,
  `cluster` and `namespace`. A group waits 30 seconds before its first
  notification and 5 minutes before an update. A group that is still firing is
  repeated every 4 hours.
- **Inhibition.** A cause mutes its own symptoms:

  | While this fires                                                          | These are muted, for the same object                                                                       |
  |---------------------------------------------------------------------------|------------------------------------------------------------------------------------------------------------|
  | `SimplyblockStorageDeviceSMARTFailing`                                    | `SimplyblockStorageDeviceSMARTWarning`                                                                     |
  | `SimplyblockStorageDeviceFailed`                                          | the device's Degraded, Slow, SMART Failing and SMART Warning alerts                                        |
  | `SimplyblockStorageNodeFailed`, `SimplyblockStorageNodeOffline`           | the node's Degraded, NetworkDetached and HostUnreachable alerts, and its devices' Degraded alerts          |
  | `SimplyblockStorageClusterSuspended`, `SimplyblockStorageClusterReadOnly` | `SimplyblockStorageClusterDegraded`                                                                        |
  | `SimplyblockControlPlaneNotReady`                                         | the operator's reconcile-lag warnings and `SimplyblockControlPlaneComponentNotReady` in the same namespace |

## Adding a receiver

There are two ways. Use one, not both.

### An AlertmanagerConfig: add receivers, keep the defaults

The prometheus-operator merges every AlertmanagerConfig in the control plane's
namespace that carries the label `storage.simplyblock.io/alertmanager:
simplyblock`. Each one's route is placed ahead of the default route, so the
default grouping and inhibition still apply. For example, to send critical
alerts to Slack:

```yaml
apiVersion: monitoring.coreos.com/v1alpha1
kind: AlertmanagerConfig
metadata:
  name: storage-oncall
  namespace: simplyblock
  labels:
    storage.simplyblock.io/alertmanager: simplyblock
spec:
  route:
    receiver: oncall
    matchers:
    - name: severity
      value: critical
  receivers:
  - name: oncall
    slackConfigs:
    - channel: "#storage-alerts"
      sendResolved: true
      apiURL:
        name: slack-webhook   # a Secret in the same namespace
        key: url
```

The Alertmanager does not add a namespace matcher to these routes. Several of
the install's alerts aggregate away the `namespace` label, and a route limited
to its own namespace would never match them.

### A configuration Secret: replace the whole configuration

Put a complete Alertmanager configuration under the key `alertmanager.yaml` in a
Secret in the control plane's namespace, and name it on the ControlPlane:

```yaml
spec:
  source:
    local:
      alerting:
        configSecretRef:
          name: my-alertmanager
```

With the operator chart, set `controlplane.alerting.configSecret: my-alertmanager`.
The Secret replaces the default configuration, including its grouping and
inhibition rules, so copy those from `simplyblock-alertmanager-config` if you
want to keep them.

If the configuration is invalid, the prometheus-operator leaves the Alertmanager
on the last one it accepted. The reason is in the Alertmanager resource's status
and the prometheus-operator's log.

## Mirroring

The image is `quay.io/simplyblock-io/alertmanager`, pinned by digest. It is
listed in `internal/prerequisites/related-images.yaml` with the other images to
mirror for an air-gapped install. With a mirror registry set, the install pulls
it from the mirror like every other control-plane image.
