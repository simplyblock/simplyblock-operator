#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Rewrites the operator chart's simplyblock, operator, and Control Center images
# to a release version on quay.io, for the packaging step of the release pipeline.
#
# values.yaml commits the moving `main` tags in registry.simplyblock.ai, because
# the chart in the branch installs the branch and only release builds are pushed
# to quay.io. A published release has to name the images that release
# built instead, and stamping them here rather than in the commit keeps the two
# apart: the branch keeps following main, and no release leaves a pinned tag
# behind for the next development install to pick up.
#
# Only these images are rewritten. The rebalancer and the CSI plugin take the
# operator's tag when theirs is empty, and Chart.yaml is left alone because
# `helm package` takes --version and --app-version. The Control Center image and
# its mock are pushed under the release tag verbatim, so they cannot fall back to
# the appVersion, which has no "v".
#
# With the release's sealed image list (design-image-list.md §5.4), the
# simplyblock image and the snapshot controller the chart renders are the
# images the list pins, by tag and digest, so the chart and the operator name
# one image. An operator-only release that ships an earlier simplyblock image
# names that image's tag in its base file. Without a sealed list, as for the
# chart lint, the simplyblock tag is derived from the release tag.
#
# The defaults are stamped with the chart version the release packages them as,
# the tag without its "v", and their copy in files/ is written again from the
# stamped values.yaml (sync-chart-defaults.sh), because the chart's upgrade
# guards read the defaults from that copy.
set -euo pipefail

if [ "$#" -ne 2 ] && [ "$#" -ne 3 ]; then
  echo "usage: $(basename "$0") <chart-dir> <release-tag> [<sealed-image-list>]" >&2
  exit 2
fi

CHART="$1"
TAG="$2"
SEALED="${3:-}"
VALUES="$CHART/values.yaml"

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

if [ ! -f "$VALUES" ]; then
  echo "$(basename "$0"): no values.yaml under $CHART" >&2
  exit 1
fi

# split prints the repository of a repo:tag@digest reference, then its tag and
# digest as the chart's tag value carries them.
split() {
  local ref="$1" base digest=""
  base="${ref%%@*}"
  [ "$base" = "$ref" ] || digest="@${ref#*@}"
  printf '%s %s\n' "${base%:*}" "${base##*:}${digest}"
}

# The operator image is pushed under the release tag verbatim, the simplyblock
# image without the "v" and with a hotfix dash as a dot (26.3.2-1 is 26.3.2.1).
SIMPLYBLOCK_REPO=quay.io/simplyblock-io/simplyblock
VERSION="$(printf '%s' "${TAG#v}" | sed -E 's/-([0-9]+)$/.\1/')"
SNAPSHOT_REPO=""
SNAPSHOT_TAG=""
if [ -n "$SEALED" ]; then
  sealed_release="$("$YQ" -r '.release // ""' "$SEALED")"
  if [ "$sealed_release" != "$TAG" ]; then
    echo "$(basename "$0"): $SEALED is the sealed image list of '$sealed_release', not of $TAG" >&2
    exit 1
  fi
  # Read before splitting, so that a failing yq stops the stamp and an absent
  # entry is refused rather than stamped as the string null.
  simplyblock_ref="$("$YQ" -r '.images.simplyblock.image // ""' "$SEALED")"
  snapshot_ref="$("$YQ" -r '.images["snapshot-controller"].image // ""' "$SEALED")"
  if [ -z "$simplyblock_ref" ] || [ -z "$snapshot_ref" ]; then
    echo "$(basename "$0"): $SEALED names no simplyblock or no snapshot-controller image" >&2
    exit 1
  fi
  read -r SIMPLYBLOCK_REPO VERSION < <(split "$simplyblock_ref")
  read -r SNAPSHOT_REPO SNAPSHOT_TAG < <(split "$snapshot_ref")
fi

# An anchored line rewrite rather than an in-place yq edit: yq drops every blank
# line in the file it writes, and values.yaml is documentation a user reads.
awk -v operator_tag="$TAG" -v simplyblock_tag="$VERSION" -v simplyblock_repo="$SIMPLYBLOCK_REPO" \
  -v snapshot_tag="$SNAPSHOT_TAG" -v snapshot_repo="$SNAPSHOT_REPO" '
  /^[A-Za-z_][A-Za-z0-9_]*:/ { top = $1; sub(/:.*/, "", top); sub_key = "" }
  /^  [A-Za-z_][A-Za-z0-9_]*:/ { sub_key = $1; sub(/:.*/, "", sub_key) }
  top == "image" && /^    tag:/ {
    if (sub_key == "operator")    { print "    tag: \"" operator_tag "\"";    next }
    if (sub_key == "simplyblock") { print "    tag: \"" simplyblock_tag "\""; next }
    if (sub_key == "csiSnapshotterController" && snapshot_tag != "") { print "    tag: \"" snapshot_tag "\""; next }
  }
  top == "image" && /^    repository:/ {
    if (sub_key == "operator")    { print "    repository: quay.io/simplyblock-io/simplyblock-operator"; next }
    if (sub_key == "simplyblock") { print "    repository: " simplyblock_repo;                           next }
    if (sub_key == "csiSnapshotterController" && snapshot_repo != "") { print "    repository: " snapshot_repo; next }
  }
  top == "controlCenter" && sub_key == "image" {
    if (/^    tag:/)        { print "    tag: \"" operator_tag "\"";                         next }
    if (/^    repository:/) { print "    repository: quay.io/simplyblock-io/control-center"; next }
  }
  top == "controlCenter" && sub_key == "mock" {
    if (/^      tag:/)        { print "      tag: \"" operator_tag "\"";                              next }
    if (/^      repository:/) { print "      repository: quay.io/simplyblock-io/control-center-mock"; next }
  }
  { print }
' "$VALUES" > "$VALUES.stamped"
mv "$VALUES.stamped" "$VALUES"
"$REPO/helm-charts/scripts/sync-chart-defaults.sh" "$CHART" "${TAG#v}" >/dev/null

# The rewrite is anchored to a shape values.yaml is free to change, so it states
# what it produced and fails the release rather than publishing a chart that
# still names the development images.
stamped_operator="$("$YQ" -r '.image.operator.tag' "$VALUES")"
stamped_simplyblock="$("$YQ" -r '.image.simplyblock.tag' "$VALUES")"
stamped_snapshot="$("$YQ" -r '.image.csiSnapshotterController.tag' "$VALUES")"
stamped_control_center="$("$YQ" -r '.controlCenter.image.tag' "$VALUES")"
stamped_mock="$("$YQ" -r '.controlCenter.mock.image.tag' "$VALUES")"
stamped_defaults="$("$YQ" -r '.chartDefaultsVersion' "$VALUES")"
if [ "$stamped_defaults" != "${TAG#v}" ]; then
  echo "$(basename "$0"): chartDefaultsVersion is '$stamped_defaults', want '${TAG#v}'" >&2
  exit 1
fi
if [ "$stamped_operator" != "$TAG" ] || [ "$stamped_simplyblock" != "$VERSION" ] ||
  [ "$stamped_control_center" != "$TAG" ] || [ "$stamped_mock" != "$TAG" ] ||
  { [ -n "$SNAPSHOT_TAG" ] && [ "$stamped_snapshot" != "$SNAPSHOT_TAG" ]; }; then
  echo "$(basename "$0"): the image tags did not take: operator is '$stamped_operator' (want '$TAG'), simplyblock is '$stamped_simplyblock' (want '$VERSION'), csiSnapshotterController is '$stamped_snapshot' (want '${SNAPSHOT_TAG:-unchanged}'), controlCenter is '$stamped_control_center' (want '$TAG'), controlCenter.mock is '$stamped_mock' (want '$TAG')" >&2
  exit 1
fi

if grep -q 'registry\.simplyblock\.ai' "$VALUES"; then
  echo "$(basename "$0"): the stamped chart still names registry.simplyblock.ai, which carries development builds only:" >&2
  grep -n 'registry\.simplyblock\.ai' "$VALUES" >&2
  exit 1
fi

echo "Stamped $VALUES: chartDefaultsVersion=${TAG#v}, image.operator.tag=$TAG, image.simplyblock.tag=$VERSION, image.csiSnapshotterController.tag=$stamped_snapshot, controlCenter.image.tag=$TAG, controlCenter.mock.image.tag=$TAG"
