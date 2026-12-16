#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for how the chart renders TLS against a cluster with and
# without cert-manager: each case renders the chart with `helm template`, with
# or without `--api-versions cert-manager.io/v1`, and checks whether the render
# succeeds, which cert-manager objects it carries, and how the operator
# Deployment gets its webhook certificate.
#
# Regression: #1161. The operator installs cert-manager itself when the
# ControlPlane allows it (controlplane.local.prerequisites.installCertManager),
# but the chart refused to render wherever cert-manager.io/v1 was not served, so
# the install that would have brought cert-manager never started.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

SERVED=(--api-versions cert-manager.io/v1)
MANAGED=(--set deployment.profile=managed --set controlplane.managed.endpoint=https://cp.example.com)
CONTROL_CENTER=(--set controlCenter.enabled=true)
NO_INSTALL=(--set controlplane.local.prerequisites.installCertManager=false)

# render prints the manifest, or the error of a refused render on the same
# stream, and returns Helm's status.
render() {
  helm template sb "$CHART" --namespace simplyblock "$@" 2>&1
}

# certificates prints the name of every cert-manager Certificate the release
# renders, one per line, sorted.
certificates() {
  "$YQ" -N 'select(.apiVersion == "cert-manager.io/v1" and .kind == "Certificate") | .metadata.name' <<<"$1" |
    grep -v '^---$' | sort | paste -sd, -
}

# cert_manager_objects counts every document of the cert-manager.io group.
cert_manager_objects() {
  "$YQ" -N 'select(.apiVersion == "cert-manager.io/v1") | .kind' <<<"$1" | grep -cv '^---$' || true
}

# operator_env prints the value of one environment variable of the operator
# container, or unset when the container has none.
operator_env() {
  local out
  out="$("$YQ" -N "select(.kind == \"Deployment\" and .metadata.name == \"simplyblock-operator\")
    | .spec.template.spec.containers[] | select(.name == \"manager\")
    | .env[] | select(.name == \"$2\") | .value" <<<"$1")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

# operator_has_arg reports yes when the operator container carries the argument.
operator_has_arg() {
  # The arguments are captured before grep reads them: grep -q closes the pipe at
  # its first match, and under pipefail the writer's broken pipe would fail it.
  local args
  args="$("$YQ" -N "select(.kind == \"Deployment\" and .metadata.name == \"simplyblock-operator\")
    | .spec.template.spec.containers[] | select(.name == \"manager\") | .args[]" <<<"$1")"
  if grep -qxFe "$2" <<<"$args"; then
    echo yes
  else
    echo no
  fi
}

# tls_volume_optional prints whether the operator's "tls" volume, the CA bundle
# or its client certificate, is optional: true, false, or none without one.
tls_volume_optional() {
  local out
  out="$("$YQ" -N 'select(.kind == "Deployment" and .metadata.name == "simplyblock-operator")
    | .spec.template.spec.volumes[] | select(.name == "tls") | .secret.optional' <<<"$1")"
  case "$out" in
    true) echo true ;;
    "") echo none ;;
    *) echo false ;;
  esac
}

# webhook_certs prints where the operator's webhook-certs volume comes from:
# emptyDir (cert-manager writes it through the operator) or secret/<name>
# (the self-signed rotator's Secret).
webhook_certs() {
  local volume source
  volume="$("$YQ" -N 'select(.kind == "Deployment" and .metadata.name == "simplyblock-operator")
    | .spec.template.spec.volumes[] | select(.name == "webhook-certs")' <<<"$1")"
  source="$("$YQ" -N 'del(.name) | keys | .[0]' <<<"$volume")"
  if [[ "$source" == "secret" ]]; then
    source="secret/$("$YQ" -N '.secret.secretName' <<<"$volume")"
  fi
  echo "$source"
}

expect() {
  local name="$1" got="$2" want="$3"
  if [[ "$got" != "$want" ]]; then
    fail "$name: got '$got', want '$want'"
  fi
}

# expect_render renders and fails the case when Helm refuses.
expect_render() {
  local name="$1"
  shift
  if manifest="$(render "$@")"; then
    return 0
  fi
  fail "$name: the render failed: $(grep -m1 'Error' <<<"$manifest")"
  manifest=""
  return 1
}

# expect_refusal renders and fails the case unless Helm refuses with a message
# containing want.
expect_refusal() {
  local name="$1" want="$2" out
  shift 2
  if out="$(render "$@")"; then
    fail "$name: the render succeeded, want a refusal naming '$want'"
    return
  fi
  if grep -qF "$want" <<<"$out"; then
    return
  fi
  fail "$name: the refusal does not name '$want': $(grep -m1 'Error' <<<"$out")"
}

# Clusters that serve cert-manager.

# The operator issues the CA bundle, its own client certificate, the CSI link's
# serving certificate, and the CSI plugins' client certificates itself
# (prerequisites.CAChainKeeper, driver.clientCertificates). The chart rendering
# them too made a release whose cert-manager arrived later differ from one where
# it was there first, and would make a later `helm upgrade` refuse to adopt the
# objects the operator created.
for install in true false; do
  case="served, installCertManager=$install"
  if expect_render "$case" "${SERVED[@]}" --set controlplane.local.prerequisites.installCertManager="$install"; then
    expect "$case: the chart issues no certificate the operator issues" "$(certificates "$manifest")" ""
    expect "$case: the webhook certificate comes from cert-manager" "$(operator_env "$manifest" SB_TLS_PROVIDER)" "cert-manager"
    expect "$case: the webhook certificate is written by the operator" "$(webhook_certs "$manifest")" "emptyDir"
    expect "$case: the operator keeps the CA chain" "$(operator_has_arg "$manifest" --cert-manager-ca-chain)" "yes"
  fi
done

# The managed profile has no local ControlPlane. The CA chain keeper issues the
# CA bundle and the operator's client certificate there too, so the chart
# renders neither.
for mutual in true false; do
  case="served, managed profile, mutual TLS $mutual"
  if expect_render "$case" "${SERVED[@]}" "${MANAGED[@]}" --set tls.mutual_enabled="$mutual"; then
    expect "$case: the chart issues no certificate the operator issues" "$(certificates "$manifest")" ""
    expect "$case: the operator keeps the CA chain and its certificates" \
      "$(operator_has_arg "$manifest" --cert-manager-ca-chain)" "yes"
    expect "$case: the operator starts before its certificate is issued" "$(tls_volume_optional "$manifest")" "true"
  fi
done

# The Control Center is the chart's alone, and so is its client certificate.
case="served, Control Center reading the control plane"
if expect_render "$case" "${SERVED[@]}" "${CONTROL_CENTER[@]}"; then
  expect "$case: the chart issues the Control Center's client certificate" \
    "$(certificates "$manifest")" "simplyblock-control-center-client"
fi

# Clusters that do not serve cert-manager.

# The default values: the operator installs cert-manager, so the render goes
# ahead without a single cert-manager object, and the operator starts on the
# self-signed webhook certificate, the only one it can get before cert-manager
# exists (main.go refuses SB_TLS_PROVIDER=cert-manager without it).
case="not served, installCertManager=true"
if expect_render "$case"; then
  expect "$case: no cert-manager object is rendered" "$(cert_manager_objects "$manifest")" "0"
  expect "$case: the webhook certificate is self-signed" "$(operator_env "$manifest" SB_TLS_PROVIDER)" "unset"
  expect "$case: the webhook certificate comes from the rotator's Secret" \
    "$(webhook_certs "$manifest")" "secret/webhook-server-cert"
  expect "$case: the operator keeps the CA chain once cert-manager is there" \
    "$(operator_has_arg "$manifest" --cert-manager-ca-chain)" "yes"
  bootstrap="$("$YQ" -N 'select(.kind == "ConfigMap" and .metadata.name == "simplyblock-bootstrap-objects") | .data["controlplane.yaml"]' <<<"$manifest")"
  expect "$case: the ControlPlane serves TLS" \
    "$("$YQ" -N '.spec.source.local.tls.enableTLS' <<<"$bootstrap")" "true"
  expect "$case: the ControlPlane installs cert-manager" \
    "$("$YQ" -N '.spec.source.local.prerequisites.installCertManager' <<<"$bootstrap")" "true"
fi

# The operator's pod mounts the CA bundle (mutual TLS off) or its client
# certificate (on), and only the operator issues either. A required mount would
# hold the pod, and with it the install of cert-manager, forever.
for mutual in true false; do
  case="not served, installCertManager=true, mutual TLS $mutual"
  if expect_render "$case" --set tls.mutual_enabled="$mutual"; then
    expect "$case: the operator starts before its certificate is issued" "$(tls_volume_optional "$manifest")" "true"
  fi
done

expect_refusal "not served, installCertManager=false" \
  "controlplane.local.prerequisites.installCertManager" "${NO_INSTALL[@]}"

# Nothing installs cert-manager for a release whose control plane is elsewhere.
expect_refusal "not served, managed profile" "cert-manager.io/v1 is not served" "${MANAGED[@]}"

# The Control Center's client certificate is the chart's to issue, and the chart
# cannot render a Certificate before cert-manager's CRDs exist.
expect_refusal "not served, Control Center reading the control plane" "controlCenter" "${CONTROL_CENTER[@]}"

case="not served, TLS off"
if expect_render "$case" --set tls.enabled=false "${NO_INSTALL[@]}"; then
  expect "$case: no cert-manager object is rendered" "$(cert_manager_objects "$manifest")" "0"
fi

if ((failures > 0)); then
  echo "$failures failure(s)"
  exit 1
fi
echo "all TLS and cert-manager cases pass"
