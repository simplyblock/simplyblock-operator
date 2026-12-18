#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for the image values the operator hands to what it deploys:
# each case renders the chart with `helm template` and checks the operator
# Deployment's environment.
#
# The rebalancer ships in the operator's image, and the operator runs it from
# its own reference (SB_OPERATOR_IMAGE). The chart has no rebalancer image to
# pin: these cases assert that it never hands the operator one, even when a
# values file from an older chart still sets image.rebalancer.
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

# operator_env prints one environment variable of the operator container, or
# unset when the container has none. The fallback is applied here rather than
# with yq's `//`, which the yq CI pins applies once per document a select
# dropped.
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

expect() {
  local name="$1" got="$2" want="$3"
  if [[ "$got" != "$want" ]]; then
    fail "$name: got '$got', want '$want'"
  fi
}

ecr=(--set image.operator.repository=public.ecr.aws/simply-block/simplyblock-operator
  --set image.operator.tag=superclusters)

manifest="$(render "${ecr[@]}")"
expect "the operator's own image is the one it is deployed from" \
  "$(operator_env "$manifest" SB_OPERATOR_IMAGE)" \
  "public.ecr.aws/simply-block/simplyblock-operator:superclusters"
expect "the operator is handed no separate rebalancer image" \
  "$(operator_env "$manifest" SIMPLYBLOCK_REBALANCER_IMAGE)" "unset"

manifest="$(render "${ecr[@]}" --set image.rebalancer.repository=registry.example.com/rebalancer \
  --set image.rebalancer.tag=v1.2.3)"
expect "an older values file's rebalancer image is not handed to the operator" \
  "$(operator_env "$manifest" SIMPLYBLOCK_REBALANCER_IMAGE)" "unset"
expect "an older values file's rebalancer image leaves the operator's own image alone" \
  "$(operator_env "$manifest" SB_OPERATOR_IMAGE)" \
  "public.ecr.aws/simply-block/simplyblock-operator:superclusters"

if ((failures > 0)); then
  echo "$failures image value case(s) failed"
  exit 1
fi
echo "All image value cases passed."
