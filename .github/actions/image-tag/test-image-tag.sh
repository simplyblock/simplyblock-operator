#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for image-tag.sh, the tag every image build pushes. Each case
# runs the script as a workflow step would and checks the tag it writes, or
# that it refuses to write one.
#
# Regression: #197 — a branch build pushed its sanitized branch name as a tag,
# so a branch named latest, v26.3.2, or cache-amd64 overwrote the tag a release
# or the build cache owns. A branch build must refuse those names; a release
# run, which names its version, must still publish it.
set -euo pipefail

SCRIPT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/image-tag.sh"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# run VERSION REF runs the script in an empty directory and leaves its output
# file in $WORK/out and its exit status in $status.
run() {
  : > "$WORK/out"
  mkdir -p "$WORK/cwd"
  status=0
  (cd "$WORK/cwd" && VERSION="$1" REF="$2" GITHUB_OUTPUT="$WORK/out" bash "$SCRIPT") \
    > "$WORK/log" 2>&1 || status=$?
}

output() { sed -n "s/^$1=//p" "$WORK/out"; }

# accepts VERSION REF TAG [LABEL_VERSION]
accepts() {
  run "$1" "$2"
  local what="version='$1' ref='$2'"
  if [ "$status" -ne 0 ]; then
    fail "$what: refused, want tag $3: $(cat "$WORK/log")"
    return
  fi
  [ "$(output tag)" = "$3" ] || fail "$what: tag '$(output tag)', want '$3'"
  if [ $# -ge 4 ]; then
    [ "$(output label_version)" = "$4" ] || fail "$what: label_version '$(output label_version)', want '$4'"
  fi
}

# refuses VERSION REF
refuses() {
  run "$1" "$2"
  local what="version='$1' ref='$2'"
  [ "$status" -ne 0 ] || fail "$what: accepted as tag '$(output tag)', want a refusal"
  [ -z "$(output tag)" ] || fail "$what: wrote tag '$(output tag)' although it failed"
}

# A branch build pushes its sanitized branch name.
accepts "" "main" "main" "main"
accepts "" "feature/foo" "feature-foo"
accepts "" "release/26.3.2" "release-26.3.2"
accepts "" "pnfs-device-alias-reconciliation" "pnfs-device-alias-reconciliation"
accepts "" "vela-os-guest" "vela-os-guest"
accepts "" "version-bump" "version-bump"
accepts "" "fix+plus" "fix-plus"

# A branch build never writes a tag a release, the latest pointer, the build
# cache, or the pNFS images own: not as given, not in another case, and not
# after sanitizing strips a leading dot or dash.
refuses "" "latest"
refuses "" "Latest"
refuses "" ".latest"
refuses "" "/latest"
refuses "" "v26.3.2"
refuses "" "v26.4.0-Beta1"
refuses "" "V1"
refuses "" "26.3.2"
refuses "" "cache"
refuses "" "cache-amd64"
refuses "" "cache-arm64"
refuses "" "pnfsos"
refuses "" "pnfsos-1a2b3c4"
refuses "" "pnfs-mds-main"

# A release run publishes its version as the tag, whatever branch it runs on.
accepts "v26.3.2" "main" "v26.3.2" "26.3.2"
accepts "v26.4.0-Beta1" "" "v26.4.0-Beta1" "26.4.0-Beta1"
accepts "v26.3.2" "latest" "v26.3.2"

# Nothing to name the image after.
refuses "" ""

# The name is data, never shell: a ref carrying a command substitution,
# backticks, or quotes is sanitized and nothing in it runs.
# shellcheck disable=SC2016 # the single quotes keep the payload unexpanded on purpose
accepts "" '$(touch pwned)' "touch-pwned-"
# shellcheck disable=SC2016
accepts "" 'a`touch pwned`b' "a-touch-pwned-b"
accepts "" "it's\"quoted\"" "it-s-quoted-"
[ ! -e "$WORK/cwd/pwned" ] || fail "a ref name ran as a command"

if [ "$failures" -ne 0 ]; then
  echo "$failures failure(s)"
  exit 1
fi
echo "image-tag: all cases pass"
