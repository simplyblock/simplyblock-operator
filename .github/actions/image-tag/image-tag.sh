#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Turns a release version or a branch name into a Docker image tag, for the
# image-tag composite action. A separate file so test-image-tag.sh can run the
# same code the workflows run.
#
# Input, from the environment:
#   VERSION  the release version; when set, it is the tag.
#   REF      the branch name, used when VERSION is empty.
# Writes tag= and label_version= to $GITHUB_OUTPUT.
#
# A branch build pushes its branch name as a tag into the same repositories a
# release publishes to, so a branch name that sanitizes to a tag something else
# owns is refused rather than pushed over it:
#   latest                 the newest release (and main's build, for spdkcsi)
#   v1..., 1...            a release version, with or without the "v"
#   cache, cache-*         the build cache refs (cache-amd64, cache-arm64)
#   pnfsos, pnfsos-*       the pnfs-os guest image the MDS image is built from
#   pnfs-mds-*             the MDS image, tagged pnfs-mds-<driver tag>
# Docker tags are case-sensitive, but the match is not, so Latest and V26.3.2
# are refused too: nobody should have to tell them apart from the real ones.
set -euo pipefail

if [ -n "${VERSION:-}" ]; then
  kind=version
  source="$VERSION"
else
  kind=branch
  source="${REF:-}"
fi

# A Docker tag admits [a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}, and a branch name
# admits far more, so every character outside the set becomes a dash.
tag="$(printf %s "$source" | tr -c 'a-zA-Z0-9_.-' '-' | cut -c1-128)"
# A tag's first character may not be a dash or a dot.
tag="$(printf %s "$tag" | sed 's/^[^a-zA-Z0-9_]*//')"
if [ -z "$tag" ]; then
  echo "::error::${kind} name '${source}' sanitizes to an empty image tag"
  exit 1
fi

if [ "$kind" = branch ]; then
  lower="$(printf %s "$tag" | tr '[:upper:]' '[:lower:]')"
  case "$lower" in
    latest | v[0-9]* | [0-9]* | cache | cache-* | pnfsos | pnfsos-* | pnfs-mds-*)
      echo "::error::branch '${source}' would push image tag '${tag}', which is reserved for releases, the build cache, or the pNFS images; rename the branch"
      exit 1
      ;;
  esac
fi

echo "tag=${tag}" >> "${GITHUB_OUTPUT:-/dev/stdout}"
echo "label_version=${tag#v}" >> "${GITHUB_OUTPUT:-/dev/stdout}"
