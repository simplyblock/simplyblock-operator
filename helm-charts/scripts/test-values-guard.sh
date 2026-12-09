#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for the chart's two guards against an upgrade that loses the
# release's values (templates/validate-values.yaml): each case renders the
# chart with `helm template` and checks whether the render is refused.
#
# The stale-defaults guard catches `--reuse-values`, and a values file copied
# whole from an older chart. Either one lays the release's values over the
# defaults of the chart it was installed with rather than the new one, so new
# keys are missing and changed defaults, image tags among them, stay at the old
# release.
#
# The dropped-values guard catches an upgrade that passes no values at all,
# which resets every value the release set to the chart's default. It compares
# the values that differ from the defaults with the record the previous release
# left. That record is read with `lookup`, which a render without a cluster
# cannot answer, so a copy of the chart answers it from a file instead.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
HELM="${HELM:-helm}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

COPY="$WORK/chart"
cp -R "$CHART" "$COPY"
cat >"$COPY/templates/_values_guard_previous.tpl" <<'EOF'
{{- define "simplyblock.valuesGuard.previous" -}}
{{- .Files.Get "previous-record.json" -}}
{{- end -}}
EOF

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

render() {
  local chart="$1"
  shift
  "$HELM" template sb "$chart" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@" 2>&1
}

# accepts expects the render to succeed.
accepts() {
  local name="$1" chart="$2" out
  shift 2
  if ! out="$(render "$chart" "$@")"; then
    fail "$name: the render was refused: $(grep -m1 -i 'error' <<<"$out")"
  fi
}

# refuses expects the render to fail, with every given text in its message.
refuses() {
  local name="$1" chart="$2" out want
  shift 2
  local wants=()
  while [[ "$1" != "--" ]]; do
    wants+=("$1")
    shift
  done
  shift
  if out="$(render "$chart" "$@")"; then
    fail "$name: the render was accepted"
    return
  fi
  for want in "${wants[@]}"; do
    grep -qF -- "$want" <<<"$out" || fail "$name: the message does not name '$want': $out"
  done
}

# record renders an install and keeps the record it leaves as the previous
# release's, for the copy to answer the next render's lookup with.
record() {
  render "$COPY" --show-only templates/validate-values.yaml "$@" |
    awk '/^  overrides\.json: [|]/ { on = 1; next } on && /^    / { sub(/^    /, ""); print; next } { on = 0 }' \
      >"$COPY/previous-record.json" || true
}

no_record() { rm -f "$COPY/previous-record.json"; }

values=(--set image.operator.tag=custom --set discovery.nodeSelector.zone=a)

# --- the stale-defaults guard ---------------------------------------------

accepts "the chart's own defaults carry its version" "$CHART"

refuses "defaults stamped by an older chart are refused" "$CHART" \
  "26.3.0" "--reset-then-reuse-values" "chartDefaultsVersion" -- \
  --set chartDefaultsVersion=26.3.0

refuses "defaults from a chart that stamped none are refused" "$CHART" \
  "--reset-then-reuse-values" -- \
  --set chartDefaultsVersion=null

# --- the dropped-values guard ---------------------------------------------

record "${values[@]}"
grep -qF '["image","operator","tag"]' "$COPY/previous-record.json" ||
  fail "an install records the values it sets: $(cat "$COPY/previous-record.json")"
grep -qF '["discovery","nodeSelector","zone"]' "$COPY/previous-record.json" ||
  fail "an install records an entry of a map that defaults to empty: $(cat "$COPY/previous-record.json")"
if grep -qF '"chartDefaultsVersion"' "$COPY/previous-record.json"; then
  fail "the record holds the defaults stamp, which is the chart's and not the release's"
fi

accepts "an upgrade passing the same values again is accepted" "$COPY" --is-upgrade "${values[@]}"

accepts "an upgrade changing a value is accepted" "$COPY" --is-upgrade \
  --set image.operator.tag=other --set discovery.nodeSelector.zone=b

refuses "an upgrade passing no values is refused, naming what it drops" "$COPY" \
  "image.operator.tag" "discovery.nodeSelector.zone" "--reset-then-reuse-values" "upgrade.allowDroppedValues" -- \
  --is-upgrade --set upgrade.enabled=true

accepts "dropping values on purpose is accepted" "$COPY" --is-upgrade \
  --set upgrade.allowDroppedValues=true

record --set upgrade.allowDroppedValues=true
if grep -qF 'allowDroppedValues' "$COPY/previous-record.json"; then
  fail "the record holds upgrade.allowDroppedValues, so the next upgrade without it would be refused"
fi

# A value the new chart no longer has was removed on purpose, as the upgrade
# notes of that release tell the reader to.
printf '%s\n' '[["driver","pnfs","mds","stateSize"]]' >"$COPY/previous-record.json"
accepts "dropping a value the chart no longer has is accepted" "$COPY" --is-upgrade

# --- a release that left no record ------------------------------------------

no_record
refuses "an upgrade passing no values over a release without a record is refused" "$COPY" \
  "--reset-then-reuse-values" "upgrade.allowDroppedValues" -- \
  --is-upgrade --set upgrade.enabled=true

accepts "an upgrade passing values over a release without a record is accepted" "$COPY" \
  --is-upgrade "${values[@]}"

accepts "an install passing no values is accepted" "$COPY"

if ((failures > 0)); then
  echo "$failures values guard case(s) failed"
  exit 1
fi
echo "All values guard cases passed."
