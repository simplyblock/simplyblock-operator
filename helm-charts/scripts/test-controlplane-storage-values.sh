#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral test for controlplane.localStorage: the chart renders the
# ControlPlane into the bootstrap ConfigMap, and the reserve and the volume
# encryption have to reach it. Scenarios U-97, U-175, U-202, and U-219 of
# operator/docs/tests/test-plan-controlplane-storage.md.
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

# localStorage renders the chart and prints the field of the ControlPlane's
# spec.source.local.localStorage named by its first argument, or "unset" when
# it carries none. The remaining arguments go to `helm template`.
localStorage() {
  local field="$1" out
  shift
  out="$(helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@" |
    "$YQ" -N 'select(.kind == "ConfigMap" and .metadata.name == "simplyblock-bootstrap-objects") | .data["controlplane.yaml"]' |
    "$YQ" -N ".spec.source.local.localStorage.$field")"
  if [[ -z "$out" || "$out" == "null" ]]; then
    out="unset"
  fi
  echo "$out"
}

reserve() { localStorage reservePercent "$@"; }

got="$(reserve)"
[[ "$got" == "15" ]] || fail "the default renders reservePercent $got, want 15"

got="$(reserve --set controlplane.localStorage.reservePercent=30)"
[[ "$got" == "30" ]] || fail "an override of 30 renders reservePercent $got"

got="$(reserve --set controlplane.localStorage.reservePercent=0)"
[[ "$got" == "0" ]] || fail "an override of 0 renders reservePercent $got"

got="$(localStorage encryption)"
[[ "$got" == "unset" ]] || fail "the default renders encryption $got, want none"

got="$(localStorage encryption.keyStore --set controlplane.localStorage.encryption.keyStore=Secret)"
[[ "$got" == "Secret" ]] || fail "keyStore Secret renders $got"

# A public key's length: 1624 base64 characters.
KEY="$(printf 'A%.0s' {1..1622})=="
got="$(localStorage encryption.recoveryKey --set controlplane.localStorage.encryption.keyStore=Secret \
  --set controlplane.localStorage.encryption.recoveryKey="$KEY")"
[[ "$got" == "$KEY" ]] || fail "a 1624-character recoveryKey renders $got"

got="$(localStorage encryption.recoveryKey --set controlplane.localStorage.encryption.keyStore=Secret)"
[[ "$got" == "unset" ]] || fail "an unset recoveryKey renders $got"

if helm template sb "$CHART" --namespace simplyblock --api-versions cert-manager.io/v1 \
  --set controlplane.localStorage.encryption.recoveryKey=QUJDRA== >/dev/null 2>&1; then
  fail "a recoveryKey without a keyStore rendered"
fi

if helm template sb "$CHART" --namespace simplyblock --api-versions cert-manager.io/v1 \
  --set controlplane.localStorage.encryption.keyStore=Secret \
  --set controlplane.localStorage.encryption.recoveryKey=QUJDRA== >/dev/null 2>&1; then
  fail "a recoveryKey shorter than a public key rendered"
fi

KMIP=(--set controlplane.localStorage.encryption.kmip.endpoint=kmip.example.com:5696
  --set controlplane.localStorage.encryption.kmip.credentialsSecretRef.name=kmip-client)

got="$(localStorage encryption.kmip.endpoint --set controlplane.localStorage.encryption.keyStore=KMIP "${KMIP[@]}")"
[[ "$got" == "kmip.example.com:5696" ]] || fail "kmip.endpoint renders $got"

got="$(localStorage encryption.kmip.credentialsSecretRef.name \
  --set controlplane.localStorage.encryption.keyStore=KMIP "${KMIP[@]}")"
[[ "$got" == "kmip-client" ]] || fail "kmip.credentialsSecretRef renders $got"

got="$(localStorage encryption.kmip.keyName --set controlplane.localStorage.encryption.keyStore=KMIP "${KMIP[@]}" \
  --set controlplane.localStorage.encryption.kmip.keyName=cp-kek)"
[[ "$got" == "cp-kek" ]] || fail "kmip.keyName renders $got"

got="$(localStorage encryption.kmip.keyExchange --set controlplane.localStorage.encryption.keyStore=KMIP "${KMIP[@]}" \
  --set controlplane.localStorage.encryption.kmip.keyExchange=PostQuantumRequired)"
[[ "$got" == "PostQuantumRequired" ]] || fail "kmip.keyExchange renders $got"

# kmip stays beside the Secret store, for the volumes the KMIP store wrapped.
got="$(localStorage encryption.kmip.endpoint --set controlplane.localStorage.encryption.keyStore=Secret "${KMIP[@]}")"
[[ "$got" == "kmip.example.com:5696" ]] || fail "kmip beside keyStore Secret renders $got"

got="$(localStorage encryption.kmip --set controlplane.localStorage.encryption.keyStore=Secret)"
[[ "$got" == "unset" ]] || fail "an unset kmip renders $got"

# A kmip block lacking either field renders a ControlPlane the API server
# refuses, whichever store new volumes use.
for store in KMIP Secret; do
  for missing in endpoint credentialsSecretRef.name; do
    if helm template sb "$CHART" --namespace simplyblock --api-versions cert-manager.io/v1 \
      --set controlplane.localStorage.encryption.keyStore=$store "${KMIP[@]}" \
      --set controlplane.localStorage.encryption.kmip.$missing= >/dev/null 2>&1; then
      fail "keyStore $store with a kmip block without kmip.$missing rendered"
    fi
  done
done

if helm template sb "$CHART" --namespace simplyblock --api-versions cert-manager.io/v1 "${KMIP[@]}" >/dev/null 2>&1; then
  fail "a kmip block without a keyStore rendered"
fi

if ((failures > 0)); then
  echo "$failures controlplane.localStorage case(s) failed"
  exit 1
fi
echo "controlplane.localStorage values: all cases passed"
