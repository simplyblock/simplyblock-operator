// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/nqn"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"
	e2epod "k8s.io/kubernetes/test/e2e/framework/pod"
)

const (
	// dhchapNodeSelectorParam must match paramDHCHAPNodeSelector in
	// pkg/spdk/controllerserver.go and dhchapNodeSelectorParam in the operator's
	// simplyblockstoragepool_controller.go — unexported in both, so duplicated
	// here as the literal the two sides agree on.
	dhchapNodeSelectorParam = "dhchap_node_selector"
	// dhchapAllowedLabelValue is the value the operator's syncNodeLabels writes.
	dhchapAllowedLabelValue = "allowed"
)

var _ = ginkgo.Describe("SPDKCSI-DHCHAP", func() {
	f := newTestFramework("spdkcsi")

	// A pool with DHCHAP enabled only authorizes the host NQNs explicitly added
	// to its allowed_hosts list. This exercises the whole chain end-to-end: the
	// node plugin must present that exact NQN (and, once the control plane wires
	// per-connection secrets, the matching DHCHAP key) on the real `nvme connect`
	// it runs, not just on the /connect API call it uses to fetch connection
	// info. A pool/host mismatch here reproduces the bug this test exists to
	// catch: the connect silently used the wrong identity and the backend
	// rejected it, so DHCHAP-gated volumes never mounted at all.
	ginkgo.Context("a pool with DHCHAP allowed_hosts", func() {
		ginkgo.It("mounts only for the allowed host, rejects others, and reconnects after a path drop", func() {
			ns := f.Namespace.Name
			const (
				pvcName  = "dhchap-pvc"
				depName  = "dhchap-test"
				appLabel = "dhchap-test"
			)

			ginkgo.By("check driver components are running")
			framework.ExpectNoError(waitForControllerReady(f.ClientSet, 4*time.Minute), "controller ready")
			framework.ExpectNoError(waitForNodeServerReady(f.ClientSet, 3*time.Minute), "node DaemonSet ready")

			ginkgo.By("pick a worker node to allow, computing its NQN the same way the operator/CSI do")
			workerNode, _, _ := anyNodePluginPod(f.ClientSet)
			allowedHostNQN := hostNQNForNode(f.ClientSet, workerNode)
			clusterID := liveClusterID(f)

			ginkgo.By("create a DHCHAP-enabled pool on the live cluster, allowing only that node's NQN")
			poolName := "e2e-dhchap-" + ns
			sbctl(f, fmt.Sprintf("pool add %s %s --dhchap", poolName, clusterID))
			poolID := sbctlPoolIDByName(f, poolName)
			gomega.Expect(poolID).NotTo(gomega.BeEmpty(), "pool %q not found in sbctl pool list", poolName)
			// Registered last (LIFO), so this runs only after the StorageClass/PVC/
			// Deployment below are already gone, but the backend's async volume
			// deletion triggered by the PVC's reclaim can still lag behind that,
			// so retry until the pool is actually empty rather than failing once.
			ginkgo.DeferCleanup(func() {
				gomega.Eventually(func() error {
					err := sbctlE(f, "pool delete "+poolID)
					return err
				}, 2*time.Minute, 5*time.Second).Should(gomega.Succeed(),
					"pool %s should become empty and deletable once its PVC is reclaimed", poolID)
			})
			sbctl(f, fmt.Sprintf("pool add-host %s %s", poolID, allowedHostNQN))

			ginkgo.By("create a StorageClass pinned to that pool and a PVC")
			scName := "dhchap-" + ns
			// max_namespace_per_subsys=1 gives this volume its own NVMe-oF
			// subsystem, so its NQN (and the PV's "model" attribute) carry this
			// volume's own lvol id rather than a shared subsystem's master lvol
			// id. See the same rationale in setupManagedWorkload.
			createStorageClass(f, scName, map[string]string{
				scParamClusterID:             clusterID,
				scParamPool:                  poolName,
				scParamMaxNamespacePerSubsys: "1",
			}, nil)
			ginkgo.DeferCleanup(func() { deleteStorageClass(f.ClientSet, scName) })
			framework.ExpectNoError(createPVC(f.ClientSet, ns, pvcName, scName, 1<<30), "create DHCHAP PVC")
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(
					f.ClientSet.CoreV1().PersistentVolumeClaims(ns).
						Delete(context.Background(), pvcName, metav1.DeleteOptions{}),
				)
			})

			ginkgo.By("pin a pod to the allowed node and wait for it to mount the volume")
			framework.ExpectNoError(
				createPinnedDeployment(f.ClientSet, ns, depName, appLabel, pvcName, workerNode, false),
				"create pod pinned to the allowed node",
			)
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(
					f.ClientSet.AppsV1().Deployments(ns).
						Delete(context.Background(), depName, metav1.DeleteOptions{}),
				)
			})
			waitForReadyPod(f.ClientSet, ns, appLabel, "", 5*time.Minute)

			ginkgo.By("verify the volume is writable — proves DHCHAP auth actually succeeded, not just scheduling")
			podLabel := metav1.ListOptions{LabelSelector: "app=" + appLabel}
			const marker = "dhchap-e2e-ok"
			const markerPath = "/spdkvol/proof"
			writeDataToPod(f, ns, &podLabel, marker, markerPath)

			ginkgo.By("verify an unauthorized host is genuinely rejected by the backend authorization gate")
			// The K8s scheduler would normally keep a pod off a node the pool
			// doesn't allow (via the provisioned PV's nodeAffinity, built from
			// dhchap_node_selector), but that's a separate gate from the one this bug
			// was about. Call /connect directly with an unregistered host NQN, the
			// same request path the CSI driver takes, to confirm the backend itself
			// still refuses it
			// independent of anything Kubernetes-side.
			lvolID := lvolIDForPVC(f.ClientSet, ns, pvcName)
			pluginPod, pluginContainer := nodePluginPodOnNode(f.ClientSet, workerNode)
			unauthorizedNQN := "nqn.2014-08.io.simplyblock:uuid:00000000-0000-0000-0000-000000000000"
			status, body := connectAsHost(f, pluginPod, pluginContainer, clusterID, poolID, lvolID, unauthorizedNQN)
			gomega.Expect(status).To(gomega.Equal(403),
				"connect with an unauthorized host NQN should be rejected, got %d: %s", status, body)
			gomega.Expect(body).To(gomega.ContainSubstring("not found in allowed hosts"),
				"rejection reason should name the allowed-hosts gate, got: %s", body)

			ginkgo.By("drop one NVMe path and confirm the guardian reconnects using the authorized identity")
			sub := waitForSubsystem(f, pluginPod, pluginContainer, lvolID)
			origLive := liveControllers(sub)
			framework.Logf("DHCHAP lvol %s subsystem %s has live paths: %v", lvolID, sub.NQN, origLive)
			if len(origLive) < 1 {
				ginkgo.Skip("volume has no live paths; cannot exercise reconnect")
			}
			victim := origLive[len(origLive)-1]
			execInPod(f, driverNamespace(), pluginPod, pluginContainer,
				fmt.Sprintf("echo 1 > /sys/class/nvme/%s/delete_controller", victim))

			ginkgo.By("wait for the node plugin to reconnect the dropped path")
			gomega.Eventually(func() int {
				s := subsystemForLvol(listSubsystems(f, pluginPod, pluginContainer), lvolID)
				if s == nil {
					return 0
				}
				return len(liveControllers(s))
			}, 2*time.Minute, 3*time.Second).Should(gomega.BeNumerically(">=", len(origLive)),
				"guardian should reconnect the DHCHAP-gated volume's dropped path using the same host identity")

			ginkgo.By("verify the data written before the disruption survived the reconnect")
			compareDataInPod(f, ns, &podLabel, []string{marker}, []string{markerPath})
		})
	})

	// #403: CreateVolume never populated AccessibleTopology for StorageClasses
	// that select their cluster directly via cluster_id, the common case, and
	// the one a DHCHAP-gated pool's StorageClass uses. Without it,
	// external-provisioner never set PersistentVolume.spec.nodeAffinity, so a
	// pod consuming an already-bound PVC could be deleted and recreated onto
	// any node, even one outside the pool's allowed nodes, with no drain or
	// failure needed, a plain restart was enough. The backend's DHCHAP gate
	// (tested above) still rejects the connection from the wrong node, so the
	// bug surfaced as the pod's volume simply never mounting again.
	ginkgo.Context("a DHCHAP pool's allowed-node topology gating", func() {
		ginkgo.It("keeps a recreated pod pinned to the pool's allowed node via PV nodeAffinity", func() {
			// This spec drives a StoragePool CR so it exercises the StorageClass
			// the operator actually generates; without the operator running there
			// is nothing to reconcile the CR.
			if !operatorMode {
				ginkgo.Skip("OPERATOR_MODE is not set — no StoragePool reconciler to generate the StorageClass")
			}
			ns := f.Namespace.Name
			const (
				pvcName  = "dhchap-sched-pvc"
				depName  = "dhchap-sched-test"
				appLabel = "dhchap-sched-test"
			)

			ginkgo.By("check driver components are running")
			framework.ExpectNoError(waitForControllerReady(f.ClientSet, 4*time.Minute), "controller ready")
			framework.ExpectNoError(waitForNodeServerReady(f.ClientSet, 3*time.Minute), "node DaemonSet ready")

			ginkgo.By("pick a worker node to be the pool's only allowed node")
			workerNode, _, _ := anyNodePluginPod(f.ClientSet)

			ginkgo.By("create a DHCHAP StoragePool CR and let the operator reconcile it")
			clusterName := storageClusterNameForPools()
			// StoragePools must live in the same namespace as their StorageCluster
			// (ResolveClusterUUID in the pool reconciler), so this one goes in
			// CSI_NAMESPACE rather than the per-It framework namespace.
			poolName := "e2e-dhchap-sched-" + ns
			createDHCHAPStoragePool(nameSpace, poolName, clusterName, workerNode)
			ginkgo.DeferCleanup(func() { deleteStoragePool(nameSpace, poolName) })

			// The node label and the backend allowed-host entry still come from
			// the reconciler and are read rather than rebuilt. The class does
			// not: #525 made the assignment an authored one, so the operator now
			// writes exactly one class — for the pool a StorageCluster creates —
			// and this pool is not that pool. Authoring it here is what a user
			// has to do, which keeps the spec on the path users are actually on.
			//
			// The pool's UUID is the one thing the DHCHAP gate is derived from,
			// so nothing about the class can be written before the reconciler
			// reports it.
			poolUUID := waitForStoragePoolUUID(nameSpace, poolName, 3*time.Minute)
			nodeLabelKey := kube.PoolNodeLabelKey(poolUUID)
			waitForNodeLabel(f.ClientSet, workerNode, nodeLabelKey, dhchapAllowedLabelValue, 3*time.Minute)

			ginkgo.By("assign a StorageClass to the pool and verify it can provision")
			// The three labels are the assignment (design-storagepool.md §5).
			// They are what makes this a class the pool knows about — it
			// publishes the name in status.storageClassNames and holds its own
			// deletion while the class is there — rather than one that merely
			// names the pool in a parameter. Spelled out because the csi-driver
			// module does not depend on the operator's, the same reason
			// dhchapNodeSelectorParam is.
			scName := "dhchap-sched-" + ns
			createStorageClass(f, scName,
				map[string]string{
					scParamPool: poolName,
					// The sole allowed-node gate: CreateVolume turns this key
					// into the PV's nodeAffinity (#403). Deliberately not paired
					// with an allowedTopologies term, which external-provisioner
					// matches against the CSINode topology keys frozen at
					// csi-node registration, so a pool label written afterwards
					// would fail every claim with "is not in requisite" (#484).
					dhchapNodeSelectorParam: nodeLabelKey,
					// One NVMe-oF subsystem per volume, matching the pool's
					// volumeDefaults so its NQN carries its own lvol id.
					scParamMaxNamespacePerSubsys: "1",
				},
				map[string]string{
					"storage.simplyblock.io/namespace": nameSpace,
					"storage.simplyblock.io/cluster":   clusterName,
					"storage.simplyblock.io/pool":      poolName,
				})
			// Registered after the pool's cleanup and therefore run before it:
			// the pool's deletion is held while a class is assigned to it.
			ginkgo.DeferCleanup(func() { deleteStorageClass(f.ClientSet, scName) })
			framework.ExpectNoError(createPVC(f.ClientSet, ns, pvcName, scName, 1<<30), "create PVC")
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(
					f.ClientSet.CoreV1().PersistentVolumeClaims(ns).
						Delete(context.Background(), pvcName, metav1.DeleteOptions{}),
				)
			})

			ginkgo.By("pin the first pod to the labeled node so CreateVolume sees its topology")
			framework.ExpectNoError(
				createPinnedDeployment(f.ClientSet, ns, depName, appLabel, pvcName, workerNode, false),
				"create pod pinned to the labeled node",
			)
			ginkgo.DeferCleanup(func() {
				framework.ExpectNoError(
					f.ClientSet.AppsV1().Deployments(ns).
						Delete(context.Background(), depName, metav1.DeleteOptions{}),
				)
			})
			firstPod := waitForReadyPod(f.ClientSet, ns, appLabel, "", 5*time.Minute)

			ginkgo.By("verify the PV's nodeAffinity was pinned to the labeled node, not left empty")
			pv := pvForPVC(f.ClientSet, ns, pvcName)
			gomega.Expect(pvNodeAffinityRequires(pv, nodeLabelKey, "allowed")).To(gomega.BeTrue(),
				"PV %s should require node label %s=allowed, got NodeAffinity: %+v",
				pv.Name, nodeLabelKey, pv.Spec.NodeAffinity)

			ginkgo.By("drop this test's own placement pin so recreation relies solely on the PV's nodeAffinity")
			clearDeploymentNodeAffinity(f.ClientSet, ns, depName)

			ginkgo.By("delete the pod and let the Deployment recreate it with no pinning of our own")
			framework.ExpectNoError(
				f.ClientSet.CoreV1().Pods(ns).Delete(context.Background(), firstPod.Name, metav1.DeleteOptions{}),
				"delete pod %s to force recreation", firstPod.Name,
			)
			secondPod := waitForReadyPod(f.ClientSet, ns, appLabel, string(firstPod.UID), 3*time.Minute)

			ginkgo.By("verify the recreated pod still landed on the allowed node, via PV nodeAffinity alone")
			gomega.Expect(secondPod.Spec.NodeName).To(gomega.Equal(workerNode),
				"recreated pod should stay on the pool's allowed node %s (enforced by PV nodeAffinity), "+
					"landed on %q instead — a pod could reschedule off an allowed-nodes pool with no drain "+
					"or failure, just a restart",
				workerNode, secondPod.Spec.NodeName)

			ginkgo.By("verify the volume is still usable after recreation")
			podLabel := metav1.ListOptions{LabelSelector: "app=" + appLabel}
			writeDataToPod(f, ns, &podLabel, "dhchap-sched-ok", "/spdkvol/proof")
		})
	})
})

// hostNQNForNode computes the host NQN the operator and CSI node plugin
// derive for nodeName (nqn.2014-08.io.simplyblock:uuid:<node.UID>) so tests
// can register exactly the identity the real connect path will present.
func hostNQNForNode(c kubernetes.Interface, nodeName string) string {
	node, err := c.CoreV1().Nodes().Get(context.Background(), nodeName, metav1.GetOptions{})
	framework.ExpectNoError(err, "get node %s", nodeName)
	return nqn.Host(string(node.UID))
}

// sbctlE runs `sbctl <args>` inside the webappapi pod like sbctl, but returns
// the exec error instead of failing the test, for callers (e.g., a retried
// "pool delete" that can legitimately fail while the pool's last volume is
// still being reclaimed) that need to handle failure themselves.
func sbctlE(f *framework.Framework, args string) error {
	ns, pod, container := webappAPIPod(f.ClientSet)
	_, stderr, err := e2epod.ExecWithOptions(f, e2epod.ExecOptions{
		Command:            []string{shPath, "-c", "sbctl " + args},
		PodName:            pod,
		Namespace:          ns,
		ContainerName:      container,
		CaptureStdout:      true,
		CaptureStderr:      true,
		PreserveWhitespace: true,
	})
	if err != nil {
		return fmt.Errorf("%w: %s", err, stderr)
	}
	return nil
}

// sbctlPoolIDByName resolves a simplyblock pool's UUID from its name via
// `sbctl pool list --json`. Returns "" if no pool with that name exists.
func sbctlPoolIDByName(f *framework.Framework, name string) string {
	out := sbctl(f, "pool list --json")
	if i := strings.IndexByte(out, '['); i > 0 {
		out = out[i:]
	}
	var pools []struct {
		UUID string `json:"UUID"`
		Name string `json:"Name"`
	}
	if err := json.Unmarshal([]byte(out), &pools); err != nil {
		framework.Failf("parse sbctl pool list --json %q: %v", out, err)
	}
	for _, p := range pools {
		if p.Name == name {
			return p.UUID
		}
	}
	return ""
}

// connectAsHost calls the control plane's GET .../connect?host_nqn=hostNQN
// directly from inside a csi-node pod, using that pod's own mounted
// credentials (the exact request path the CSI driver itself takes: see
// getLvolConnections in internal/controlplane/client.go). This lets a test probe the
// backend's authorization decision for an arbitrary host NQN without going
// through the Go CSI client or the Kubernetes scheduler. Returns the HTTP
// status code and response body.
//
// secret.json's cluster_endpoint is always recorded as a plain "http://" URL:
// the chart's simplyblock.controlPlaneAddr renders it that way regardless of
// tls.enabled. Whether the connection is actually TLS is a transport decision
// made from this pod's own SB_TLS_* environment, the same environment
// internal/controlplane/cluster.go's NewConnection reads. This script mirrors
// that rewrite so the request reaches the control plane the way the driver
// itself would, instead of a plaintext request a TLS-only listener drops
// mid-handshake.
func connectAsHost(
	f *framework.Framework,
	pluginPod, pluginContainer, clusterID, poolID, lvolID, hostNQN string,
) (int, string) {
	env := fmt.Sprintf(
		`CLUSTER_ID=%q POOL_ID=%q LVOL_ID=%q HOST_NQN=%q`,
		clusterID, poolID, lvolID, hostNQN,
	)
	script := env + ` python3 - <<'PYEOF'
import json
import os
import ssl
import urllib.error
import urllib.parse
import urllib.request

with open("/etc/spdkcsi-secret/secret.json") as fh:
    secret = json.load(fh)
cluster = next(c for c in secret["clusters"] if c["cluster_id"] == os.environ["CLUSTER_ID"])

credential = cluster["cluster_secret"]
token_path = os.environ.get("SPDKCSI_API_TOKEN_PATH")
if token_path:
    try:
        with open(token_path) as tf:
            tok = tf.read().strip()
        if tok:
            credential = tok
    except OSError:
        pass

endpoint = cluster["cluster_endpoint"].rstrip("/")
# Mirrors NewConnection's TLS handling in internal/controlplane/cluster.go:
# SB_TLS_CONNECT of "disabled" (the default) leaves the endpoint as recorded;
# anything else means the control plane is TLS-only, so the scheme is
# rewritten and the CA (and, for "authenticated", the client keypair) this
# same pod already mounts for the node plugin's own connections are used.
ssl_context = None
tls_mode = os.environ.get("SB_TLS_CONNECT", "disabled")
if tls_mode != "disabled":
    endpoint = endpoint.replace("http://", "https://", 1)
    ca_file = os.environ.get("SB_TLS_CERTIFICATE_AUTHORITY", "/etc/simplyblock/tls/ca.crt")
    ssl_context = ssl.create_default_context(cafile=ca_file)
    if tls_mode == "authenticated":
        cert_file = os.environ.get("SB_TLS_CERTIFICATE", "/etc/simplyblock/tls/tls.crt")
        key_file = os.environ.get("SB_TLS_KEY", "/etc/simplyblock/tls/tls.key")
        ssl_context.load_cert_chain(certfile=cert_file, keyfile=key_file)

query = urllib.parse.urlencode({"host_nqn": os.environ["HOST_NQN"]})
url = (
    endpoint
    + "/api/v2/clusters/" + os.environ["CLUSTER_ID"]
    + "/storage-pools/" + os.environ["POOL_ID"]
    + "/volumes/" + os.environ["LVOL_ID"]
    + "/connect?" + query
)
req = urllib.request.Request(url, headers={"Authorization": "Bearer " + credential})
try:
    with urllib.request.urlopen(req, timeout=10, context=ssl_context) as resp:
        print(resp.status)
        print(resp.read().decode())
except urllib.error.HTTPError as e:
    print(e.code)
    print(e.read().decode())
PYEOF`
	out := execInPod(f, driverNamespace(), pluginPod, pluginContainer, script)
	lines := strings.SplitN(strings.TrimLeft(out, "\n"), "\n", 2)
	status, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	framework.ExpectNoError(err, "parse HTTP status from connectAsHost output %q", out)
	body := ""
	if len(lines) > 1 {
		body = lines[1]
	}
	return status, body
}

// storageClusterNameForPools resolves the StorageCluster a test StoragePool
// should reference. CLUSTER_NAME is what the pipelines set; falling back to
// the sole StorageCluster in CSI_NAMESPACE keeps single-cluster runs working
// without extra configuration.
func storageClusterNameForPools() string {
	if name := os.Getenv("CLUSTER_NAME"); name != "" {
		return name
	}
	out, err := e2ekubectl.RunKubectl(nameSpace, "get", "storageclusters.storage.simplyblock.io",
		"-o", "jsonpath={.items[*].metadata.name}")
	framework.ExpectNoError(err, "list StorageClusters in namespace %s", nameSpace)
	names := strings.Fields(out)
	gomega.Expect(names).To(gomega.HaveLen(1),
		"CLUSTER_NAME is unset and namespace %s does not hold exactly one StorageCluster (found %v); "+
			"set CLUSTER_NAME to pick one", nameSpace, names)
	return names[0]
}

// createDHCHAPStoragePool applies a StoragePool CR with DHCHAP enabled and a
// single allowed node, then leaves the operator to do the rest: register that
// node's NQN on the backend, label the node, and generate the StorageClass.
// maxNamespacesPerSubsystem=1 gives each volume its own NVMe-oF subsystem so its
// NQN carries its own lvol id — same rationale as setupManagedWorkload.
//
// The manifest is authored at v1alpha2 because that is the storage version, and
// StoragePool is served through a conversion webhook that only an upgrade
// deploys. At v1alpha1 this apply asks the API server to dial a service that is
// not there on a fresh install, and the spec never reaches the reconciler.
func createDHCHAPStoragePool(ns, poolName, clusterName, allowedNode string) {
	manifest := fmt.Sprintf(`apiVersion: storage.simplyblock.io/v1alpha2
kind: StoragePool
metadata:
  name: %s
  namespace: %s
spec:
  clusterRef: %s
  allowedNodes:
  - %s
  volumeDefaults:
    enableDHCHAP: true
    maxNamespacesPerSubsystem: 1
`, poolName, ns, clusterName, allowedNode)

	tmp, err := os.CreateTemp("", "e2e-storagepool-*.yaml")
	framework.ExpectNoError(err, "create temp file for StoragePool manifest")
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.WriteString(manifest)
	framework.ExpectNoError(err, "write StoragePool manifest")
	_ = tmp.Close()

	_, err = e2ekubectl.RunKubectl(ns, "apply", "-f", tmp.Name())
	framework.ExpectNoError(err, "apply StoragePool %s/%s", ns, poolName)
}

// deleteStoragePool removes the CR and waits for its finalizer to clear. The
// reconciler only drops the finalizer once the backend pool is gone, and the
// backend refuses to delete a pool that still holds volumes, so this waits out
// the PVC reclaim rather than leaking a pool into later specs.
func deleteStoragePool(ns, poolName string) {
	if _, err := e2ekubectl.RunKubectl(ns, "delete", "storagepools.storage.simplyblock.io",
		poolName, "--wait=false", "--ignore-not-found"); err != nil {
		framework.Logf("failed to delete StoragePool %s/%s: %v", ns, poolName, err)
		return
	}
	gomega.Eventually(func() bool {
		out, err := e2ekubectl.RunKubectl(ns, "get", "storagepools.storage.simplyblock.io",
			poolName, "--ignore-not-found", "-o", "name")
		if err != nil {
			framework.Logf("waiting for StoragePool %s/%s to go away: %v", ns, poolName, err)
			return false
		}
		return strings.TrimSpace(out) == ""
	}, 5*time.Minute, 10*time.Second).Should(gomega.BeTrue(),
		"StoragePool %s/%s should be fully reclaimed once its PVC is gone", ns, poolName)
}

// waitForNodeLabel waits for the operator's syncNodeLabels to put key=value on
// nodeName.
func waitForNodeLabel(c kubernetes.Interface, nodeName, key, value string, timeout time.Duration) {
	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, timeout, true,
		func(ctx context.Context) (bool, error) {
			node, err := c.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				framework.Logf("waiting for label %s on node %s: %v", key, nodeName, err)
				return false, nil
			}
			return node.Labels[key] == value, nil
		})
	framework.ExpectNoError(err, "operator should label node %s with %s=%s", nodeName, key, value)
}

// waitForStoragePoolUUID waits for the reconciler to create the pool on the
// backend and report the UUID back. Every per-pool identity is derived from it,
// the DHCHAP allowed-node label key included, so nothing about the pool can be
// authored before it lands.
func waitForStoragePoolUUID(ns, poolName string, timeout time.Duration) string {
	return waitForJSONPath(ns, "storagepools.storage.simplyblock.io", poolName,
		"{.status.uuid}", timeout)
}

// waitForJSONPath polls one object's field until it reports a non-empty value.
// A field a controller fills in is absent rather than empty until it does, and
// kubectl reports both the same way, so the emptiness is the wait.
func waitForJSONPath(ns, resource, name, jsonPath string, timeout time.Duration) string {
	var value string
	err := wait.PollUntilContextTimeout(context.Background(), 5*time.Second, timeout, true,
		func(_ context.Context) (bool, error) {
			out, err := e2ekubectl.RunKubectl(ns, "get", resource, name, "-o", "jsonpath="+jsonPath)
			if err != nil {
				framework.Logf("waiting for %s %s/%s %s: %v", resource, ns, name, jsonPath, err)
				return false, nil
			}
			value = strings.TrimSpace(out)
			return value != "", nil
		})
	framework.ExpectNoError(err, "%s %s/%s should report %s", resource, ns, name, jsonPath)
	return value
}

// pvForPVC resolves the bound PersistentVolume for a PVC.
func pvForPVC(c kubernetes.Interface, ns, pvcName string) *corev1.PersistentVolume {
	pvc, err := c.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), pvcName, metav1.GetOptions{})
	framework.ExpectNoError(err, "get PVC %s/%s", ns, pvcName)
	gomega.Expect(pvc.Spec.VolumeName).NotTo(gomega.BeEmpty(), "PVC %s not bound", pvcName)

	pv, err := c.CoreV1().PersistentVolumes().Get(context.Background(), pvc.Spec.VolumeName, metav1.GetOptions{})
	framework.ExpectNoError(err, "get PV %s", pvc.Spec.VolumeName)
	return pv
}

// pvNodeAffinityRequires reports whether pv.Spec.NodeAffinity has a required
// term matching key=value via an "In" match expression, the shape
// external-provisioner writes from a CSI CreateVolumeResponse's
// AccessibleTopology.
func pvNodeAffinityRequires(pv *corev1.PersistentVolume, key, value string) bool {
	na := pv.Spec.NodeAffinity
	if na == nil || na.Required == nil {
		return false
	}
	for _, term := range na.Required.NodeSelectorTerms {
		for _, expr := range term.MatchExpressions {
			if expr.Key != key || expr.Operator != corev1.NodeSelectorOpIn {
				continue
			}
			for _, v := range expr.Values {
				if v == value {
					return true
				}
			}
		}
	}
	return false
}

// clearDeploymentNodeAffinity removes the pod template's affinity via a
// strategic merge patch, triggering a rollout of a replacement pod that
// carries no placement pin of the test's own, so where that pod lands is
// governed solely by the PV's own nodeAffinity (or, pre-fix, by nothing).
func clearDeploymentNodeAffinity(c kubernetes.Interface, ns, name string) {
	patch := []byte(`{"spec":{"template":{"spec":{"affinity":null}}}}`)
	_, err := c.AppsV1().Deployments(ns).Patch(
		context.Background(), name, types.MergePatchType, patch, metav1.PatchOptions{},
	)
	framework.ExpectNoError(err, "clear node affinity from deployment %s/%s", ns, name)
}
