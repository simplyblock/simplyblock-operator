#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for stamp-release-version.sh: each case stamps a copy of the
# operator chart or the spdk-csi chart with a release tag and checks the image
# tags it wrote.
#
# The operator image is published under the release tag verbatim. The
# simplyblock image is published without the leading "v" and with a hotfix
# suffix as a fourth dotted component, so v26.3.2-1 ships simplyblock:26.3.2.1.
# A release names quay.io for every image the branch pulls from the internal
# registry, because only release builds are pushed there.
#
# Regression: 2026-10-21-stamp-simplyblock-dotted-hotfix-tag (release/26.3.2 #762)
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
CSI_CHART="$REPO/csi-driver/charts/spdk-csi/latest/spdk-csi"
STAMP="$REPO/helm-charts/scripts/stamp-release-version.sh"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq
# A pin in the caller's environment would change every case below.
unset SIMPLYBLOCK_IMAGE_TAG

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# check stamps a fresh copy of the chart with a tag and compares both image tags.
check() {
  local tag="$1" want_operator="$2" want_simplyblock="$3"
  local copy="$WORK/$tag"
  cp -R "$CHART" "$copy"
  if ! "$STAMP" "$copy" "$tag" >/dev/null; then
    fail "$tag: the stamp exited non-zero"
    return
  fi
  local operator simplyblock
  operator="$("$YQ" -r '.image.operator.tag' "$copy/values.yaml")"
  simplyblock="$("$YQ" -r '.image.simplyblock.tag' "$copy/values.yaml")"
  [[ "$operator" == "$want_operator" ]] ||
    fail "$tag: image.operator.tag is '$operator', want '$want_operator'"
  [[ "$simplyblock" == "$want_simplyblock" ]] ||
    fail "$tag: image.simplyblock.tag is '$simplyblock', want '$want_simplyblock'"
  # The Control Center image is pushed under the release tag verbatim, while
  # the chart's appVersion, its fallback, has no "v".
  # Regression: 2026-11-13-control-center-tag-without-v (v26.4.0-beta6)
  local control_center
  control_center="$("$YQ" -r '.controlCenter.image.tag' "$copy/values.yaml")"
  [[ "$control_center" == "$want_operator" ]] ||
    fail "$tag: controlCenter.image.tag is '$control_center', want '$want_operator'"
  # The mock is released beside the console under the same tag.
  # Regression: 2026-11-23-control-center-mock-tag-unstamped (#955)
  local mock
  mock="$("$YQ" -r '.controlCenter.mock.image.tag' "$copy/values.yaml")"
  [[ "$mock" == "$want_operator" ]] ||
    fail "$tag: controlCenter.mock.image.tag is '$mock', want '$want_operator'"
  # The branch pulls the main builds from registry.simplyblock.ai, and a release
  # pulls what it published to quay.io.
  local path want got
  while read -r path want; do
    got="$("$YQ" -r "$path" "$copy/values.yaml")"
    [[ "$got" == "$want" ]] || fail "$tag: $path is '$got', want '$want'"
  done <<'EOF_REPOS'
.image.operator.repository quay.io/simplyblock-io/simplyblock-operator
.image.simplyblock.repository quay.io/simplyblock-io/simplyblock
.controlCenter.image.repository quay.io/simplyblock-io/control-center
.controlCenter.mock.image.repository quay.io/simplyblock-io/control-center-mock
.controlCenter.image.registry null
.controlCenter.mock.image.registry null
EOF_REPOS
  if grep -q 'registry\.simplyblock\.ai' "$copy/values.yaml"; then
    fail "$tag: the stamped values.yaml still names registry.simplyblock.ai"
  fi
  # The defaults name the chart version the release packages them as, which is
  # the tag without its "v", so the chart refuses them under any other chart.
  local stamp
  stamp="$("$YQ" -r '.chartDefaultsVersion' "$copy/values.yaml")"
  [[ "$stamp" == "${tag#v}" ]] ||
    fail "$tag: chartDefaultsVersion is '$stamp', want '${tag#v}'"
  # The chart reads its defaults from a copy, which has to be the stamped one.
  "$REPO/helm-charts/scripts/sync-chart-defaults.sh" --check "$copy" "${tag#v}" >/dev/null 2>&1 ||
    fail "$tag: files/values-defaults.yaml is not the stamped values.yaml"
}

check v26.4.0 v26.4.0 26.4.0
check v26.4.0-1 v26.4.0-1 26.4.0.1
check v26.4.0-12 v26.4.0-12 26.4.0.12
# Only a numeric hotfix suffix is a fourth component; any other suffix is kept.
check v0.0.0-lint v0.0.0-lint 0.0.0-lint

# An operator-only release ships the simplyblock image of an earlier one, named
# by the pin in release-images.env; the operator images keep the release tag.
# Regression: 2026-11-26-operator-only-release-image-pins
SIMPLYBLOCK_IMAGE_TAG=26.4.0-beta6.1 check v26.4.0-beta6.2 v26.4.0-beta6.2 26.4.0-beta6.1
# An empty pin is no pin.
SIMPLYBLOCK_IMAGE_TAG='' check v26.4.0-2 v26.4.0-2 26.4.0.2

# The spdk-csi chart is released beside the operator chart and names one image of
# the release, the CSI driver, pushed under the release tag verbatim.
# Regression: 2026-12-23-spdk-csi-chart-not-released (v26.3.5)
check_csi() {
  local tag="$1" copy="$WORK/csi-$1" got
  cp -R "$CSI_CHART" "$copy"
  if ! "$STAMP" "$copy" "$tag" >/dev/null; then
    fail "spdk-csi $tag: the stamp exited non-zero"
    return
  fi
  got="$("$YQ" -r '.image.csi.tag' "$copy/values.yaml")"
  [[ "$got" == "$tag" ]] || fail "spdk-csi $tag: image.csi.tag is '$got', want '$tag'"
  # Every other image keeps the tag the chart commits.
  diff <("$YQ" 'del(.image.csi.tag)' "$CSI_CHART/values.yaml") \
    <("$YQ" 'del(.image.csi.tag)' "$copy/values.yaml") ||
    fail "spdk-csi $tag: the stamp changed more than image.csi.tag"
}

check_csi v26.4.0
check_csi v26.4.0-1

# A chart whose image key moved fails the stamp instead of releasing the old tag.
cp -R "$CSI_CHART" "$WORK/csi-moved"
"$YQ" -i '.image.driver = .image.csi | del(.image.csi)' "$WORK/csi-moved/values.yaml"
if "$STAMP" "$WORK/csi-moved" v26.4.0 >/dev/null 2>&1; then
  fail "spdk-csi: the stamp accepted a chart without image.csi"
fi

if [[ "$failures" -gt 0 ]]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "stamp-release-version: all cases passed"
