#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Builds the released operator image from the image build-operator pushed and
# the sealed image list (design-image-list.md §5.2), in two steps so that the
# image can be checked before any release tag names it:
#
#   seal-operator-image.sh build <context-dir> <release-tag> <repository>
#     Builds the image from the build image <repository>:<release-tag> plus the
#     sealed images.yaml in <context-dir>, and pushes it to <repository> by
#     digest only, under no tag.
#   seal-operator-image.sh tag <release-tag> <source> <repository>...
#     Points <release-tag> in every repository at <source>, a pushed image
#     named by digest.
#
# The build image is read from the release tag. When that tag already carries
# a sealed image, a rerun of the seal, the label the sealed image carries names
# the build image, so the new layer goes onto the build image rather than onto
# an earlier seal's output. The build image keeps the tag <release-tag>-build,
# so a registry that removes untagged manifests keeps it for such a rerun.
#
# The build step writes the sealed image's digest to $GITHUB_OUTPUT under the
# key digest.
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

build() {
  local context="$1" tag="$2" repo="$3"
  local tagged="${repo}:${tag}" digest base
  digest="$(docker buildx imagetools inspect "$tagged" --format '{{json .Manifest}}' | jq -r .digest)"
  base="$(docker buildx imagetools inspect "$tagged" --format '{{json .Image}}' |
    jq -r '[.[]] | .[0].config.Labels["io.simplyblock.image-list.base"] // empty')"
  if [ -z "$base" ]; then
    base="${repo}@${digest}"
    docker buildx imagetools create -t "${repo}:${tag}-build" "$base"
  fi
  echo "Sealing ${base}"

  docker buildx build \
    --platform linux/amd64,linux/arm64 \
    --build-arg "BASE=${base}" \
    --build-arg "RELEASE=${tag}" \
    --output "type=image,name=${repo},push-by-digest=true,name-canonical=true,push=true" \
    --metadata-file "$context/metadata.json" \
    -f "$here/../../operator/Dockerfile.sealed" \
    "$context"

  local sealed
  sealed="$(jq -r '."containerimage.digest"' "$context/metadata.json")"
  echo "Sealed ${repo}@${sealed}"
  echo "digest=${sealed}" >> "${GITHUB_OUTPUT:-/dev/null}"
}

tag() {
  local tag="$1" source="$2"
  shift 2
  local repo
  for repo in "$@"; do
    docker buildx imagetools create -t "${repo}:${tag}" "$source"
  done
}

case "${1:-}" in
  build)
    [ "$#" -eq 4 ] || { echo "usage: $(basename "$0") build <context-dir> <release-tag> <repository>" >&2; exit 2; }
    build "$2" "$3" "$4"
    ;;
  tag)
    [ "$#" -ge 4 ] || { echo "usage: $(basename "$0") tag <release-tag> <source> <repository>..." >&2; exit 2; }
    shift
    tag "$@"
    ;;
  *)
    echo "usage: $(basename "$0") build|tag ..." >&2
    exit 2
    ;;
esac
