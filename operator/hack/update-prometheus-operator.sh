#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Regenerates the embedded prometheus-operator prerequisite from the upstream
# release bundle.yaml of one version, and pins its images in the image list,
# images.yaml at the repository root.
# The manifest is stored gzipped: it is 77K lines of upstream CRDs.
# Lives beside the other operator maintenance scripts; run it through
# `make prometheus-operator-manifest PROMETHEUS_OPERATOR_VERSION=vX.Y.Z`.
#
# The bundle is kept as upstream ships it except for line-level edits: the
# namespace moves from default to prometheus-operator, the --kubelet-* flags are
# dropped so it maintains no kubelet Service, and both images are pinned to the
# quay.io/simplyblock-io mirror by the upstream digest. The mirror is copied with
# `skopeo copy --all`, which keeps that digest.
#
# Usage: update-prometheus-operator.sh <version>
set -euo pipefail

version="${1:?usage: $0 <version, e.g. v0.94.1>}"
here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
manifest="$here/../internal/prerequisites/manifests/prometheus-operator.yaml.gz"
openshift_manifest="$here/../internal/prerequisites/manifests/prometheus-operator-openshift.yaml"
image_list="$here/../../images.yaml"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
curl -fsSL -o "$work/bundle.yaml" \
  "https://github.com/prometheus-operator/prometheus-operator/releases/download/$version/bundle.yaml"

digest() { # repository under quay.io
  curl -fsSL "https://quay.io/api/v1/repository/$1/tag/?specificTag=$version&onlyActiveTags=true" |
    python3 -c 'import json,sys; t=json.load(sys.stdin)["tags"]; print(t[0]["manifest_digest"] if t else "")'
}
operator_ref="quay.io/prometheus-operator/prometheus-operator:$version"
reloader_ref="quay.io/prometheus-operator/prometheus-config-reloader:$version"
mirror="quay.io/simplyblock-io"
operator_pinned="$mirror/prometheus-operator:$version@$(digest prometheus-operator/prometheus-operator)"
reloader_pinned="$mirror/prometheus-config-reloader:$version@$(digest prometheus-operator/prometheus-config-reloader)"
for ref in "$operator_pinned" "$reloader_pinned"; do
  [[ "$ref" == *@sha256:* ]] || {
    echo "quay.io/prometheus-operator has no digest for ${ref%@*} although the $version bundle names it." >&2
    echo "Some releases never published images (v0.95.0 did not); use a later patch release." >&2
    exit 1
  }
done

python3 - "$work/bundle.yaml" "$manifest" "$version" "$operator_ref" "$operator_pinned" \
  "$reloader_ref" "$reloader_pinned" <<'EOF'
import gzip
import sys
src, dst, version, op, op_pinned, rl, rl_pinned = sys.argv[1:]
lines = open(src).read().splitlines()
out, counts = [], {"namespace": 0, "kubelet": 0, "operator": 0, "reloader": 0}
for line in lines:
    if line.strip().startswith("- --kubelet"):
        counts["kubelet"] += 1
        continue
    if line.rstrip() == "  namespace: default":
        line = "  namespace: prometheus-operator"
        counts["namespace"] += 1
    if rl in line:
        line = line.replace(rl, rl_pinned)
        counts["reloader"] += 1
    if line.rstrip().endswith("image: " + op):
        line = line.replace(op, op_pinned)
        counts["operator"] += 1
    out.append(line)
# Each edit has to land, or the bundle changed shape and the edits need a look.
missing = [k for k, n in counts.items() if n == 0]
if missing:
    sys.exit(f"the {version} bundle has nothing to edit for: {', '.join(missing)}")
header = f"""# prometheus-operator {version}, the upstream bundle.yaml with these changes: it
# runs in its own namespace, both images are pinned by digest, and the
# --kubelet-* flags are dropped, so it maintains no kubelet Service. The
# operator applies it where monitoring.coreos.com/v1 is not served.
# Regenerate with `make -C operator prometheus-operator-manifest`.
---
apiVersion: v1
kind: Namespace
metadata:
  name: prometheus-operator
"""
# mtime=0 and no file name, so one version always produces the same bytes.
with open(dst, "wb") as f, gzip.GzipFile(fileobj=f, mode="wb", compresslevel=9, mtime=0, filename="") as gz:
    gz.write((header + "\n".join(out) + "\n").encode())
EOF

# The OpenShift variant, from the same bundle. OpenShift serves the CRDs at its
# own version and runs its own prometheus-operator under the upstream names, so
# this one carries no CRD and no Namespace, renames every object, and is scoped
# to the namespace it is relocated into (relocate.go rewrites the flags).
python3 "$here/openshift-prometheus-operator.py" "$work/bundle.yaml" "$openshift_manifest" \
  "$version" "$reloader_ref" "$operator_pinned" "$reloader_pinned"

# The two entries of the image list name the pinned images, so the list a
# disconnected installation mirrors from holds what the manifests install.
python3 - "$image_list" "$operator_pinned" "$reloader_pinned" <<'EOF'
import re
import sys
path, *refs = sys.argv[1:]
text = open(path).read()
for ref in refs:
    name = ref.split("/")[-1].split(":")[0]
    pattern = re.compile(r"(^  " + re.escape(name) + r":\n    image: )\S+$", re.M)
    text, n = pattern.subn(lambda m: m.group(1) + ref, text)
    if n != 1:
        sys.exit(f"{path} has no entry {name} to pin")
open(path, "w").write(text)
EOF
echo "prometheus-operator $version: $manifest $openshift_manifest"
