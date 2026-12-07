// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pNFS specs: a ReadWriteMany volume served by an export, and the property
// the whole feature exists for, which is that its data never touches the
// metadata server.
//
// That property is not observable from the outside. The mount looks like any
// NFS mount and the bytes land either way, so a spec that only wrote a file and
// read it back would pass just as well on a client whose layout was refused and
// whose every byte went through the MDS. The client's own operation counters
// are what tell the two apart.

package e2e

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/kubernetes/test/e2e/framework"
	e2ekubectl "k8s.io/kubernetes/test/e2e/framework/kubectl"

	"github.com/simplyblock/atlas/kube"
)

const (
	// pnfsFSType is what a StorageClass names to be served by an export rather
	// than by a block device.
	pnfsFSType = "pnfs"

	// probeBytes is what the bypass spec writes. Large enough that a client
	// routing it through the metadata server could not avoid issuing NFS WRITEs,
	// and small enough to flush in seconds.
	probeBytes = 64 << 20
)

var _ = ginkgo.Describe("SPDKCSI-PNFS", func() {
	f := newTestFramework("spdkcsi")
	ginkgo.BeforeEach(func() { failWithoutPNFSPrerequisites(f) })

	ginkgo.It("a pNFS volume mounts ReadWriteMany over NFSv4.1", func() {
		ns := f.Namespace.Name
		const pvcName, podName = "spdkcsi-pvc-pnfs", "spdkcsi-test-pnfs"
		label := metav1.ListOptions{LabelSelector: "app=" + podName}

		pnfsVolume(f, ns, pvcName, podName)

		ginkgo.By("verify the mount is NFSv4.2, which xattr-backed bucket metadata requires")
		opts, _ := execCommandInPod(f, "grep -m1 ' /spdkvol ' /proc/self/mounts", ns, &label)
		gomega.Expect(opts).To(gomega.ContainSubstring("nfs4"),
			"/spdkvol should be an NFSv4 mount, got: %s", opts)
		gomega.Expect(opts).To(gomega.ContainSubstring("vers=4.2"),
			"GETXATTR/SETXATTR do not exist before NFSv4.2, got: %s", opts)

		ginkgo.By("verify the volume is writable and reads back")
		out, stderr := execCommandInPod(f,
			"echo pnfs-ok > /spdkvol/probe && cat /spdkvol/probe", ns, &label)
		gomega.Expect(stderr).To(gomega.BeEmpty(), "write and read on a pNFS volume should succeed")
		gomega.Expect(strings.TrimSpace(out)).To(gomega.Equal("pnfs-ok"))
	})

	ginkgo.It("writes reach the storage nodes without passing through the metadata server", func() {
		ns := f.Namespace.Name
		const pvcName, podName = "spdkcsi-pvc-pnfs-direct", "spdkcsi-test-pnfs-direct"
		label := metav1.ListOptions{LabelSelector: "app=" + podName}

		pnfsVolume(f, ns, pvcName, podName)

		ginkgo.By("read the client's per-operation counters before writing")
		before := nfsOpCounts(f, ns, &label)

		ginkgo.By(fmt.Sprintf("write %d bytes and flush them", probeBytes))
		_, stderr := execCommandInPod(f, fmt.Sprintf(
			"dd if=/dev/urandom of=/spdkvol/probe bs=1M count=%d conv=fsync 2>/dev/null", probeBytes>>20),
			ns, &label)
		gomega.Expect(stderr).To(gomega.BeEmpty(), "writing the probe file should succeed")

		ginkgo.By("confirm the bytes were actually written")
		// Without this the assertion below passes on a volume nothing was ever
		// written to, which is the one way "no NFS WRITEs" means nothing.
		size, _ := execCommandInPod(f, "stat -c %s /spdkvol/probe", ns, &label)
		gomega.Expect(strings.TrimSpace(size)).To(gomega.Equal(strconv.Itoa(probeBytes)),
			"the probe file should be %d bytes", probeBytes)

		after := nfsOpCounts(f, ns, &label)

		ginkgo.By("verify the client was handed a layout")
		// A client that got none has nothing to write through but the server,
		// and falls back to doing exactly that without saying so.
		gomega.Expect(after["LAYOUTGET"]-before["LAYOUTGET"]).To(gomega.BeNumerically(">", 0),
			"the client issued no LAYOUTGET, so it never asked for a layout")

		ginkgo.By("verify no data went through the metadata server")
		gomega.Expect(after["WRITE"]-before["WRITE"]).To(gomega.BeZero(),
			"the client issued %d NFS WRITEs for %d bytes, so the data routed through the metadata "+
				"server instead of going to the storage nodes directly",
			after["WRITE"]-before["WRITE"], probeBytes)

		ginkgo.By("verify the extent was committed back to the metadata server")
		// The counterpart of the bypass: the data went around the MDS, so the
		// client has to tell it what it wrote, or the file's size is never
		// updated for anybody else.
		gomega.Expect(after["LAYOUTCOMMIT"]-before["LAYOUTCOMMIT"]).To(gomega.BeNumerically(">", 0),
			"the client issued no LAYOUTCOMMIT, so the metadata server was never told what it wrote")
	})

	ginkgo.It("an expanded volume keeps writing straight to the storage nodes", func() {
		ns := f.Namespace.Name
		const pvcName, podName = "spdkcsi-pvc-pnfs-grow", "spdkcsi-test-pnfs-grow"
		label := metav1.ListOptions{LabelSelector: "app=" + podName}

		pnfsVolume(f, ns, pvcName, podName)

		ginkgo.By("confirm the data path is direct before growing anything")
		assertWritesBypassTheMDS(f, ns, &label, "before")

		ginkgo.By("expand the claim")
		expandPVC(f, ns, pvcName, "2Gi")

		// Growing the namespace invalidates the client's cached pNFS block
		// device, and whoever causes the next I/O resolves it again in their own
		// mount namespace. A pod's /dev has no disk/, so a client left to
		// rediscover it on its own fails and routes through the metadata server
		// from then on, silently. This is that regression.
		ginkgo.By("verify the data path is still direct after growing")
		assertWritesBypassTheMDS(f, ns, &label, "after")
	})

	ginkgo.It("a snapshot of a pNFS volume becomes ready", func() {
		ns := f.Namespace.Name
		const pvcName, podName = "spdkcsi-pvc-pnfs-snap", "spdkcsi-test-pnfs-snap"
		const snapName = "spdkcsi-snap-pnfs"

		pnfsVolume(f, ns, pvcName, podName)

		// The volume handle is the backing lvol's, so a snapshot addresses it
		// without knowing an export is in front of it. That is the whole reason
		// the handle carries no export of its own.
		ginkgo.By("snapshot the claim")
		framework.ExpectNoError(applyInline(ns, snapshotYAML(snapName, pvcName)), "create the snapshot")
		ginkgo.DeferCleanup(func() { deleteInline(ns, "volumesnapshot", snapName) })

		framework.ExpectNoError(
			waitForSnapshotReady(ns, snapName, 5*time.Minute), "wait for the pNFS snapshot")
	})

	ginkgo.It("a pNFS claim naming a data source is refused rather than half-made", func() {
		ns := f.Namespace.Name
		const sourcePVC, sourcePod = "spdkcsi-pvc-pnfs-src", "spdkcsi-test-pnfs-src"
		const clonePVC, clonePod = "spdkcsi-pvc-pnfs-clone", "spdkcsi-test-pnfs-clone"

		pnfsVolume(f, ns, sourcePVC, sourcePod)

		// A clone carries the source's filesystem, so assembly would find the
		// device non-blank, skip the mkfs, and mount it as XFS, which it may not
		// be. Refusing is the difference between a failure and an export that
		// half-works.
		ginkgo.By("ask for a pNFS clone of it")
		framework.ExpectNoError(
			createClonedRWXPVC(f.ClientSet, ns, clonePVC, ns+"-"+sourcePod+"-sc", sourcePVC, 1<<30),
			"create the cloned claim")
		ginkgo.DeferCleanup(func() { deletePVCByName(f.ClientSet, ns, clonePVC) })

		framework.ExpectNoError(
			createPodForPVC(f.ClientSet, ns, clonePod, clonePVC), "create the clone's pod")
		ginkgo.DeferCleanup(func() { deletePodByName(f.ClientSet, ns, clonePod) })

		ginkgo.By("it stays Pending rather than binding to something half-made")
		assertPVCStaysPending(f.ClientSet, ns, clonePVC, 90*time.Second)
	})

	ginkgo.It("two pods on different nodes write to one volume", func() {
		ns := f.Namespace.Name
		const pvcName = "spdkcsi-pvc-pnfs-rwx"
		const firstPod, secondPod = "spdkcsi-test-pnfs-a", "spdkcsi-test-pnfs-b"

		nodes := schedulableNodeNames(f.ClientSet)
		if len(nodes) < 2 {
			ginkgo.Skip("ReadWriteMany across nodes needs two schedulable nodes")
		}

		scName := ns + "-pnfs-sc"
		createStorageClass(f, scName, map[string]string{scParamFSType: pnfsFSType}, nil)
		ginkgo.DeferCleanup(func() { deleteStorageClass(f.ClientSet, scName) })

		framework.ExpectNoError(
			createRWXPVC(f.ClientSet, ns, pvcName, scName, 1<<30), "create the pNFS PVC")
		ginkgo.DeferCleanup(func() { deletePVCByName(f.ClientSet, ns, pvcName) })

		for pod, node := range map[string]string{firstPod: nodes[0], secondPod: nodes[1]} {
			framework.ExpectNoError(
				createPodForPVCOnNode(f.ClientSet, ns, pod, pvcName, node), "create pod %s", pod)
			ginkgo.DeferCleanup(func() { deletePodByName(f.ClientSet, ns, pod) })
		}

		for _, pod := range []string{firstPod, secondPod} {
			framework.ExpectNoError(
				waitForTestPodReady(f.ClientSet, 5*time.Minute, ns, pod), "wait for pod %s", pod)
		}

		first := metav1.ListOptions{LabelSelector: "app=" + firstPod}
		second := metav1.ListOptions{LabelSelector: "app=" + secondPod}

		ginkgo.By("write from the first node")
		_, stderr := execCommandInPod(f, "echo from-a > /spdkvol/a && sync", ns, &first)
		gomega.Expect(stderr).To(gomega.BeEmpty(), "the first pod should be able to write")

		ginkgo.By("read it on the second node, and write back")
		out, stderr := execCommandInPod(f, "cat /spdkvol/a && echo from-b > /spdkvol/b && sync", ns, &second)
		gomega.Expect(stderr).To(gomega.BeEmpty(), "the second pod should see the first pod's file")
		gomega.Expect(out).To(gomega.ContainSubstring("from-a"))

		ginkgo.By("read the second node's file back on the first")
		out, _ = execCommandInPod(f, "cat /spdkvol/b", ns, &first)
		gomega.Expect(strings.TrimSpace(out)).To(gomega.Equal("from-b"))
	})
})

// pnfsVolume provisions a pNFS class, a ReadWriteMany claim, and one pod on it,
// and returns once the pod is running. Every cleanup is registered here.
func pnfsVolume(f *framework.Framework, ns, pvcName, podName string) {
	scName := ns + "-" + podName + "-sc"

	ginkgo.By("create a StorageClass with fstype " + pnfsFSType)
	createStorageClass(f, scName, map[string]string{scParamFSType: pnfsFSType}, nil)
	ginkgo.DeferCleanup(func() { deleteStorageClass(f.ClientSet, scName) })

	ginkgo.By("create a ReadWriteMany PVC")
	framework.ExpectNoError(
		createRWXPVC(f.ClientSet, ns, pvcName, scName, 1<<30), "create the pNFS PVC")
	ginkgo.DeferCleanup(func() { deletePVCByName(f.ClientSet, ns, pvcName) })

	ginkgo.By("create a pod that mounts it")
	framework.ExpectNoError(
		createPodForPVC(f.ClientSet, ns, podName, pvcName), "create the pNFS test pod")
	ginkgo.DeferCleanup(func() { deletePodByName(f.ClientSet, ns, podName) })

	ginkgo.By("wait for the pod to be ready, which is the export assembled and mounted")
	framework.ExpectNoError(
		waitForTestPodReady(f.ClientSet, 5*time.Minute, ns, podName), "wait for the pNFS test pod")
}

// nfsOpCounts is what the client reports it has issued against its NFS mount.
func nfsOpCounts(f *framework.Framework, ns string, pod *metav1.ListOptions) map[string]int64 {
	out, _ := execCommandInPod(f, "cat /proc/self/mountstats", ns, pod)
	counts, err := parseNFSOpCounts(out, "/spdkvol")
	framework.ExpectNoError(err, "read the NFS operation counters")
	return counts
}

// createRWXPVC writes a ReadWriteMany claim, which is what a pNFS volume is for
// and what the block path refuses.
func createRWXPVC(c kubernetes.Interface, ns, pvcName, scName string, size int64) error {
	_, err := c.CoreV1().PersistentVolumeClaims(ns).Create(context.Background(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: pvcName},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &scName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *resource.NewQuantity(size, resource.BinarySI),
				},
			},
		},
	}, metav1.CreateOptions{})
	return err
}

// createPodForPVCOnNode is createPodForPVC pinned to one node, so that a
// ReadWriteMany spec is about two nodes rather than about two pods that both
// landed on one.
func createPodForPVCOnNode(c kubernetes.Interface, ns, podName, pvcName, nodeName string) error {
	_, err := c.CoreV1().Pods(ns).Create(context.Background(), &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   podName,
			Labels: map[string]string{"app": podName},
		},
		Spec: corev1.PodSpec{
			NodeSelector: map[string]string{corev1.LabelHostname: nodeName},
			Containers: []corev1.Container{{
				Name:         "alpine",
				Image:        "alpine:3",
				Command:      []string{"sleep", "365d"},
				VolumeMounts: []corev1.VolumeMount{{Name: "vol", MountPath: "/spdkvol"}},
			}},
			Volumes: []corev1.Volume{{
				Name: "vol",
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvcName},
				},
			}},
		},
	}, metav1.CreateOptions{})
	return err
}

// deletePVCByName removes a claim, logging rather than failing: it runs in a
// cleanup, where the spec's own result is what matters.
func deletePVCByName(c kubernetes.Interface, ns, pvcName string) {
	if err := c.CoreV1().PersistentVolumeClaims(ns).
		Delete(context.Background(), pvcName, metav1.DeleteOptions{}); err != nil {
		framework.Logf("failed to delete PVC %s: %v", pvcName, err)
	}
}

// schedulableNodeNames are the nodes a pod can land on: Ready, and not tainted
// against ordinary workloads.
func schedulableNodeNames(c kubernetes.Interface) []string {
	list, err := c.CoreV1().Nodes().List(context.Background(), metav1.ListOptions{})
	framework.ExpectNoError(err, "list nodes")

	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		node := &list.Items[i]
		if node.Spec.Unschedulable || !nodeIsReady(node) || hasNoScheduleTaint(node) {
			continue
		}
		names = append(names, node.Name)
	}
	return names
}

func nodeIsReady(node *corev1.Node) bool {
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func hasNoScheduleTaint(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute {
			return true
		}
	}
	return false
}

// assertWritesBypassTheMDS writes probeBytes and asserts that none of it went
// through the metadata server.
//
// The counters are the only evidence available. A client whose layout was
// refused writes the same bytes to the same file and reports the same success,
// and the difference is visible here and nowhere else.
func assertWritesBypassTheMDS(f *framework.Framework, ns string, pod *metav1.ListOptions, stage string) {
	before := nfsOpCounts(f, ns, pod)

	file := "/spdkvol/probe-" + stage
	_, stderr := execCommandInPod(f, fmt.Sprintf(
		"dd if=/dev/urandom of=%s bs=1M count=%d conv=fsync 2>/dev/null", file, probeBytes>>20),
		ns, pod)
	gomega.Expect(stderr).To(gomega.BeEmpty(), "writing the probe file %s should succeed", stage)

	// Without this, "no NFS WRITEs" is also what a volume nobody wrote to says.
	size, _ := execCommandInPod(f, "stat -c %s "+file, ns, pod)
	gomega.Expect(strings.TrimSpace(size)).To(gomega.Equal(strconv.Itoa(probeBytes)),
		"the probe file %s should be %d bytes", stage, probeBytes)

	after := nfsOpCounts(f, ns, pod)

	gomega.Expect(after["LAYOUTGET"]-before["LAYOUTGET"]).To(gomega.BeNumerically(">", 0),
		"%s: the client issued no LAYOUTGET, so it never asked for a layout", stage)
	gomega.Expect(after["WRITE"]-before["WRITE"]).To(gomega.BeZero(),
		"%s: the client issued %d NFS WRITEs for %d bytes, so the data routed through the "+
			"metadata server instead of going to the storage nodes directly",
		stage, after["WRITE"]-before["WRITE"], probeBytes)
	gomega.Expect(after["LAYOUTCOMMIT"]-before["LAYOUTCOMMIT"]).To(gomega.BeNumerically(">", 0),
		"%s: the client issued no LAYOUTCOMMIT, so the metadata server was never told what it wrote",
		stage)
}

// expandPVC grows the claim and waits for the capacity it reports to follow.
//
// The status is what is waited on rather than the spec: the request is recorded
// immediately, and only the status says the storage and the export moved.
func expandPVC(f *framework.Framework, ns, pvcName, size string) {
	patch := []byte(`{"spec":{"resources":{"requests":{"storage":"` + size + `"}}}}`)
	_, err := f.ClientSet.CoreV1().PersistentVolumeClaims(ns).Patch(
		context.Background(), pvcName, types.MergePatchType, patch, metav1.PatchOptions{})
	framework.ExpectNoError(err, "patch %s to %s", pvcName, size)

	want := resource.MustParse(size)
	framework.ExpectNoError(wait.PollUntilContextTimeout(
		context.Background(), 5*time.Second, 5*time.Minute, true,
		func(ctx context.Context) (bool, error) {
			pvc, err := f.ClientSet.CoreV1().PersistentVolumeClaims(ns).
				Get(ctx, pvcName, metav1.GetOptions{})
			if err != nil {
				return false, nil
			}
			return pvc.Status.Capacity.Storage().Cmp(want) >= 0, nil
		}), "wait for %s to report %s", pvcName, size)
}

// snapshotYAML is one VolumeSnapshot of a claim. Written out rather than built
// from a typed client, because the suite has no snapshot client and one object
// does not earn one.
func snapshotYAML(name, pvcName string) string {
	return fmt.Sprintf(`apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshot
metadata:
  name: %s
spec:
  volumeSnapshotClassName: %s
  source:
    persistentVolumeClaimName: %s
`, name, snapshotClassName, pvcName)
}

// applyInline applies a manifest this file built, through a temporary file
// because kubectl reads one.
func applyInline(ns, manifest string) error {
	tmp, err := os.CreateTemp("", "e2e-pnfs-*.yaml")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(manifest); err != nil {
		return err
	}
	_ = tmp.Close()
	_, err = e2ekubectl.RunKubectl(ns, "apply", "-f", tmp.Name())
	return err
}

// deleteInline removes what applyInline made. It logs rather than failing: it
// runs in a cleanup, where the spec's own result is what matters.
func deleteInline(ns, kind, name string) {
	if _, err := e2ekubectl.RunKubectl(ns, "delete", kind, name, "--ignore-not-found=true"); err != nil {
		framework.Logf("failed to delete %s %s: %v", kind, name, err)
	}
}

// createClonedRWXPVC is createRWXPVC naming a source claim, which is what makes
// it a clone and what a pNFS class refuses.
func createClonedRWXPVC(c kubernetes.Interface, ns, pvcName, scName, sourcePVC string, size int64) error {
	_, err := c.CoreV1().PersistentVolumeClaims(ns).Create(context.Background(), &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: pvcName},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &scName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteMany},
			DataSource: &corev1.TypedLocalObjectReference{
				Kind: "PersistentVolumeClaim",
				Name: sourcePVC,
			},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: *resource.NewQuantity(size, resource.BinarySI),
				},
			},
		},
	}, metav1.CreateOptions{})
	return err
}

// simplyblockDriverGVR is the resource the pNFS prerequisites read spec.pnfs.mds from.
var simplyblockDriverGVR = schema.GroupVersionResource{
	Group: "storage.simplyblock.io", Version: "v1alpha2", Resource: "simplyblockdrivers",
}

// pnfsPrerequisites reports what keeps this cluster from serving a pNFS
// volume at all: no SimplyblockDriver configuring spec.pnfs.mds, and no node
// labeled kvm-capable=true for the metadata server's QEMU guest. Both are
// reported together, so one run names everything that has to change.
//
// The label is read rather than /dev/kvm probed, because the label is what the
// metadata server's node selector matches.
func pnfsPrerequisites(c kubernetes.Interface, dyn dynamic.Interface) error {
	ctx := context.Background()
	var problems []string

	drivers, err := dyn.Resource(simplyblockDriverGVR).Namespace(metav1.NamespaceAll).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list SimplyblockDrivers: %w", err)
	}
	configured := false
	for i := range drivers.Items {
		if _, found, _ := unstructured.NestedMap(drivers.Items[i].Object, "spec", "pnfs", "mds"); found {
			configured = true
			break
		}
	}
	if !configured {
		problems = append(problems, "no SimplyblockDriver sets spec.pnfs.mds, so every export waits "+
			"in Pending and no claim binds")
	}

	nodes, err := c.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	answers := make([]string, 0, len(nodes.Items))
	capable := false
	for i := range nodes.Items {
		value := nodes.Items[i].Labels[kube.LabelKVMCapable]
		capable = capable || value == trueStr
		answers = append(answers, fmt.Sprintf("%s=%q", nodes.Items[i].Name, value))
	}
	if !capable {
		problems = append(problems, fmt.Sprintf("no node is labeled %s=true, so the metadata server's "+
			"QEMU guest can be scheduled nowhere; the node plugins' \"kvm probe:\" log lines say why "+
			"each node could not open /dev/kvm. Nodes: %v", kube.LabelKVMCapable, answers))
	}

	if len(problems) == 0 {
		return nil
	}
	return errors.New("this cluster cannot serve a pNFS volume: " + strings.Join(problems, "; "))
}

// failWithoutPNFSPrerequisites ends the spec before it creates anything when
// the cluster cannot serve a pNFS volume.
//
// A failure and not a skip, unlike the VDO suite's kernel check: both
// prerequisites are deployment configuration the suite's own setup is
// responsible for, and a skip would have reported the GCP runs green when that
// setup stopped matching the operator.
func failWithoutPNFSPrerequisites(f *framework.Framework) {
	framework.ExpectNoError(pnfsPrerequisites(f.ClientSet, f.DynamicClient))
}
