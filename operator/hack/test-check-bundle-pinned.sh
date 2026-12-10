#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for check-bundle-pinned.sh: each case writes a CSV and a
# sealed image list and checks that the script accepts or refuses the pair.
# The certified bundle moves the control-plane and SPDK images to repositories
# named control-plane and storage-plane, at the digests the sealed list pins.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHECK="$HERE/check-bundle-pinned.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

hex() { printf "$1%.0s" $(seq 64); }
D1="sha256:$(hex 1)"
D2="sha256:$(hex 2)"
D3="sha256:$(hex 3)"

cat >"$WORK/sealed.yaml" <<EOF_SEALED
version: 1
release: v26.4.0
images:
  simplyblock:
    image: quay.io/simplyblock-io/simplyblock:26.4.0@$D1
  ultra:
    image: quay.io/simplyblock-io/ultra:26.4.0@$D2
EOF_SEALED

# bundle writes a bundle whose CSV names the given related images.
bundle() {
  local dir="$WORK/$1" skip_range="$2"
  shift 2
  mkdir -p "$dir/manifests"
  {
    echo "metadata:"
    echo "  annotations:"
    [ -z "$skip_range" ] || echo "    olm.skipRange: \"$skip_range\""
    echo "spec:"
    echo "  version: 26.4.0"
    echo "  relatedImages:"
    local image
    for image in "$@"; do
      echo "    - name: related"
      echo "      image: $image"
    done
  } >"$dir/manifests/simplyblock-operator.clusterserviceversion.yaml"
  echo "$dir"
}

# expect runs the check on a bundle and compares its verdict.
expect() {
  local want="$1" name="$2" dir="$3"
  if "$CHECK" "$dir" "$WORK/sealed.yaml" >/dev/null 2>&1; then
    [ "$want" = pass ] || fail "$name: the check passed"
  else
    [ "$want" = fail ] || fail "$name: the check failed"
  fi
}

range=">=26.4.0-beta6 <26.4.0"
expect pass "the certified bundle" "$(bundle certified "$range" \
  "registry.connect.redhat.com/simplyblock/control-plane@$D1" \
  "registry.connect.redhat.com/simplyblock/storage-plane@$D2")"
expect pass "the upstream bundle" "$(bundle upstream "$range" \
  "quay.io/simplyblock-io/simplyblock:26.4.0@$D1" "quay.io/simplyblock-io/ultra@$D2")"
expect fail "a control plane at another digest" "$(bundle other "$range" \
  "registry.connect.redhat.com/simplyblock/control-plane@$D3" \
  "registry.connect.redhat.com/simplyblock/storage-plane@$D2")"
expect fail "an image by tag alone" "$(bundle tagged "$range" \
  "registry.connect.redhat.com/simplyblock/control-plane@$D1" \
  "registry.connect.redhat.com/simplyblock/storage-plane@$D2" \
  "quay.io/simplyblock-io/csi-provisioner:v5.1.0")"
expect fail "no skipRange" "$(bundle unranged "" \
  "registry.connect.redhat.com/simplyblock/control-plane@$D1" \
  "registry.connect.redhat.com/simplyblock/storage-plane@$D2")"

if [ "$failures" -gt 0 ]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "check-bundle-pinned: all cases passed"
