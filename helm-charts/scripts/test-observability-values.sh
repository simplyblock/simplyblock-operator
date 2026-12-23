#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for the observability stack's values: each one is rendered
# with `helm template` and the manifest is checked for its effect.
#
# Helm renders an unread value as nothing, so a key in values.yaml that no
# template reads looks like a working setting. These cases assert that the
# Graylog retention period and the pull policies of Graylog and Grafana
# reach the objects they configure, and so do Graylog's sizing and journal.
# They also assert that the dashboards can be installed without the stack.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

render() {
  helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 \
    --set controlplane.observability.enabled=true "$@"
}

# query runs a yq expression over a rendered manifest and prints its result, or
# "unset" when nothing matched. The fallback is applied here rather than with
# yq's `//`: the yq CI pins (v4.44.3) applies `//` to every document a select
# dropped, and prints "unset" once for each of them.
query() {
  local manifest="$1" expr="$2" out
  out="$("$YQ" -N "$expr" <<<"$manifest")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

# container prints one field of a Deployment container, or "unset".
container() {
  query "$1" "select(.kind == \"Deployment\") | .spec.template.spec.containers[] | select(.name == \"$2\") | .$3"
}

graylog_env() {
  query "$1" "select(.kind == \"Deployment\") | .spec.template.spec.containers[] | select(.name == \"graylog\") | .env[] | select(.name == \"$2\") | .value"
}

# Each pull policy reaches its containers.
out="$(render \
  --set controlplane.observability.graylog.pullPolicy=Never \
  --set controlplane.observability.grafana.pullPolicy=Always)"
[[ "$(container "$out" graylog imagePullPolicy)" == "Never" ]] ||
  fail "graylog imagePullPolicy is $(container "$out" graylog imagePullPolicy), want Never"
[[ "$(container "$out" grafana imagePullPolicy)" == "Always" ]] ||
  fail "grafana imagePullPolicy is $(container "$out" grafana imagePullPolicy), want Always"

# The retention period is split across maxNumberIndex indices: 7d over 3 is 56h each.
out="$(render \
  --set controlplane.observability.graylog.retentionPeriod=7d \
  --set-string controlplane.observability.graylog.maxNumberIndex=3)"
[[ "$(graylog_env "$out" GRAYLOG_ELASTICSEARCH_MAX_TIME_PER_INDEX)" == "56h" ]] ||
  fail "7d over 3 indices gives $(graylog_env "$out" GRAYLOG_ELASTICSEARCH_MAX_TIME_PER_INDEX) per index, want 56h"

# Hours and weeks are accepted: 2w over 7 indices is 48h each.
out="$(render \
  --set controlplane.observability.graylog.retentionPeriod=2w \
  --set-string controlplane.observability.graylog.maxNumberIndex=7)"
[[ "$(graylog_env "$out" GRAYLOG_ELASTICSEARCH_MAX_TIME_PER_INDEX)" == "48h" ]] ||
  fail "2w over 7 indices gives $(graylog_env "$out" GRAYLOG_ELASTICSEARCH_MAX_TIME_PER_INDEX) per index, want 48h"

# A period the chart cannot read is refused rather than rendered.
if render --set controlplane.observability.graylog.retentionPeriod="7 days" >/dev/null 2>&1; then
  fail "retentionPeriod=\"7 days\" rendered, want a render failure"
fi

# A period shorter than one hour per index is refused.
if render \
  --set controlplane.observability.graylog.retentionPeriod=12h \
  --set-string controlplane.observability.graylog.maxNumberIndex=24 >/dev/null 2>&1; then
  fail "12h over 24 indices rendered, want a render failure"
fi

# Graylog is sized for the storage nodes' SPDK logs by default: 4 CPUs, a 3g heap
# within a 6Gi limit, more processing threads, and its journal on a volume.
out="$(render --set controlplane.storageclass.name=gp3)"
[[ "$(container "$out" graylog resources.limits.cpu)" == "4" ]] ||
  fail "graylog cpu limit is $(container "$out" graylog resources.limits.cpu), want 4"
[[ "$(container "$out" graylog resources.limits.memory)" == "6Gi" ]] ||
  fail "graylog memory limit is $(container "$out" graylog resources.limits.memory), want 6Gi"
[[ "$(graylog_env "$out" GRAYLOG_SERVER_JAVA_OPTS)" == "-Xms3g -Xmx3g -XX:+UseG1GC" ]] ||
  fail "graylog java opts are $(graylog_env "$out" GRAYLOG_SERVER_JAVA_OPTS), want a 3g heap"
[[ "$(graylog_env "$out" GRAYLOG_PROCESSBUFFER_PROCESSORS)" == "4" ]] ||
  fail "graylog processbuffer processors are $(graylog_env "$out" GRAYLOG_PROCESSBUFFER_PROCESSORS), want 4"
[[ "$(graylog_env "$out" GRAYLOG_MESSAGE_JOURNAL_MAX_SIZE)" == "15gb" ]] ||
  fail "graylog journal max size is $(graylog_env "$out" GRAYLOG_MESSAGE_JOURNAL_MAX_SIZE), want 15gb"
journal_claim="$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-graylog") | .spec.template.spec.volumes[] | select(.name == "simplyblock-graylog-journal") | .persistentVolumeClaim.claimName')"
[[ "$journal_claim" == "simplyblock-graylog-journal" ]] ||
  fail "graylog journal volume claim is $journal_claim, want simplyblock-graylog-journal"
[[ "$(query "$out" 'select(.kind == "PersistentVolumeClaim" and .metadata.name == "simplyblock-graylog-journal") | .spec.storageClassName')" == "gp3" ]] ||
  fail "graylog journal claim does not use controlplane.storageclass.name"
# The journal volume is ReadWriteOnce, so the old pod goes before the new one
# starts. A rolling update with no surge does that and, unlike Recreate, takes
# over the rollingUpdate an earlier release's default left on the Deployment.
graylog="$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-graylog")')"
[[ "$(query "$graylog" '.spec.strategy.type + " " + (.spec.strategy.rollingUpdate.maxSurge | tostring) + " " + (.spec.strategy.rollingUpdate.maxUnavailable | tostring)')" == "RollingUpdate 0 1" ]] ||
  fail "graylog with a journal volume rolls with $(query "$graylog" '.spec.strategy'), want RollingUpdate with maxSurge 0 and maxUnavailable 1"

# Each sizing value reaches the container.
out="$(render   --set controlplane.observability.graylog.resources.limits.cpu=8   --set controlplane.observability.graylog.heapSize=6g   --set controlplane.observability.graylog.outputBatchSize=1000)"
[[ "$(container "$out" graylog resources.limits.cpu)" == "8" ]] ||
  fail "graylog cpu limit is $(container "$out" graylog resources.limits.cpu), want 8"
[[ "$(graylog_env "$out" GRAYLOG_SERVER_JAVA_OPTS)" == "-Xms6g -Xmx6g -XX:+UseG1GC" ]] ||
  fail "graylog java opts are $(graylog_env "$out" GRAYLOG_SERVER_JAVA_OPTS), want a 6g heap"
[[ "$(graylog_env "$out" GRAYLOG_OUTPUT_BATCH_SIZE)" == "1000" ]] ||
  fail "graylog output batch size is $(graylog_env "$out" GRAYLOG_OUTPUT_BATCH_SIZE), want 1000"

# Without journal persistence: an emptyDir, no claim, the default rollout.
out="$(render --set controlplane.observability.graylog.journal.persistence=false)"
[[ "$(query "$out" 'select(.kind == "PersistentVolumeClaim" and .metadata.name == "simplyblock-graylog-journal") | .metadata.name')" == "unset" ]] ||
  fail "graylog journal claim rendered with persistence off"
[[ "$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-graylog") | .spec.template.spec.volumes[] | select(.name == "simplyblock-graylog-journal") | has("emptyDir")')" == "true" ]] ||
  fail "graylog journal is not an emptyDir with persistence off"
[[ "$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-graylog") | .spec.strategy.type')" == "unset" ]] ||
  fail "graylog without a journal volume sets a rollout strategy"

# Grafana reads its provisioned datasource only at start, so its pod template
# carries the checksum of the ConfigMap file and rolls when the datasource changes.
out="$(render)"
[[ "$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-grafana") | .spec.template.metadata.annotations["checksum/config"]')" == \
  "$(query "$out" 'select(.kind == "DaemonSet" and .metadata.name == "simplyblock-fluent-bit") | .spec.template.metadata.annotations["checksum/config"]')" ]] ||
  fail "grafana does not roll when its datasource ConfigMap changes"
[[ "$(query "$out" 'select(.kind == "Deployment" and .metadata.name == "simplyblock-grafana") | .spec.template.metadata.annotations["checksum/config"]')" != "unset" ]] ||
  fail "grafana pod template has no checksum/config annotation"

# The dashboards can be installed for a Grafana the cluster already runs,
# without the stack. The FoundationDB one is left out: its exporter runs only
# with the stack.
dashboards() {
  query "$1" 'select(.kind == "ConfigMap" and .metadata.labels.grafana_dashboard == "1") | .metadata.name' |
    sed 's/^simplyblock-grafana-dashboard-//' | sort | paste -sd' ' -
}
stack_on="$(render)"
[[ "$(dashboards "$stack_on")" == "cluster devices fdb lvols nodes operator pools" ]] ||
  fail "the stack installs the dashboards: $(dashboards "$stack_on"), want all seven"
stack_off="$(render --set controlplane.observability.enabled=false)"
[[ "$(dashboards "$stack_off")" == "unset" ]] ||
  fail "dashboards are installed by default: $(dashboards "$stack_off")"
out="$(render --set controlplane.observability.enabled=false --set controlplane.observability.dashboards.enabled=true)"
[[ "$(dashboards "$out")" == "cluster devices lvols nodes operator pools" ]] ||
  fail "dashboards.enabled without the stack installs: $(dashboards "$out"), want all but fdb"
objects() { query "$1" 'select(.kind != null and .metadata.labels.grafana_dashboard != "1") | .kind + "/" + .metadata.name' | sort; }
[[ "$(objects "$out")" == "$(objects "$stack_off")" ]] ||
  fail "dashboards.enabled installs more than dashboards: $(diff <(objects "$stack_off") <(objects "$out"))"

# Another Grafana does not have the bundled one's datasource, so every
# dashboard reads the one picked in its own datasource variable.
for name in cluster devices lvols nodes operator pools; do
  json="$(query "$stack_on" "select(.metadata.name == \"simplyblock-grafana-dashboard-$name\") | .data[]")"
  sources="$(jq -r '[.. | objects | .datasource? | objects | select(.type == "prometheus") | .uid] | unique | join(" ")' <<<"$json")"
  [[ "$sources" == '${datasource}' ]] || fail "$name reads the datasources $sources, want \${datasource}"
  [[ "$(jq -r '.templating.list[0] | .name + " " + .type + " " + (.query | tostring)' <<<"$json")" == "datasource datasource prometheus" ]] ||
    fail "$name does not list a Prometheus datasource variable first"
done

if [[ "$failures" -gt 0 ]]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "observability values: all cases pass"
