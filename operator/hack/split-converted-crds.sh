#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

#
# Splits each converted kind's generated CRD into the two forms that reach a
# cluster, after controller-gen has regenerated config/crd/bases.
#
# controller-gen writes one CRD per kind from the Go types, and a kind defined in
# both api/v1alpha1 and api/v1alpha2 comes out serving both. Only the upgrade
# tool needs that: it serves v1alpha1 next to v1alpha2 while it migrates the
# objects of an existing installation, and it deploys the conversion webhook
# that answers the v1alpha1 reads. So for every CRD in
# config/crd/converted-kinds.txt this script
#
#   - copies the two-version CRD into config/crd/conversion and writes the
#     conversion stanza into the copy. The copy keeps the license header
#     controller-gen wrote into the base (hack/boilerplate.yaml.txt). The upgrade tool embeds that directory
#     (internal/upgrade/crds), and controller-gen has no marker for
#     spec.conversion, so the stanza is written on every regeneration.
#   - removes v1alpha1 from the CRD in config/crd/bases, which leaves it
#     serving v1alpha2 alone with no conversion. config/crd/bases is what the
#     Helm chart, the OLM bundle, and the Kustomize installer install, and none
#     of them deploys a conversion webhook. The operator reads every kind at
#     v1alpha2 (internal/storedversion holds it to that).
#
# Dropping v1alpha1 from the installed CRD cannot prune a stored object. A
# fresh install has none. A Helm upgrade never replaces a CRD. The API server
# refuses a CRD whose versions omit one that .status.storedVersions still lists,
# and OLM refuses the install plan for the same reason, so the upgrade tool's
# storage rewrite (design-api-upgrade.md §24) has to finish first.
#
# The namespace written into the stanza is the one the default install uses. The
# conversion webhook corrects it at run time to the namespace it is running in
# (internal/webhook/conversion_service.go).

set -euo pipefail

CRD_ROOT="${1:?usage: split-converted-crds.sh <config/crd directory> <yq-binary>}"
YQ="${2:?usage: split-converted-crds.sh <config/crd directory> <yq-binary>}"

BASES="$CRD_ROOT/bases"
CONVERSION="$CRD_ROOT/conversion"
LIST="$CRD_ROOT/converted-kinds.txt"
SERVICE_NAMESPACE="simplyblock-operator-system"
SERVICE_NAME="simplyblock-operator-conversion-webhook-service"

if [ ! -f "$LIST" ]; then
  echo "missing converted-kinds list: $LIST" >&2
  exit 1
fi

# The directory holds only what this run writes, so a kind removed from the list
# does not leave a stale two-version CRD in the upgrade tool.
find "$CONVERSION" -maxdepth 1 -name '*.yaml' -delete

while read -r crd; do
  case "$crd" in
    ''|\#*) continue ;;
  esac

  # The list names CRDs as the API server does, <plural>.<group>, and
  # controller-gen names their files the other way round, <group>_<plural>.yaml.
  plural="${crd%%.*}"
  group="${crd#*.}"
  file="${group}_${plural}.yaml"
  base="$BASES/$file"
  if [ ! -f "$base" ]; then
    echo "converted kind has no manifest: $base" >&2
    exit 1
  fi

  versions="$("$YQ" e '[.spec.versions[].name] | join(" ")' "$base")"
  if [ "$versions" != "v1alpha1 v1alpha2" ]; then
    echo "$crd: controller-gen wrote versions '$versions', expected 'v1alpha1 v1alpha2'" >&2
    exit 1
  fi

  cp "$base" "$CONVERSION/$file"
  SERVICE_NAMESPACE="$SERVICE_NAMESPACE" SERVICE_NAME="$SERVICE_NAME" \
    "$YQ" e -i '
      .spec.conversion.strategy = "Webhook" |
      .spec.conversion.webhook.conversionReviewVersions = ["v1"] |
      .spec.conversion.webhook.clientConfig.service.namespace = strenv(SERVICE_NAMESPACE) |
      .spec.conversion.webhook.clientConfig.service.name = strenv(SERVICE_NAME) |
      .spec.conversion.webhook.clientConfig.service.path = "/convert"
    ' "$CONVERSION/$file"

  "$YQ" e -i 'del(.spec.versions[] | select(.name == "v1alpha1"))' "$base"

  echo "  split: $crd (installed: v1alpha2; upgrade tool: v1alpha1, v1alpha2, and the webhook)"
done < "$LIST"
