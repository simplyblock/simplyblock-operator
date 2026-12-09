#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for controlplane.name: the ControlPlane the chart's bootstrap
# ConfigMap carries is named by it, and defaults to simplyblock.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# bootstrap_name prints the name of the ControlPlane in the bootstrap ConfigMap.
bootstrap_name() {
  helm template sb "$CHART" --namespace simplyblock --api-versions cert-manager.io/v1 "$@" |
    "$YQ" -N 'select(.kind == "ConfigMap" and .metadata.name == "simplyblock-bootstrap-objects")
      | .data["controlplane.yaml"]' |
    "$YQ" -N '.metadata.name'
}

expect() {
  local name="$1" got="$2" want="$3"
  if [[ "$got" != "$want" ]]; then
    fail "$name: got '$got', want '$want'"
  fi
}

expect "the default name is simplyblock" "$(bootstrap_name)" "simplyblock"
expect "controlplane.name names the ControlPlane" \
  "$(bootstrap_name --set controlplane.name=production)" "production"
expect "a managed profile is named the same way" \
  "$(bootstrap_name --set deployment.profile=managed --set controlplane.name=production \
    --set controlplane.managed.endpoint=https://hub.example.com:5000)" "production"

if ((failures > 0)); then
  echo "$failures case(s) failed"
  exit 1
fi
echo "all controlplane.name cases passed"
