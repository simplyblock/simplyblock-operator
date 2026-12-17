#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral test for controlplane.localStorage.reservePercent: the chart
# renders the ControlPlane into the bootstrap ConfigMap, and the reserve has to
# reach it. Scenario U-97 of operator/docs/tests/test-plan-controlplane-storage.md.
#
# Zero is a legal reserve, so the case that matters beside the default is an
# explicit 0, which a template using `default` would render as 15.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# reserve renders the chart and prints the ControlPlane's reservePercent, or
# "unset" when it carries none.
reserve() {
  local out
  out="$(helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@" |
    "$YQ" -N 'select(.kind == "ConfigMap" and .metadata.name == "simplyblock-bootstrap-objects") | .data["controlplane.yaml"]' |
    "$YQ" -N '.spec.source.local.localStorage.reservePercent')"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

got="$(reserve)"
[[ "$got" == "15" ]] || fail "the default renders reservePercent $got, want 15"

got="$(reserve --set controlplane.localStorage.reservePercent=30)"
[[ "$got" == "30" ]] || fail "an override of 30 renders reservePercent $got"

got="$(reserve --set controlplane.localStorage.reservePercent=0)"
[[ "$got" == "0" ]] || fail "an override of 0 renders reservePercent $got"

if ((failures > 0)); then
  echo "$failures controlplane.localStorage case(s) failed"
  exit 1
fi
echo "controlplane.localStorage values: all cases passed"
