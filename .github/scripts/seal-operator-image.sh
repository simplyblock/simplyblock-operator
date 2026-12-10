#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Builds the released operator image from the image build-operator pushed and
# the sealed image list (design-image-list.md §5.2), and pushes it under the
# release tag to every repository the build image was pushed to.
#
# The build image is read from the first repository's release tag. When that
# tag already carries a sealed image, a rerun of the seal, the label the
# sealed image carries names the build image, so the new layer goes onto the
# build image rather than onto an earlier seal's output.
#
# Usage: seal-operator-image.sh <context-dir> <release-tag> <repository>...
# The context directory holds the sealed images.yaml. The sealed image's digest
# is written to $GITHUB_OUTPUT under the key digest.
set -euo pipefail

if [ "$#" -lt 3 ]; then
  echo "usage: $(basename "$0") <context-dir> <release-tag> <repository>..." >&2
  exit 2
fi
context="$1"
tag="$2"
shift 2
first="$1"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

tagged="${first}:${tag}"
digest="$(docker buildx imagetools inspect "$tagged" --format '{{json .Manifest}}' | jq -r .digest)"
base="$(docker buildx imagetools inspect "$tagged" --format '{{json .Image}}' |
  jq -r '[.[]] | .[0].config.Labels["io.simplyblock.image-list.base"] // empty')"
if [ -z "$base" ]; then
  base="${first}@${digest}"
fi
echo "Sealing ${base}"

args=()
for repo in "$@"; do args+=(-t "${repo}:${tag}"); done
docker buildx build --push \
  --platform linux/amd64,linux/arm64 \
  --build-arg "BASE=${base}" \
  --build-arg "RELEASE=${tag}" \
  -f "$here/../../operator/Dockerfile.sealed" \
  "${args[@]}" \
  "$context"

sealed="$(docker buildx imagetools inspect "$tagged" --format '{{json .Manifest}}' | jq -r .digest)"
echo "Sealed ${tagged}: ${sealed}"
echo "digest=${sealed}" >> "${GITHUB_OUTPUT:-/dev/null}"
