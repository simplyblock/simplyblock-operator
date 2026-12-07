#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Fails when a fleet package carrying +kubebuilder:rbac markers is assigned to
# no generated role, or to more than one. Each role's controller-gen run scans
# only the packages listed for it in the Makefile, so without this check a
# marker added to an unlisted package grants nothing and nothing says so.
#
# Usage: verify-rbac-markers.sh ROLE_PACKAGES...
# Each argument is one role's package directories, space-separated and relative
# to the fleet module root, which is the working directory.
set -euo pipefail

marked=$(grep -rl --include='*.go' '+kubebuilder:rbac' api cmd internal | xargs -n1 dirname | sort -u)

status=0
for dir in $marked; do
  count=0
  for role in "$@"; do
    for pkg in $role; do
      if [[ "$pkg" == "$dir" ]]; then
        count=$((count + 1))
      fi
    done
  done
  if [[ "$count" -ne 1 ]]; then
    echo "$dir carries +kubebuilder:rbac markers and is listed for $count roles, not exactly one." >&2
    status=1
  fi
done
exit "$status"
