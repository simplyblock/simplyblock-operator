#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for the hub work agent's username the chart hands the
# operator: each case renders the chart with `helm template` and checks the
# operator Deployment's arguments.
#
# The operator-managed-fields webhook admits the hub's ManifestWorks as the
# "hub" writer by that username. A hub whose work agent runs under another
# account (a hosted-mode klusterlet, a renamed agent namespace) has its role
# swap on a stretched cluster refused unless the chart can name the account.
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

# operator_arg prints the value of one --flag=value argument of the operator
# container, or unset when the container has none.
operator_arg() {
  local out
  out="$("$YQ" -N "select(.kind == \"Deployment\" and .metadata.name == \"simplyblock-operator\")
    | .spec.template.spec.containers[] | select(.name == \"manager\")
    | .args[] | select(test(\"^--$2=\")) | sub(\"^--$2=\", \"\")" <<<"$1")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

expect() {
  local name="$1" got="$2" want="$3"
  if [[ "$got" != "$want" ]]; then
    fail "$name: got '$got', want '$want'"
  fi
}

manifest="$(render)"
expect "the default names the klusterlet's work agent" \
  "$(operator_arg "$manifest" hub-work-agent-username)" \
  "system:serviceaccount:open-cluster-management-agent:klusterlet-work-sa"

manifest="$(render --set hubWorkAgent.username=system:serviceaccount:open-cluster-management-agent-hosted:klusterlet-work-sa)"
expect "a hosted-mode klusterlet's work agent is named" \
  "$(operator_arg "$manifest" hub-work-agent-username)" \
  "system:serviceaccount:open-cluster-management-agent-hosted:klusterlet-work-sa"

if ((failures > 0)); then
  echo "$failures failure(s)"
  exit 1
fi
echo "all hub work agent value cases pass"
