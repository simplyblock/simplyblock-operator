# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

# Writes the OpenShift prometheus-operator prerequisite from an upstream
# bundle.yaml. Called by update-prometheus-operator.sh, which owns the version
# and the image digests, so both manifests always come from one bundle.
#
# OpenShift serves the monitoring.coreos.com CRDs at its own version, and its
# own prometheus-operator holds the upstream ClusterRole and ClusterRoleBinding
# names. This manifest therefore carries no CRD and no Namespace, and names
# every object simplyblock-prometheus-operator. It is written for the namespace
# prometheus-operator, and the operator relocates it into the control-plane
# namespace, rewriting --namespaces and --controller-id with it.
#
# Usage: openshift-prometheus-operator.py <bundle.yaml> <out.yaml> <version>
#        <reloader-ref> <operator-pinned> <reloader-pinned>
import sys

import yaml

src, dst, version, reloader_ref, operator_pinned, reloader_pinned = sys.argv[1:]


class Loader(yaml.SafeLoader):
    pass


# The CRD schemas carry a "=" scalar that PyYAML reads as the value tag.
Loader.add_constructor("tag:yaml.org,2002:value", lambda loader, node: loader.construct_scalar(node))

NAME, NAMESPACE = "simplyblock-prometheus-operator", "prometheus-operator"
LABELS = {"app.kubernetes.io/name": NAME}
CLUSTER_RESOURCES = {"namespaces", "nodes", "storageclasses"}

docs = {d["kind"]: d for d in yaml.load_all(open(src), Loader=Loader) if d and d.get("kind") != "CustomResourceDefinition"}
for kind in ("ClusterRole", "Deployment", "Service"):
    if kind not in docs:
        sys.exit(f"the {version} bundle has no {kind}; the OpenShift manifest needs a look")


def meta(namespaced=True):
    m = {"name": NAME, "labels": dict(LABELS)}
    if namespaced:
        m["namespace"] = NAMESPACE
    return m


# Namespaced: every upstream rule but those on cluster-scoped resources and
# events, which the operator checks without a namespace.
namespaced_rules = []
for rule in docs["ClusterRole"]["rules"]:
    resources = [r for r in rule.get("resources", []) if r not in CLUSTER_RESOURCES]
    if resources and rule.get("apiGroups") != ["events.k8s.io"]:
        namespaced_rules.append(dict(rule, resources=resources))
cluster_rules = [
    {"apiGroups": [""], "resources": ["namespaces"], "verbs": ["get", "list", "watch"]},
    {"apiGroups": [""], "resources": ["nodes"], "verbs": ["list", "watch"]},
    {"apiGroups": ["storage.k8s.io"], "resources": ["storageclasses"], "verbs": ["get"]},
    {"apiGroups": ["events.k8s.io"], "resources": ["events"], "verbs": ["create", "patch"]},
]
subjects = [{"kind": "ServiceAccount", "name": NAME, "namespace": NAMESPACE}]

deployment = docs["Deployment"]
deployment["metadata"] = meta()
spec = deployment["spec"]
spec["selector"] = {"matchLabels": dict(LABELS)}
spec["template"]["metadata"]["labels"] = dict(LABELS)
pod = spec["template"]["spec"]
pod["serviceAccountName"] = NAME
# The namespace assigns the UID, so the default restricted-v2 SCC admits the pod.
# A fixed UID needs anyuid, which allows no seccomp profile, leaving privileged.
pod.get("securityContext", {}).pop("runAsUser", None)
container = pod["containers"][0]
container["image"] = operator_pinned
args = [a.replace(reloader_ref, reloader_pinned) for a in container["args"] if not a.startswith("--kubelet")]
container["args"] = args + [
    f"--namespaces={NAMESPACE}",
    f"--controller-id={NAMESPACE}/{NAME}",
    # The platform's PodMonitor CRD has no status subresource.
    "--feature-gates=StatusForConfigurationResources=false",
]

service = docs["Service"]
service["metadata"] = meta()
service["spec"]["selector"] = dict(LABELS)

rbac = "rbac.authorization.k8s.io"
objects = [
    {"apiVersion": "v1", "kind": "ServiceAccount", "metadata": meta()},
    {"apiVersion": f"{rbac}/v1", "kind": "ClusterRole", "metadata": meta(False), "rules": cluster_rules},
    {"apiVersion": f"{rbac}/v1", "kind": "ClusterRoleBinding", "metadata": meta(False),
     "roleRef": {"apiGroup": rbac, "kind": "ClusterRole", "name": NAME}, "subjects": subjects},
    {"apiVersion": f"{rbac}/v1", "kind": "Role", "metadata": meta(), "rules": namespaced_rules},
    {"apiVersion": f"{rbac}/v1", "kind": "RoleBinding", "metadata": meta(),
     "roleRef": {"apiGroup": rbac, "kind": "Role", "name": NAME}, "subjects": subjects},
    deployment,
    service,
]

with open(dst, "w") as f:
    f.write(f"""# prometheus-operator {version} for OpenShift, generated from the upstream
# bundle.yaml by hack/openshift-prometheus-operator.py: no CRD, no Namespace, and
# no object under the platform's prometheus-operator names. The operator
# relocates it into the control-plane namespace and scopes it there.
# Regenerate with `make -C operator prometheus-operator-manifest`.
""")
    yaml.safe_dump_all(objects, f, explicit_start=True, sort_keys=False)
