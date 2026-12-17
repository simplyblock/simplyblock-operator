#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for the operatorMetrics values: each case is rendered with
# `helm template` and the manifest is checked for the objects that make the
# operator's own /metrics endpoint scrapeable.
#
# The install's Prometheus finds the endpoint through a ServiceMonitor the
# operator applies (internal/controllers/controlplane/prometheus.go), which
# selects the metrics Service by the labels the Kustomize Service carries. So
# the Service rendered here has to carry those labels and that port name, and
# has to select the operator's pods.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

SERVICE=simplyblock-operator-controller-manager-metrics-service
MONITOR=simplyblock-operator-controller-manager-metrics-monitor

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

render() {
  helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@"
}

# query runs a yq expression over a rendered manifest and prints its result, or
# "unset" when nothing matched. The fallback is applied here rather than with
# yq's `//`, which the yq CI pins prints once for every document a select
# dropped.
query() {
  local manifest="$1" expr="$2" out
  out="$("$YQ" -N "$expr" <<<"$manifest")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

manager() {
  query "$1" "select(.kind == \"Deployment\" and .metadata.name == \"simplyblock-operator\") | .spec.template.spec.containers[] | select(.name == \"manager\") | $2"
}

service() {
  query "$1" "select(.kind == \"Service\" and .metadata.name == \"$SERVICE\") | $2"
}

monitor() {
  query "$1" "select(.kind == \"ServiceMonitor\" and .metadata.name == \"$MONITOR\") | $2"
}

# selects_pods says whether every label the Service selects is on the
# operator's pod template.
selects_pods() {
  local manifest="$1" key value pod
  while IFS='=' read -r key value; do
    [[ -n "$key" ]] || continue
    pod="$(query "$manifest" "select(.kind == \"Deployment\" and .metadata.name == \"simplyblock-operator\") | .spec.template.metadata.labels[\"$key\"]")"
    [[ "$pod" == "$value" ]] || return 1
  done < <("$YQ" -N "select(.kind == \"Service\" and .metadata.name == \"$SERVICE\") | .spec.selector | to_entries | .[] | .key + \"=\" + .value" <<<"$manifest")
  return 0
}

# The defaults serve the endpoint and publish it.
out="$(render)"
[[ "$(manager "$out" '.args[] | select(. == "--metrics-bind-address=*")')" == "--metrics-bind-address=:8443" ]] ||
  fail "the manager is not started with --metrics-bind-address=:8443 by default"
[[ "$(manager "$out" '.ports[] | select(.name == "metrics") | .containerPort')" == "8443" ]] ||
  fail "the manager has no container port named metrics on 8443 by default"
[[ "$(service "$out" '.metadata.name')" == "$SERVICE" ]] ||
  fail "no Service $SERVICE by default"
[[ "$(service "$out" '.metadata.labels["control-plane"]')" == "controller-manager" &&
  "$(service "$out" '.metadata.labels["app.kubernetes.io/name"]')" == "simplyblock-operator" ]] ||
  fail "Service $SERVICE does not carry the labels the operator's ServiceMonitor selects"
[[ "$(service "$out" '.spec.ports[] | select(.name == "https") | .port')" == "8443" ]] ||
  fail "Service $SERVICE has no port named https on 8443"
[[ "$(service "$out" '.spec.ports[] | select(.name == "https") | .targetPort')" == "metrics" ]] ||
  fail "Service $SERVICE does not target the manager's metrics port"
selects_pods "$out" || fail "Service $SERVICE selects labels the operator's pods do not carry"

# A ServiceMonitor for another Prometheus is asked for, never assumed: one the
# Prometheus selects but may not read the endpoint with is a target that is down.
out="$(render --api-versions monitoring.coreos.com/v1)"
[[ "$(monitor "$out" '.metadata.name')" == "unset" ]] ||
  fail "a ServiceMonitor is rendered without operatorMetrics.serviceMonitor.enabled"

# Asked for where the cluster does not serve the kind, it is left out rather
# than failing the install.
out="$(render --set operatorMetrics.serviceMonitor.enabled=true)"
[[ "$(monitor "$out" '.metadata.name')" == "unset" ]] ||
  fail "a ServiceMonitor is rendered for a cluster that does not serve monitoring.coreos.com/v1"

# Asked for, it scrapes the Service's HTTPS port with the scraper's own token,
# and carries the labels the user's Prometheus selects on.
out="$(render --api-versions monitoring.coreos.com/v1 \
  --set operatorMetrics.serviceMonitor.enabled=true \
  --set operatorMetrics.serviceMonitor.labels.release=kube-prometheus-stack)"
[[ "$(monitor "$out" '.metadata.labels.release')" == "kube-prometheus-stack" ]] ||
  fail "the ServiceMonitor does not carry operatorMetrics.serviceMonitor.labels"
[[ "$(monitor "$out" '.spec.selector.matchLabels["control-plane"]')" == "controller-manager" &&
  "$(monitor "$out" '.spec.selector.matchLabels["app.kubernetes.io/name"]')" == "simplyblock-operator" ]] ||
  fail "the ServiceMonitor does not select Service $SERVICE"
[[ "$(monitor "$out" '.spec.endpoints[0].port')" == "https" &&
  "$(monitor "$out" '.spec.endpoints[0].scheme')" == "https" ]] ||
  fail "the ServiceMonitor does not scrape the port named https over HTTPS"
[[ "$(monitor "$out" '.spec.endpoints[0].bearerTokenFile')" == "/var/run/secrets/kubernetes.io/serviceaccount/token" ]] ||
  fail "the ServiceMonitor does not present the scraper's ServiceAccount token"

# A named reader may get /metrics through the chart's metrics-reader role.
out="$(render \
  --set 'operatorMetrics.readers[0].name=kube-prometheus-stack-prometheus' \
  --set 'operatorMetrics.readers[0].namespace=monitoring')"
binding='select(.kind == "ClusterRoleBinding" and .roleRef.name == "simplyblock-operator-metrics-reader")'
[[ "$(query "$out" "$binding | .subjects[] | select(.name == \"kube-prometheus-stack-prometheus\") | .namespace")" == "monitoring" ]] ||
  fail "operatorMetrics.readers is not bound to simplyblock-operator-metrics-reader"
[[ "$(query "$out" "$binding | .subjects[0].kind")" == "ServiceAccount" ]] ||
  fail "an operatorMetrics.readers entry is not bound as a ServiceAccount"

# No reader named, no binding: the install's own Prometheus is bound by the operator.
out="$(render)"
[[ "$(query "$out" "$binding | .metadata.name")" == "unset" ]] ||
  fail "a metrics-reader ClusterRoleBinding is rendered with no operatorMetrics.readers"

# Turned off, the port is closed and nothing points at it.
out="$(render --api-versions monitoring.coreos.com/v1 \
  --set operatorMetrics.enabled=false \
  --set operatorMetrics.serviceMonitor.enabled=true \
  --set 'operatorMetrics.readers[0].name=reader' \
  --set 'operatorMetrics.readers[0].namespace=monitoring')"
[[ "$(manager "$out" '.args[] | select(. == "--metrics-bind-address=*")')" == "unset" ]] ||
  fail "operatorMetrics.enabled=false still passes --metrics-bind-address"
[[ "$(service "$out" '.metadata.name')" == "unset" ]] ||
  fail "operatorMetrics.enabled=false still renders Service $SERVICE"
[[ "$(monitor "$out" '.metadata.name')" == "unset" ]] ||
  fail "operatorMetrics.enabled=false still renders the ServiceMonitor"
[[ "$(query "$out" "$binding | .metadata.name")" == "unset" ]] ||
  fail "operatorMetrics.enabled=false still binds operatorMetrics.readers"

# A changed port moves the flag, the container port, and the Service together.
out="$(render --set operatorMetrics.port=9443)"
[[ "$(manager "$out" '.args[] | select(. == "--metrics-bind-address=*")')" == "--metrics-bind-address=:9443" ]] ||
  fail "operatorMetrics.port does not reach --metrics-bind-address"
[[ "$(service "$out" '.spec.ports[] | select(.name == "https") | .port')" == "9443" ]] ||
  fail "operatorMetrics.port does not reach Service $SERVICE"

if ((failures > 0)); then
  echo "$failures operatorMetrics case(s) failed"
  exit 1
fi
echo "operatorMetrics values: all cases passed"
