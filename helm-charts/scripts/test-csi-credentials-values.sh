#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Behavioral tests for how the chart hands the CSI driver a cluster's secret:
# each case renders the chart with `helm template` and checks the
# simplyblock-csi-secret-v2 Secret and the SimplyblockDriver in the
# simplyblock-bootstrap-objects ConfigMap.
#
# An inline secret (csiSecret.simplybk.secret, multiCluster.clusters[].secret)
# is written into simplyblock-csi-secret-v2 by the chart. A credentialsSecretRef
# names a Secret the installer created, which a GitOps tool can manage without
# the cluster secret in its values: the chart writes no entry for that cluster,
# and lists it in the SimplyblockDriver's spec.remoteClusters instead, from
# where the operator reads the Secret and writes the entry.
set -euo pipefail

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CHART="$REPO/helm-charts/charts/simplyblock-operator"
YQ="${YQ:-$REPO/.bin/yq}"
command -v "$YQ" >/dev/null 2>&1 || YQ=yq

failures=0
fail() { echo "FAIL: $*"; failures=$((failures + 1)); }

UUID=0f2a6e3c-6a3b-4b8e-9f1d-2c7a5b9e1d40
UUID2=7c1e9d24-3f5a-4e8b-a6d2-9b0c4f1e8a37
ENDPOINT=https://cp.example.com

render() {
  helm template sb "$CHART" --namespace simplyblock \
    --api-versions cert-manager.io/v1 "$@"
}

# clusters prints the clusters simplyblock-csi-secret-v2 carries, as compact
# JSON, or none when the Secret carries no secret.json.
clusters() {
  local out
  out="$("$YQ" -N -o=json -I=0 "select(.kind == \"Secret\" and .metadata.name == \"simplyblock-csi-secret-v2\")
    | .stringData[\"secret.json\"] | select(. != null) | from_yaml | .clusters" <<<"$1")"
  echo "${out:-none}"
}

# remote_clusters prints the SimplyblockDriver's spec.remoteClusters as compact
# JSON with sorted keys, or none when it has none.
remote_clusters() {
  local out
  out="$("$YQ" -N -o=json -I=0 "select(.kind == \"ConfigMap\" and .metadata.name == \"simplyblock-bootstrap-objects\")
    | .data[\"simplyblockdriver.yaml\"] | from_yaml | .spec.remoteClusters | select(. != null) | sort_keys(..)" <<<"$1")"
  echo "${out:-none}"
}

expect() {
  local name="$1" got="$2" want="$3"
  if [[ "$got" != "$want" ]]; then
    fail "$name: got '$got', want '$want'"
  fi
}

# expect_refused renders with the given values and expects the render to fail
# with a message that contains want.
expect_refused() {
  local name="$1" want="$2" out
  shift 2
  if out="$(render "$@" 2>&1)"; then
    fail "$name: the render succeeded"
  elif [[ "$out" != *"$want"* ]]; then
    fail "$name: the render failed without '$want': $out"
  fi
}

single=(--set "csiConfig.simplybk.uuid=$UUID" --set "csiConfig.simplybk.ip=$ENDPOINT")

manifest="$(render "${single[@]}" --set csiSecret.simplybk.secret=s3cr3t)"
expect "an inline secret is written into the Secret" \
  "$(clusters "$manifest")" \
  "[{\"cluster_id\":\"$UUID\",\"cluster_endpoint\":\"$ENDPOINT\",\"cluster_secret\":\"s3cr3t\"}]"
expect "an inline secret lists no remote cluster" \
  "$(remote_clusters "$manifest")" "none"

manifest="$(render "${single[@]}" --set csiSecret.simplybk.credentialsSecretRef=simplyblock-cluster-secret)"
expect "a credentials Secret puts no cluster secret into the chart's Secret" \
  "$(clusters "$manifest")" "none"
expect "a credentials Secret lists the cluster for the operator to resolve" \
  "$(remote_clusters "$manifest")" \
  "[{\"clusterID\":\"$UUID\",\"credentialsSecretRef\":{\"name\":\"simplyblock-cluster-secret\"},\"endpoint\":\"$ENDPOINT\"}]"

manifest="$(render --set "csiConfig.simplybk.uuid=$UUID" \
  --set csiSecret.simplybk.credentialsSecretRef=simplyblock-cluster-secret)"
expect "a credentials Secret without an endpoint uses the in-cluster management API" \
  "$(remote_clusters "$manifest")" \
  "[{\"clusterID\":\"$UUID\",\"credentialsSecretRef\":{\"name\":\"simplyblock-cluster-secret\"},\"endpoint\":\"http://simplyblock-webappapi.simplyblock.svc:5000\"}]"

manifest="$(render --set "csiConfig.simplybk.ip=$ENDPOINT" --set multiCluster.enable=true \
  --set "multiCluster.clusters[0].cluster_id=$UUID" --set multiCluster.clusters[0].secret=s3cr3t \
  --set "multiCluster.clusters[1].cluster_id=$UUID2" \
  --set multiCluster.clusters[1].credentialsSecretRef=second-cluster-secret)"
expect "multiCluster writes only the inline secrets into the Secret" \
  "$(clusters "$manifest")" \
  "[{\"cluster_id\":\"$UUID\",\"cluster_endpoint\":\"$ENDPOINT\",\"cluster_secret\":\"s3cr3t\"}]"
expect "multiCluster lists each cluster with a credentials Secret" \
  "$(remote_clusters "$manifest")" \
  "[{\"clusterID\":\"$UUID2\",\"credentialsSecretRef\":{\"name\":\"second-cluster-secret\"},\"endpoint\":\"$ENDPOINT\"}]"

manifest="$(render --set "csiConfig.simplybk.ip=$ENDPOINT" --set multiCluster.enable=true \
  --set "multiCluster.clusters[0].cluster_id=$UUID" \
  --set multiCluster.clusters[0].credentialsSecretRef=first-cluster-secret)"
expect "multiCluster with only credentials Secrets leaves the chart's Secret without data" \
  "$(clusters "$manifest")" "none"

expect_refused "an inline secret and a credentials Secret together are refused" \
  "credentialsSecretRef" "${single[@]}" \
  --set csiSecret.simplybk.secret=s3cr3t --set csiSecret.simplybk.credentialsSecretRef=simplyblock-cluster-secret
expect_refused "a multiCluster entry with an inline secret and a credentials Secret is refused" \
  "credentialsSecretRef" --set multiCluster.enable=true \
  --set "multiCluster.clusters[0].cluster_id=$UUID" --set multiCluster.clusters[0].secret=s3cr3t \
  --set multiCluster.clusters[0].credentialsSecretRef=first-cluster-secret
expect_refused "a credentials Secret without the cluster's UUID is refused" \
  "csiConfig.simplybk.uuid" --set csiSecret.simplybk.credentialsSecretRef=simplyblock-cluster-secret
expect_refused "a credentials Secret where the chart renders no SimplyblockDriver is refused" \
  "credentialsSecretRef" "${single[@]}" --set deployment.profile=empty \
  --set csiSecret.simplybk.credentialsSecretRef=simplyblock-cluster-secret

if ((failures > 0)); then
  echo "$failures failure(s)"
  exit 1
fi
echo "all CSI credentials value cases pass"
