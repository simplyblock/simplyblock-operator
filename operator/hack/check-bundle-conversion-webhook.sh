#!/usr/bin/env bash
# Checks that a generated OLM bundle installs the conversion webhook its CRDs
# dial.
#
# A CRD whose conversion strategy is Webhook names a Service, and the Operator
# Lifecycle Manager installs the CRD exactly as the bundle carries it. If the
# bundle does not also carry that Service and a Deployment behind it, every
# v1alpha1 read of the kind fails on the installed cluster, and so does every
# later install plan: the Operator Lifecycle Manager lists the existing objects
# at each served version before it replaces a CRD.
#
# Nothing in the bundle's own validation notices, because each manifest is valid
# on its own. This check reads them together.
#
# Usage: check-bundle-conversion-webhook.sh <bundle-dir> <yq-binary>
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: $(basename "$0") <bundle-dir> <yq-binary>" >&2
  exit 2
fi
MANIFESTS="$1/manifests"
YQ="$2"
CSV="$MANIFESTS/simplyblock-operator.clusterserviceversion.yaml"

if [ ! -f "$CSV" ]; then
  echo "$(basename "$0"): no CSV at $CSV" >&2
  exit 1
fi

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

# The image the manager runs. The conversion webhook is a second entry point in
# that image, so a webhook Deployment on any other reference converts with code
# of a different version than the operator that reads the result.
manager_image="$("$YQ" e '.spec.install.spec.deployments[] | select(.name == "simplyblock-operator-controller-manager") | .spec.template.spec.containers[0].image' "$CSV")"

converting=0
for crd in "$MANIFESTS"/*.yaml; do
  [ "$("$YQ" e '.kind' "$crd")" = CustomResourceDefinition ] || continue
  [ "$("$YQ" e '.spec.conversion.strategy // ""' "$crd")" = Webhook ] || continue
  converting=$((converting + 1))
  name="$("$YQ" e '.metadata.name' "$crd")"
  service="$("$YQ" e '.spec.conversion.webhook.clientConfig.service.name // ""' "$crd")"
  if [ -z "$service" ]; then
    fail "$name: conversion strategy Webhook names no Service"
    continue
  fi

  # The Service, as a manifest of its own in the bundle.
  selector=""
  for candidate in "$MANIFESTS"/*.yaml; do
    [ "$("$YQ" e '.kind' "$candidate")" = Service ] || continue
    [ "$("$YQ" e '.metadata.name' "$candidate")" = "$service" ] || continue
    selector="$("$YQ" e -o=json -I=0 '.spec.selector' "$candidate")"
  done
  if [ -z "$selector" ]; then
    fail "$name: the bundle carries no Service named $service"
    continue
  fi

  # A Deployment in the CSV whose pods that Service selects.
  image="$(SELECTOR="$selector" "$YQ" e '
    (strenv(SELECTOR) | from_json) as $want |
    .spec.install.spec.deployments[] |
    select(.spec.template.metadata.labels as $have | [$want | to_entries | .[] | select($have[.key] != .value)] | length == 0) |
    .spec.template.spec.containers[0].image' "$CSV" | head -n 1)"
  if [ -z "$image" ]; then
    fail "$name: no Deployment in the CSV carries the labels Service $service selects ($selector)"
  elif [ "$image" != "$manager_image" ]; then
    fail "$name: the Deployment behind Service $service runs $image, and the manager runs $manager_image"
  fi
done

# The webhook issues its own serving certificate and writes its CA and its
# Service into the CRDs. A ConversionWebhook definition makes the Operator
# Lifecycle Manager a second writer of both, from a certificate the webhook does
# not serve, so the bundle recipe deletes the one operator-sdk generates.
definitions="$("$YQ" e '[.spec.webhookdefinitions[] | select(.type == "ConversionWebhook")] | length' "$CSV")"
if [ "$definitions" != 0 ]; then
  fail "the CSV carries $definitions ConversionWebhook definition(s), and the conversion webhook manages its own trust"
fi

if [ "$failures" -ne 0 ]; then
  echo "$(basename "$0"): $failures failure(s) in $MANIFESTS" >&2
  exit 1
fi
echo "bundle: the conversion webhook of $converting converting CRD(s) is installed with them"
