#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Stamps the operator chart's values.yaml with the chart version and writes
# files/values-defaults.yaml, the copy of values.yaml the chart's upgrade guards
# read the defaults from. For the repository's own chart it also writes the copy
# simplyblock-upgrade embeds (operator/internal/upgrade/release/chart-defaults.yaml),
# which the release upgrade's prepare check compares the deployed chart's
# defaults against. With --check it writes nothing and fails on drift.
#
# A template cannot read the chart's values.yaml: Helm loads it as the defaults
# and leaves it out of .Files, so the guards in templates/validate-values.yaml
# read this copy instead. `make helm-sync` runs this script, and so does the
# release stamp, so a packaged chart carries a copy of its stamped values.
#
# The version defaults to Chart.yaml's. The release stamp passes the version it
# packages the chart as, which `helm package --version` sets and Chart.yaml
# does not carry.
set -euo pipefail

usage() {
  echo "usage: $(basename "$0") [--check] <chart-dir> [version]" >&2
  exit 2
}

check=false
if [ "${1:-}" = "--check" ]; then
  check=true
  shift
fi
[ "$#" -ge 1 ] && [ "$#" -le 2 ] || usage

CHART="$1"
VERSION="${2:-}"
VALUES="$CHART/values.yaml"
COPY="$CHART/files/values-defaults.yaml"

# The binary's copy belongs to the repository's chart alone: a chart copied
# elsewhere, as the stamp's test does, has no operator beside it.
REPO="$(cd "$(dirname "$0")/../.." && pwd)"
EMBEDDED=""
if [ "$(cd "$CHART" && pwd)" = "$REPO/helm-charts/charts/simplyblock-operator" ] &&
  [ -d "$REPO/operator/internal/upgrade/release" ]; then
  EMBEDDED="$REPO/operator/internal/upgrade/release/chart-defaults.yaml"
fi

if [ -z "$VERSION" ]; then
  VERSION="$(sed -nE 's/^version:[[:space:]]*"?([^"[:space:]]+)"?.*/\1/p' "$CHART/Chart.yaml")"
fi
if [ -z "$VERSION" ]; then
  echo "$(basename "$0"): no version in $CHART/Chart.yaml" >&2
  exit 1
fi

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# An anchored line rewrite rather than a yq edit: yq drops every blank line in
# the file it writes, and values.yaml is documentation a user reads.
awk -v version="$VERSION" '
  /^chartDefaultsVersion:/ { print "chartDefaultsVersion: \"" version "\""; found = 1; next }
  { print }
  END { if (!found) exit 3 }
' "$VALUES" >"$WORK/values.yaml" || {
  echo "$(basename "$0"): $VALUES has no top-level chartDefaultsVersion to stamp" >&2
  exit 1
}

# The copy opens with values.yaml's license block, the comment lines above its
# first document, so the license leads the generated file as it leads the
# source. The generated-file notice follows it.
license_lines="$(awk '/^#/ { n++; next } { exit } END { print n + 0 }' "$WORK/values.yaml")"
{
  head -n "$license_lines" "$WORK/values.yaml"
  echo "# This file is generated from values.yaml by helm-charts/scripts/sync-chart-defaults.sh;"
  echo "# do not edit it by hand: edit values.yaml and run \`make helm-sync\`. The upgrade guards"
  echo "# in templates/validate-values.yaml read the chart's defaults here, because Helm keeps"
  echo "# values.yaml out of what a template can read."
  tail -n "+$((license_lines + 1))" "$WORK/values.yaml"
} >"$WORK/values-defaults.yaml"

{
  head -n "$license_lines" "$WORK/values.yaml"
  echo "# This file is generated from the operator chart's values.yaml by"
  echo "# helm-charts/scripts/sync-chart-defaults.sh; do not edit it by hand: edit values.yaml"
  echo "# and run \`make helm-sync\`. simplyblock-upgrade embeds it as the target chart's"
  echo "# defaults, for a prepare stage that runs before Helm has recorded the upgrade."
  tail -n "+$((license_lines + 1))" "$WORK/values.yaml"
} >"$WORK/chart-defaults.yaml"

if $check; then
  drift=false
  if ! diff -q <(tr -d '\r' <"$VALUES") "$WORK/values.yaml" >/dev/null; then
    echo "$(basename "$0"): $VALUES is not stamped with chartDefaultsVersion \"$VERSION\"" >&2
    drift=true
  fi
  if [ ! -f "$COPY" ] || ! diff -q <(tr -d '\r' <"$COPY") "$WORK/values-defaults.yaml" >/dev/null; then
    echo "$(basename "$0"): $COPY is not a copy of $VALUES" >&2
    drift=true
  fi
  if [ -n "$EMBEDDED" ] && { [ ! -f "$EMBEDDED" ] ||
    ! diff -q <(tr -d '\r' <"$EMBEDDED") "$WORK/chart-defaults.yaml" >/dev/null; }; then
    echo "$(basename "$0"): $EMBEDDED is not a copy of $VALUES" >&2
    drift=true
  fi
  if $drift; then
    echo "Run \`make helm-sync\` and commit the result." >&2
    exit 1
  fi
  exit 0
fi

mkdir -p "$CHART/files"
cp "$WORK/values.yaml" "$VALUES"
cp "$WORK/values-defaults.yaml" "$COPY"
if [ -n "$EMBEDDED" ]; then
  cp "$WORK/chart-defaults.yaml" "$EMBEDDED"
fi
echo "Stamped $VALUES with chartDefaultsVersion \"$VERSION\" and wrote $COPY${EMBEDDED:+ and $EMBEDDED}"
