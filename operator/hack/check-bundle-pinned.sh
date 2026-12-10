#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Checks a generated OLM bundle before it is published: every image the CSV
# names is pinned by digest, the simplyblock and ultra images are the ones the
# release's sealed image list pins, and the CSV carries the olm.skipRange that
# makes OLM offer it as an update, ending at the bundle's own version.
#
# Red Hat's certification pipeline fails a bundle that names any image by tag
# alone, and the CSV carries images in places `make bundle` does not rewrite on
# its own (the ControlPlane sample in alm-examples and in the
# initialization-resource annotation). Catching both here fails the release
# instead of the certified-operators PR.
#
# Usage: check-bundle-pinned.sh <bundle-dir> <sealed-image-list>
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $(basename "$0") <bundle-dir> <sealed-image-list>" >&2
  exit 2
fi
CSV="$1/manifests/simplyblock-operator.clusterserviceversion.yaml"
SEALED="$2"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

if [ ! -f "$CSV" ]; then
  echo "$(basename "$0"): no CSV at $CSV" >&2
  exit 1
fi

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# Every registry reference in the file, including those inside the JSON
# strings of the annotations.
refs="$(grep -oE '(quay\.io|docker\.io|public\.ecr\.aws|registry\.[a-z.]+)/[A-Za-z0-9_./-]+(:[A-Za-z0-9_.-]+)?(@sha256:[0-9a-f]{64})?' "$CSV" | sort -u)"
# Plus every image field, whatever its registry: a sample can name a Docker Hub
# image with no host at all (simplyblock/gateway:s3).
refs="$(printf '%s\n%s\n' "$refs" "$(grep -oE '"?image"?: *"?[A-Za-z0-9][A-Za-z0-9_./:@-]*' "$CSV" |
  sed -E 's/^"?image"?: *"?//' | grep '/' || true)" | sort -u)"

while IFS= read -r ref; do
  [ -n "$ref" ] || continue
  case "$ref" in
    *@sha256:*) ;;
    *) fail "not pinned by digest: $ref" ;;
  esac
done <<<"$refs"

# The release's control-plane and SPDK images are the digests the sealed list
# pins, in whichever repository the bundle's channel moves them to: the
# certified channel names them control-plane and storage-plane, so only the
# digest is compared.
for entry in simplyblock ultra; do
  sealed_ref="$("$YQ" -r ".images.$entry.image" "$SEALED")"
  digest="${sealed_ref#*@}"
  case "$sealed_ref" in *@sha256:*) ;; *) fail "$SEALED: $entry is not sealed: $sealed_ref" ;; esac
  grep -qF "@$digest" "$CSV" ||
    fail "the CSV names no $entry image at the sealed digest $digest"
done

# Without a skipRange, OLM offers the bundle to no installed release: no
# published bundle names the one it replaces.
csv_version="$(sed -nE 's/^  version: *"?([^"]+)"?$/\1/p' "$CSV" | head -1)"
skip_range="$(sed -nE 's/^ +olm\.skipRange: *["'\'']?([^"'\'']*)["'\'']?$/\1/p' "$CSV" | head -1)"
case "$skip_range" in
  "") fail "no olm.skipRange: OLM offers $csv_version as the update of no installed release" ;;
  *" <$csv_version") ;;
  *) fail "olm.skipRange '$skip_range' does not end below the bundle's own version $csv_version" ;;
esac

if [ "$failures" -gt 0 ]; then
  echo "$failures failure(s) in $CSV"
  exit 1
fi
echo "check-bundle-pinned: every image in $CSV is pinned, simplyblock and ultra at the sealed digests, skipRange '$skip_range'"
