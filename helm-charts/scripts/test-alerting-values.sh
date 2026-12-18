#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for controlplane.alerting: each case renders the chart with
# `helm template` and checks the ControlPlane it hands the operator, and the
# Secrets it writes for credentials given inline.
#
# A receiver's credential is either a Secret reference ({name, key}), passed to
# the ControlPlane as it is, or the value itself, which the chart writes into a
# Secret of its own and references. The value is what makes a one-line
# `--set` install deliver alerts; it must never reach the ControlPlane.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

render() {
  helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@"
}

# controlplane prints the ControlPlane the bootstrap ConfigMap carries.
controlplane() {
  "$YQ" -N 'select(.kind == "ConfigMap" and .metadata.name == "simplyblock-bootstrap-objects") | .data["controlplane.yaml"]' <<<"$1"
}

# alerting prints one field of the ControlPlane's alerting block, or "unset".
alerting() {
  local out
  out="$("$YQ" -N ".spec.source.local.alerting$2" <<<"$(controlplane "$1")")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

# secret prints one decoded key of a rendered Secret, or "unset".
secret() {
  local out
  out="$("$YQ" -N "select(.kind == \"Secret\" and .metadata.name == \"$2\") | .stringData[\"$3\"]" <<<"$1")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

# By default the ControlPlane carries no alerting block and the chart writes
# no receiver Secret.
out="$(render)"
[[ "$(alerting "$out" "")" == "unset" ]] ||
  fail "the default ControlPlane carries alerting $(alerting "$out" "")"
[[ -z "$("$YQ" -N 'select(.kind == "Secret" and .metadata.name == "simplyblock-alert-receiver-*") | .metadata.name' <<<"$out")" ]] ||
  fail "the default install writes a receiver Secret"

# The configuration Secret still reaches the ControlPlane.
out="$(render --set controlplane.alerting.configSecret=my-alertmanager)"
[[ "$(alerting "$out" ".configSecretRef.name")" == "my-alertmanager" ]] ||
  fail "configSecretRef is $(alerting "$out" ".configSecretRef.name"), want my-alertmanager"
[[ "$(alerting "$out" ".receivers")" == "unset" ]] ||
  fail "a configuration Secret alone writes receivers $(alerting "$out" ".receivers")"

# A Slack webhook given inline is written to a Secret the chart owns, and the
# ControlPlane names that Secret, never the URL.
url="https://hooks.slack.com/services/T0/B0/secret"
out="$(render \
  --set 'controlplane.alerting.receivers[0].name=oncall' \
  --set 'controlplane.alerting.receivers[0].severities[0]=critical' \
  --set 'controlplane.alerting.receivers[0].slack.channel=#storage' \
  --set "controlplane.alerting.receivers[0].slack.webhookURL=$url")"
[[ "$(alerting "$out" ".receivers[0].name")" == "oncall" ]] ||
  fail "receiver name is $(alerting "$out" ".receivers[0].name"), want oncall"
[[ "$(alerting "$out" ".receivers[0].severities[0]")" == "critical" ]] ||
  fail "receiver severities are $(alerting "$out" ".receivers[0].severities")"
[[ "$(alerting "$out" ".receivers[0].slack.channel")" == "#storage" ]] ||
  fail "slack channel is $(alerting "$out" ".receivers[0].slack.channel"), want #storage"
[[ "$(alerting "$out" ".receivers[0].slack.webhookURL.name")" == "simplyblock-alert-receiver-oncall" ]] ||
  fail "slack webhookURL names $(alerting "$out" ".receivers[0].slack.webhookURL"), want the chart's Secret"
[[ "$(alerting "$out" ".receivers[0].slack.webhookURL.key")" == "webhookURL" ]] ||
  fail "slack webhookURL key is $(alerting "$out" ".receivers[0].slack.webhookURL.key"), want webhookURL"
[[ "$(secret "$out" simplyblock-alert-receiver-oncall webhookURL)" == "$url" ]] ||
  fail "the receiver Secret holds $(secret "$out" simplyblock-alert-receiver-oncall webhookURL), want the webhook URL"
grep -q "hooks.slack.com" <<<"$(controlplane "$out")" &&
  fail "the webhook URL is written into the ControlPlane"

# A Secret reference is passed through, and the chart writes no Secret for it.
out="$(render \
  --set 'controlplane.alerting.receivers[0].name=teams' \
  --set 'controlplane.alerting.receivers[0].msteams.webhookURL.name=teams-webhook' \
  --set 'controlplane.alerting.receivers[0].msteams.webhookURL.key=url')"
[[ "$(alerting "$out" ".receivers[0].msteams.webhookURL.name")/$(alerting "$out" ".receivers[0].msteams.webhookURL.key")" == "teams-webhook/url" ]] ||
  fail "msteams webhookURL is $(alerting "$out" ".receivers[0].msteams.webhookURL"), want teams-webhook/url"
[[ -z "$("$YQ" -N 'select(.kind == "Secret" and .metadata.name == "simplyblock-alert-receiver-teams") | .metadata.name' <<<"$out")" ]] ||
  fail "a receiver that references its own Secret got one from the chart"

# Each channel's credential is handled the same way: email's password,
# PagerDuty's routing key, and a webhook's URL.
out="$(render \
  --set 'controlplane.alerting.receivers[0].name=mail' \
  --set 'controlplane.alerting.receivers[0].email.to=storage@example.com' \
  --set 'controlplane.alerting.receivers[0].email.from=alerts@example.com' \
  --set 'controlplane.alerting.receivers[0].email.smarthost=smtp.example.com:587' \
  --set 'controlplane.alerting.receivers[0].email.authUsername=alerts' \
  --set 'controlplane.alerting.receivers[0].email.authPassword=hunter2' \
  --set 'controlplane.alerting.receivers[1].name=pd' \
  --set 'controlplane.alerting.receivers[1].pagerduty.routingKey=R0UT1NG' \
  --set 'controlplane.alerting.receivers[2].name=hook' \
  --set 'controlplane.alerting.receivers[2].webhook.url=https://example.com/hook?token=t')"
[[ "$(alerting "$out" ".receivers[0].email.smarthost")" == "smtp.example.com:587" ]] ||
  fail "email smarthost is $(alerting "$out" ".receivers[0].email.smarthost")"
[[ "$(alerting "$out" ".receivers[0].email.authPassword.name")" == "simplyblock-alert-receiver-mail" ]] ||
  fail "email authPassword is $(alerting "$out" ".receivers[0].email.authPassword"), want the chart's Secret"
[[ "$(secret "$out" simplyblock-alert-receiver-mail authPassword)" == "hunter2" ]] ||
  fail "the mail Secret holds $(secret "$out" simplyblock-alert-receiver-mail authPassword)"
[[ "$(alerting "$out" ".receivers[1].pagerduty.routingKey.key")" == "routingKey" ]] ||
  fail "pagerduty routingKey is $(alerting "$out" ".receivers[1].pagerduty.routingKey")"
[[ "$(secret "$out" simplyblock-alert-receiver-pd routingKey)" == "R0UT1NG" ]] ||
  fail "the PagerDuty Secret holds $(secret "$out" simplyblock-alert-receiver-pd routingKey)"
[[ "$(alerting "$out" ".receivers[2].webhook.url.name")" == "simplyblock-alert-receiver-hook" ]] ||
  fail "webhook url is $(alerting "$out" ".receivers[2].webhook.url")"
[[ "$(secret "$out" simplyblock-alert-receiver-hook url)" == "https://example.com/hook?token=t" ]] ||
  fail "the webhook Secret holds $(secret "$out" simplyblock-alert-receiver-hook url)"

# Email without authentication carries no password at all.
out="$(render \
  --set 'controlplane.alerting.receivers[0].name=relay' \
  --set 'controlplane.alerting.receivers[0].email.to=storage@example.com' \
  --set 'controlplane.alerting.receivers[0].email.from=alerts@example.com' \
  --set 'controlplane.alerting.receivers[0].email.smarthost=relay:25')"
[[ "$(alerting "$out" ".receivers[0].email.authPassword")" == "unset" ]] ||
  fail "email without a password carries authPassword $(alerting "$out" ".receivers[0].email.authPassword")"

# A receiver whose required credential is missing is refused at render, not
# when the operator applies the ControlPlane long after the install returned.
if render \
  --set 'controlplane.alerting.receivers[0].name=oncall' \
  --set 'controlplane.alerting.receivers[0].slack.channel=#storage' >/dev/null 2>&1; then
  fail "a Slack receiver without a webhook rendered, want a render failure"
fi

# Receivers and the configuration Secret are written together.
out="$(render \
  --set controlplane.alerting.configSecret=my-alertmanager \
  --set 'controlplane.alerting.receivers[0].name=pd' \
  --set 'controlplane.alerting.receivers[0].pagerduty.routingKey=R0UT1NG')"
[[ "$(alerting "$out" ".configSecretRef.name")/$(alerting "$out" ".receivers[0].name")" == "my-alertmanager/pd" ]] ||
  fail "configSecret and receivers together give $(alerting "$out" "")"

# The managed profile installs no Alertmanager, so it gets no receiver Secret.
out="$(render --set deployment.profile=managed \
  --set controlplane.managed.endpoint=https://cp.example.com \
  --set controlplane.managed.credentialsSecretRef=cp-token \
  --set 'controlplane.alerting.receivers[0].name=pd' \
  --set 'controlplane.alerting.receivers[0].pagerduty.routingKey=R0UT1NG' 2>/dev/null || true)"
[[ -z "$("$YQ" -N 'select(.kind == "Secret" and .metadata.name == "simplyblock-alert-receiver-pd") | .metadata.name' <<<"$out")" ]] ||
  fail "the managed profile writes a receiver Secret"

if [[ $failures -gt 0 ]]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "alerting values: ok"
