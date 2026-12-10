#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for stamp-release-version.sh: each case stamps a copy of the
# operator chart with a release tag, and a release's sealed image list where
# the case has one, and checks the image tags it wrote.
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
STAMP="$REPO/helm-charts/scripts/stamp-release-version.sh"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# check stamps a fresh copy of the chart with a tag, and the sealed image list
# in $SEALED when it is set, and compares both image tags.
check() {
  local tag="$1" want_operator="$2" want_simplyblock="$3"
  local copy="$WORK/$tag"
  rm -rf "$copy"
  cp -R "$CHART" "$copy"
  if ! "$STAMP" "$copy" "$tag" ${SEALED:+"$SEALED"} >/dev/null; then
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
.image.csiSnapshotterController.repository quay.io/simplyblock-io/snapshot-controller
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

# sealed writes a sealed image list for a release whose simplyblock and
# snapshot-controller entries are the given references.
sealed() {
  local release="$1" simplyblock="$2" snapshot="$3" file="$WORK/sealed-$1.yaml"
  cat >"$file" <<EOF_SEALED
version: 1
release: $release
images:
  simplyblock:
    image: $simplyblock
  snapshot-controller:
    image: $snapshot
EOF_SEALED
  echo "$file"
}
D1="sha256:$(printf '1%.0s' $(seq 64))"
D2="sha256:$(printf '2%.0s' $(seq 64))"

# A release names the images its sealed image list pins, by tag and digest
# (design-image-list.md §5.4). U-56
SEALED="$(sealed v26.4.0 "quay.io/simplyblock-io/simplyblock:26.4.0@$D1" \
  "quay.io/simplyblock-io/snapshot-controller:v8.2.0@$D2")" \
  check v26.4.0 v26.4.0 "26.4.0@$D1"
snapshot_tag="$("$YQ" -r '.image.csiSnapshotterController.tag' "$WORK/v26.4.0/values.yaml")"
[[ "$snapshot_tag" == "v8.2.0@$D2" ]] ||
  fail "v26.4.0: image.csiSnapshotterController.tag is '$snapshot_tag', want 'v8.2.0@$D2'"

# An operator-only release ships the simplyblock image of an earlier one, which
# its base file names by tag; the operator images keep the release tag.
# Regression: 2026-11-26-operator-only-release-image-pins
SEALED="$(sealed v26.4.0-beta6.2 "quay.io/simplyblock-io/simplyblock:26.4.0-beta6.1@$D1" \
  "quay.io/simplyblock-io/snapshot-controller:v8.2.0@$D2")" \
  check v26.4.0-beta6.2 v26.4.0-beta6.2 "26.4.0-beta6.1@$D1"

# A sealed image list of another release is refused.
other="$(sealed v26.4.0-9 "quay.io/simplyblock-io/simplyblock:26.4.0.9@$D1" \
  "quay.io/simplyblock-io/snapshot-controller:v8.2.0@$D2")"
cp -R "$CHART" "$WORK/mismatch"
if "$STAMP" "$WORK/mismatch" v26.4.0 "$other" >/dev/null 2>&1; then
  fail "v26.4.0: the stamp accepted the sealed image list of v26.4.0-9"
fi

# A sealed image list without one of the entries the chart reads is refused,
# rather than stamped as the repository and tag null.
missing="$WORK/sealed-missing.yaml"
printf 'version: 1\nrelease: v26.4.0\nimages:\n  simplyblock:\n    image: %s\n' \
  "quay.io/simplyblock-io/simplyblock:26.4.0@$D1" >"$missing"
cp -R "$CHART" "$WORK/missing"
if "$STAMP" "$WORK/missing" v26.4.0 "$missing" >/dev/null 2>&1; then
  fail "v26.4.0: the stamp accepted a sealed image list without snapshot-controller"
fi

# The repositories come from the sealed list too, not only the tags.
moved="$(sealed v26.4.0-3 "registry.example.com/mirror/simplyblock:26.4.0.3@$D1" \
  "registry.example.com/mirror/snapshot-controller:v8.2.0@$D2")"
cp -R "$CHART" "$WORK/moved"
if ! "$STAMP" "$WORK/moved" v26.4.0-3 "$moved" >/dev/null; then
  fail "v26.4.0-3: the stamp exited non-zero"
fi
while read -r path want; do
  got="$("$YQ" -r "$path" "$WORK/moved/values.yaml")"
  [[ "$got" == "$want" ]] || fail "v26.4.0-3: $path is '$got', want '$want'"
done <<'EOF_MOVED'
.image.simplyblock.repository registry.example.com/mirror/simplyblock
.image.csiSnapshotterController.repository registry.example.com/mirror/snapshot-controller
EOF_MOVED

if [[ "$failures" -gt 0 ]]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "stamp-release-version: all cases passed"
