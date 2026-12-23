// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// U-06 to U-09, U-33, U-34, U-42, and U-43: what reaches which plugin, and what
// must not reach the other.
//
// The pairs matter more than the individual rows. A field that reaches both
// plugins when it should reach one is a rolling restart of every node plugin in
// the cluster for a change somebody made to the controller.

package driver

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/simplyblock/atlas/nqn"
	"github.com/simplyblock/atlas/ptr"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

func containerNamed(containers []corev1.Container, name string) *corev1.Container {
	for i := range containers {
		if containers[i].Name == name {
			return &containers[i]
		}
	}
	return nil
}

func argValue(c *corev1.Container, flag string) (string, bool) {
	for _, a := range c.Args {
		if strings.HasPrefix(a, flag+"=") {
			return strings.TrimPrefix(a, flag+"="), true
		}
	}
	return "", false
}

// U-06: one image versions both plugins, and never two. The image is the
// resolved one rather than the spec's, so the driver a deployment that stated
// nothing runs is the same on both sides.
func TestOneImageReachesBothPlugins(t *testing.T) {
	const resolved = "public.ecr.aws/simply-block/spdkcsi:resolved-not-from-the-spec"

	d := testDriver("simplyblock")
	d.Spec.Image = "quay.io/simplyblock-io/spdkcsi:the-spec-says-something-else"

	node := containerNamed(nodeDaemonSet(d, resolved).Spec.Template.Spec.Containers, "csi-node")
	controller := containerNamed(
		controllerStatefulSet(d, resolved).Spec.Template.Spec.Containers, "csi-controller")
	if node == nil || controller == nil {
		t.Fatal("a plugin container is missing")
	}
	if node.Image != resolved || controller.Image != resolved {
		t.Errorf("node = %q, controller = %q, want both %q", node.Image, controller.Image, resolved)
	}
}

// U-42 and U-43: every sidecar is applied, and each is addressed to this
// driver's own socket rather than to whatever else the cluster runs.
func TestEverySidecarIsAppliedAndAddressedToThisDriver(t *testing.T) {
	d := testDriver("simplyblock")
	sts := controllerStatefulSet(d, testImage)

	want := []string{"csi-provisioner", "csi-snapshotter", "csi-attacher", "csi-resizer", "csi-health-monitor"}
	for _, name := range want {
		c := containerNamed(sts.Spec.Template.Spec.Containers, name)
		if c == nil {
			t.Errorf("%s is not applied", name)
			continue
		}
		addr, ok := argValue(c, "--csi-address")
		if !ok || addr != controllerSocketPath {
			t.Errorf("%s --csi-address = %q, want %q", name, addr, controllerSocketPath)
		}
	}

	registrar := containerNamed(nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers, "csi-registrar")
	if registrar == nil {
		t.Fatal("csi-registrar is not applied")
	}
	if addr, _ := argValue(registrar, "--csi-address"); addr != nodeSocketPath {
		t.Errorf("csi-registrar --csi-address = %q, want the node socket %q", addr, nodeSocketPath)
	}
}

// U-125: every sidecar serves its metrics, on a port it declares and no other
// container of the pod uses. Two sidecars on one port would leave the second in
// a crash loop.
func TestEverySidecarServesItsMetricsOnItsOwnPort(t *testing.T) {
	d := withCSIAddons(testDriver("simplyblock"))
	d.Spec.EnableSnapshotMetadata = ptr.To(true)
	containers := controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers

	used := map[string]string{snapshotMetadataHTTPEndpoint: snapshotMetadataContainer}
	for _, name := range []string{"csi-provisioner", "csi-snapshotter", "csi-attacher", "csi-resizer", "csi-health-monitor"} {
		c := containerNamed(containers, name)
		endpoint, ok := argValue(c, "--http-endpoint")
		if !ok {
			t.Errorf("%s serves no metrics: it has no --http-endpoint", name)
			continue
		}
		if len(c.Ports) != 1 || endpoint != fmt.Sprintf(":%d", c.Ports[0].ContainerPort) {
			t.Errorf("%s listens on %s and declares %v", name, endpoint, c.Ports)
		}
	}
	for _, c := range containers {
		for _, p := range c.Ports {
			key := fmt.Sprintf(":%d", p.ContainerPort)
			if other, taken := used[key]; taken {
				t.Errorf("%s and %s both use port %s", other, c.Name, key)
			}
			used[key] = c.Name
		}
	}
}

// U-44: the snapshotter sidecar belongs to this driver's controller plugin and
// is applied whatever the cluster's own snapshot-controller is doing.
func TestSnapshotterSidecarIsAppliedRegardlessOfTheToggle(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.EnableVolumeSnapshots = ptr.To(false)

	if containerNamed(controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-snapshotter") == nil {
		t.Error("the snapshotter sidecar was dropped, which is the cluster's controller's toggle and not its own")
	}
}

// The csi-addons sidecar is appended after the plugin container (index 6),
// never inserted: controllerStatefulSet's positional tweak (containers[1]'s
// SecurityContext) only stays pointed at the snapshotter if nothing ahead of it
// shifts.
func TestCSIAddonsSidecarIsAppliedAfterThePlugin(t *testing.T) {
	d := withCSIAddons(testDriver("simplyblock"))
	containers := controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers

	if len(containers) != 7 {
		t.Fatalf("got %d containers, want 7", len(containers))
	}
	if containers[5].Name != "csi-controller" || containers[6].Name != "csi-addons" {
		t.Errorf("containers[5:7] = %q, %q, want csi-controller, csi-addons",
			containers[5].Name, containers[6].Name)
	}

	addr, ok := argValue(&containers[6], "--csi-addons-address")
	if !ok || addr != controllerSocketPath {
		t.Errorf("csi-addons --csi-addons-address = %q, want %q", addr, controllerSocketPath)
	}
}

// The sidecar advertises itself as pod://<pod>.<namespace>, never a bare
// ip:port: the controller-manager's own resolveEndpoint (v0.15.0) hard-requires
// url.Parse's Scheme to equal "pod" and rejects everything else with
// "endpoint scheme %q not supported" -- confirmed against a live cluster,
// where passing --controller-ip produced a bare "<ip>:<port>" (no scheme)
// that the controller-manager could never parse, so it kept failing every
// connection attempt and deleting the CSIAddonsNode in a tight loop.
func TestCSIAddonsSidecarAdvertisesItsOwnPod(t *testing.T) {
	d := withCSIAddons(testDriver("simplyblock"))
	c := containerNamed(controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-addons")
	if c == nil {
		t.Fatal("csi-addons is not applied")
	}

	wantFieldPaths := map[string]string{
		"NODE_ID": "spec.nodeName", "POD_NAME": "metadata.name",
		"POD_NAMESPACE": "metadata.namespace", "POD_UID": "metadata.uid",
	}
	for _, e := range c.Env {
		want, known := wantFieldPaths[e.Name]
		if !known {
			continue
		}
		delete(wantFieldPaths, e.Name)
		if e.ValueFrom == nil || e.ValueFrom.FieldRef == nil || e.ValueFrom.FieldRef.FieldPath != want {
			t.Errorf("%s field path = %+v, want %q", e.Name, e.ValueFrom, want)
		}
	}
	for name := range wantFieldPaths {
		t.Errorf("no %s env var", name)
	}

	// Required, not cosmetic: csiaddonsnode.Manager.Node rejects an empty
	// value with "invalid configuration: missing node" before it ever
	// creates the CSIAddonsNode object (confirmed against a live cluster).
	if nodeID, ok := argValue(c, "--node-id"); !ok || nodeID != "$(NODE_ID)" {
		t.Errorf("--node-id = %q, want $(NODE_ID)", nodeID)
	}
	// --controller-ip must NEVER be set: it takes BuildEndpointURL's bare
	// ip:port branch, which this controller-manager version cannot parse.
	if _, ok := argValue(c, "--controller-ip"); ok {
		t.Error("--controller-ip is set; the pod:// addressing scheme requires omitting it")
	}
	if ns, ok := argValue(c, "--leader-election-namespace"); !ok || ns != "$(POD_NAMESPACE)" {
		t.Errorf("--leader-election-namespace = %q, want $(POD_NAMESPACE)", ns)
	}
}

// U-33 and U-34: the driver name reaches the kubelet registration path and the
// hostPath the node plugin mounts, which is what design §9 Q3 says the chart
// writes literally.
func TestDriverNameReachesTheKubeletPaths(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.DriverName = altDriverName
	ds := nodeDaemonSet(d, testImage)

	registrar := containerNamed(ds.Spec.Template.Spec.Containers, "csi-registrar")
	got, ok := argValue(registrar, "--kubelet-registration-path")
	if !ok || got != "/var/lib/kubelet/plugins/"+altDriverName+"/csi.sock" {
		t.Errorf("--kubelet-registration-path = %q, want the path for %q", got, altDriverName)
	}

	var socketDirPath string
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.Name == "socket-dir" {
			socketDirPath = v.HostPath.Path
		}
	}
	if socketDirPath != "/var/lib/kubelet/plugins/"+altDriverName {
		t.Errorf("socket-dir hostPath = %q, want the directory for %q", socketDirPath, altDriverName)
	}
}

// U-36: a non-default driver name leaves the default nowhere in the deployment.
func TestNoObjectCarriesTheDefaultAlongsideAnOverride(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.DriverName = altDriverName

	ds := nodeDaemonSet(d, testImage)
	for _, c := range ds.Spec.Template.Spec.Containers {
		for _, a := range c.Args {
			if strings.Contains(a, DefaultDriverName) {
				t.Errorf("%s carries the default driver name in %q", c.Name, a)
			}
		}
	}
	for _, v := range ds.Spec.Template.Spec.Volumes {
		if v.HostPath != nil && strings.Contains(v.HostPath.Path, DefaultDriverName) {
			t.Errorf("volume %s carries the default driver name in %q", v.Name, v.HostPath.Path)
		}
	}
}

// U-07: the replica count reaches the controller plugin, which is the only one
// that has one. A DaemonSet has as many as there are workers.
func TestReplicasReachTheControllerOnly(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.ControllerReplicas = ptr.To(int32(3))

	sts := controllerStatefulSet(d, testImage)
	if sts.Spec.Replicas == nil || *sts.Spec.Replicas != 3 {
		t.Errorf("replicas = %v, want 3", sts.Spec.Replicas)
	}
}

// U-08: placement is per plugin, and the two do not leak into each other. The
// chart offers both, and swapping them would move the node plugin off the
// workers whose volumes it attaches.
func TestPlacementReachesItsOwnPluginOnly(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.NodeSelector = map[string]string{"storage": "yes"}
	d.Spec.Tolerations = []corev1.Toleration{{Key: "node", Operator: corev1.TolerationOpExists}}
	d.Spec.ControllerNodeSelector = map[string]string{"role": "control"}
	d.Spec.ControllerTolerations = []corev1.Toleration{{Key: "control", Operator: corev1.TolerationOpExists}}

	ds := nodeDaemonSet(d, testImage).Spec.Template.Spec
	sts := controllerStatefulSet(d, testImage).Spec.Template.Spec

	if ds.NodeSelector["storage"] != "yes" || len(ds.NodeSelector) != 1 {
		t.Errorf("node plugin nodeSelector = %v, want only the node pair", ds.NodeSelector)
	}
	if sts.NodeSelector["role"] != "control" || len(sts.NodeSelector) != 1 {
		t.Errorf("controller nodeSelector = %v, want only the controller pair", sts.NodeSelector)
	}
	if len(ds.Tolerations) != 1 || ds.Tolerations[0].Key != "node" {
		t.Errorf("node plugin tolerations = %v, want only the node one", ds.Tolerations)
	}
	if len(sts.Tolerations) != 1 || sts.Tolerations[0].Key != "control" {
		t.Errorf("controller tolerations = %v, want only the controller one", sts.Tolerations)
	}
}

// U-09: the resource blocks reach their own plugin and not the other.
func TestResourcesReachTheirOwnPlugin(t *testing.T) {
	nodeReq := corev1.ResourceRequirements{Limits: corev1.ResourceList{"cpu": resource.MustParse("2")}}
	ctrlReq := corev1.ResourceRequirements{Limits: corev1.ResourceList{"cpu": resource.MustParse("1")}}

	d := testDriver("simplyblock")
	d.Spec.NodeResources = nodeReq
	d.Spec.ControllerResources = ctrlReq

	node := containerNamed(nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers, "csi-node")
	if got := node.Resources.Limits.Cpu().String(); got != "2" {
		t.Errorf("node plugin cpu limit = %s, want 2", got)
	}
	controller := containerNamed(controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-controller")
	if got := controller.Resources.Limits.Cpu().String(); got != "1" {
		t.Errorf("controller plugin cpu limit = %s, want 1", got)
	}
	// The registrar is the node plugin's sidecar and takes no resource block:
	// the chart gives it none, and inventing one is a restart nobody asked for.
	registrar := containerNamed(nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers, "csi-registrar")
	if len(registrar.Resources.Limits) != 0 {
		t.Errorf("csi-registrar has limits it did not have before: %v", registrar.Resources.Limits)
	}
}

// The node plugin runs privileged with SYS_ADMIN and SYS_MODULE, because it
// loads the NVMe-oF transports and mounts filesystems in the host namespace.
// Losing that is losing every attach in the cluster, so it is asserted rather
// than assumed.
func TestNodePluginKeepsThePrivilegeItNeeds(t *testing.T) {
	ds := nodeDaemonSet(testDriver("simplyblock"), testImage)
	spec := ds.Spec.Template.Spec

	node := containerNamed(spec.Containers, "csi-node")
	sc := node.SecurityContext
	if sc == nil || sc.Privileged == nil || !*sc.Privileged {
		t.Fatal("the node plugin is not privileged")
	}
	caps := map[corev1.Capability]bool{}
	for _, c := range sc.Capabilities.Add {
		caps[c] = true
	}
	if !caps["SYS_ADMIN"] || !caps["SYS_MODULE"] {
		t.Errorf("capabilities = %v, want SYS_ADMIN and SYS_MODULE", sc.Capabilities.Add)
	}
	if !spec.HostNetwork || spec.DNSPolicy != corev1.DNSClusterFirstWithHostNet {
		t.Errorf("hostNetwork = %v with dnsPolicy %q, want host networking with the matching policy",
			spec.HostNetwork, spec.DNSPolicy)
	}
}

// The controller plugin speaks only to the control plane, the link hub, and the
// API server, all of them Services, so it has no use for a worker's network.
func TestTheControllerPluginRunsOnThePodNetwork(t *testing.T) {
	spec := controllerStatefulSet(testDriver("simplyblock"), testImage).Spec.Template.Spec

	if spec.HostNetwork || spec.DNSPolicy == corev1.DNSClusterFirstWithHostNet {
		t.Errorf("hostNetwork = %v with dnsPolicy %q, want the pod network",
			spec.HostNetwork, spec.DNSPolicy)
	}
}

// The postStart hook loads the NVMe-oF transports and gives the host a stable
// NVMe identity, and does not probe for VDO: that moved into the node plugin,
// where what it finds reaches the pod's log instead of nowhere
// (csi-driver/internal/csi/node/capability.go).
func TestNodePluginPostStartLoadsTheTransports(t *testing.T) {
	ds := nodeDaemonSet(testDriver("simplyblock"), testImage)
	spec := ds.Spec.Template.Spec

	node := containerNamed(spec.Containers, "csi-node")
	script := node.Lifecycle.PostStart.Exec.Command[2]
	for _, want := range []string{"modprobe nvme-tcp", "modprobe nvme-rdma", "/etc/nvme/hostnqn"} {
		if !strings.Contains(script, want) {
			t.Errorf("postStart script missing %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "vdo") {
		t.Errorf("the postStart hook still probes for VDO, where nothing can read what it found:\n%s", script)
	}
	if volumeNamed(spec.Volumes, "vdo-capable") != nil {
		t.Error("the DaemonSet still carries the host path the marker file needed")
	}
}

// The two plugins mount the configuration and credentials this deployment's own
// objects hold, not another deployment's.
func TestBothPluginsMountThisDeploymentsConfiguration(t *testing.T) {
	d := testDriver("tenant-b")
	n := names(d)

	for _, volumes := range [][]corev1.Volume{
		nodeDaemonSet(d, testImage).Spec.Template.Spec.Volumes,
		controllerStatefulSet(d, testImage).Spec.Template.Spec.Volumes,
	} {
		for _, v := range volumes {
			switch v.Name {
			case "csi-config":
				if v.ConfigMap.Name != n.configMap {
					t.Errorf("csi-config = %q, want %q", v.ConfigMap.Name, n.configMap)
				}
			case "csi-secret":
				if v.Secret.SecretName != n.secretV2 {
					t.Errorf("csi-secret = %q, want %q", v.Secret.SecretName, n.secretV2)
				}
			}
		}
	}
}

// The pull policy defaults to Always, because the default image is a moving
// tag. IfNotPresent against a tag that moved leaves half the workers on the old
// plugin, which is a skew inside one deployment that nothing reports.
func TestPullPolicyDefaultsAndOverrides(t *testing.T) {
	d := testDriver("simplyblock")
	if got := pullPolicy(d); got != corev1.PullAlways {
		t.Errorf("default pull policy = %q, want Always", got)
	}

	d.Spec.ImagePullPolicy = corev1.PullIfNotPresent
	if got := pullPolicy(d); got != corev1.PullIfNotPresent {
		t.Errorf("pull policy = %q, want the spec's IfNotPresent", got)
	}
	for _, c := range nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers {
		if c.ImagePullPolicy != corev1.PullIfNotPresent {
			t.Errorf("%s pull policy = %q, want the spec's IfNotPresent", c.Name, c.ImagePullPolicy)
		}
	}
}

// The csi-snapshotter sidecar drives the GroupController for a
// VolumeGroupSnapshot only when the CSIVolumeGroupSnapshot feature gate is on
// (design-consistency-groups.md §9, P0-4). The chart carried the flag before
// the deployment moved into the operator, so the sidecar must carry it here.
func TestSnapshotterSidecarEnablesGroupSnapshots(t *testing.T) {
	d := testDriver("simplyblock")
	snapshotter := containerNamed(
		controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-snapshotter")
	if snapshotter == nil {
		t.Fatal("no csi-snapshotter sidecar")
	}
	if !slices.Contains(snapshotter.Args, "--feature-gates=CSIVolumeGroupSnapshot=true") {
		t.Errorf("snapshotter args carry no CSIVolumeGroupSnapshot gate: %v", snapshotter.Args)
	}
}

// Regression: 2026-11-17-striped-snapshot-retry (PR #922 review). The
// csi-snapshotter sidecar named no VolumeSnapshotContent in CreateSnapshot, so
// the driver had nowhere to seal a finished striped snapshot, and a retry froze
// the workload again and answered a new ID. The provisioner already carried the
// flag; the snapshotter must too.
func TestSnapshotterSidecarNamesTheContent(t *testing.T) {
	d := testDriver("simplyblock")
	snapshotter := containerNamed(
		controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-snapshotter")
	if snapshotter == nil {
		t.Fatal("no csi-snapshotter sidecar")
	}
	if !slices.Contains(snapshotter.Args, "--extra-create-metadata=true") {
		t.Errorf("snapshotter args carry no --extra-create-metadata: %v", snapshotter.Args)
	}
}

// Both plugins' pods are marked for the log collector.
//
// Regression: 2026-10-06-graylog-receives-nothing — neither plugin was marked:
// not the node plugin, which connects and disconnects every NVMe path a volume
// uses, and not the controller, which creates, expands, and snapshots them. So
// their logs never reached Graylog.
func TestBothPluginsAreShippedToTheLogCollector(t *testing.T) {
	d := testDriver("simplyblock")

	for name, template := range map[string]map[string]string{
		"node plugin":       nodeDaemonSet(d, testImage).Spec.Template.Annotations,
		"controller plugin": controllerStatefulSet(d, testImage).Spec.Template.Annotations,
	} {
		if got := template[utils.AnnotationLogCollector]; got != "true" {
			t.Errorf("%s pod template %s = %q, want \"true\"",
				name, utils.AnnotationLogCollector, got)
		}
	}
}

// The hook writes the host NQN the CSI node plugin reads back with
// nqn.DefaultHost and publishes for a two-node fence, so both spell it from
// the same rule.
func TestNodePostStartScriptWritesTheDefaultHostNQN(t *testing.T) {
	want := `echo "` + nqn.NVMeHost("$(cat /etc/nvme/hostid)") + `" > ` + nqn.DefaultHostNQNFile
	if !strings.Contains(nodePostStartScript, want) {
		t.Errorf("postStart script does not write %q:\n%s", want, nodePostStartScript)
	}
	if !strings.Contains(nodePostStartScript, "uuidgen > "+nqn.PersistedHostIDFile) {
		t.Errorf("postStart script does not persist the hostid in %s:\n%s",
			nqn.PersistedHostIDFile, nodePostStartScript)
	}
}

// The node plugin stages new volumes behind the device-mapper indirection unless
// it is told otherwise, so a deployment that states nothing renders nothing: an
// operator upgrade does not change the node plugin's template, and does not
// restart it on every node.
func TestDeviceMapperIndirectionIsTheNodePluginsDefault(t *testing.T) {
	node := containerNamed(nodeDaemonSet(testDriver("simplyblock"), testImage).Spec.Template.Spec.Containers, "csi-node")
	if e := envNamed(node, "SPDKCSI_DM_INDIRECTION"); e != nil {
		t.Errorf("SPDKCSI_DM_INDIRECTION = %q on a driver that leaves the indirection on, want it unset", e.Value)
	}
}

// Turning the indirection off reaches the node plugin, which stages, and not
// the controller plugin, which never touches a host's devices: a change that
// reached both would restart the controller for nothing.
func TestDisablingDeviceMapperIndirectionReachesOnlyTheNodePlugin(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.DisableDeviceMapperIndirection = true

	node := containerNamed(nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers, "csi-node")
	if e := envNamed(node, "SPDKCSI_DM_INDIRECTION"); e == nil || e.Value != "false" {
		t.Errorf("node plugin SPDKCSI_DM_INDIRECTION = %v, want \"false\"", e)
	}
	controller := containerNamed(controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-controller")
	if e := envNamed(controller, "SPDKCSI_DM_INDIRECTION"); e != nil {
		t.Errorf("the controller plugin carries SPDKCSI_DM_INDIRECTION = %q", e.Value)
	}
}

// U-115: maxAttachedVolumesPerWorker reaches the node plugin, which reports it
// to the scheduler, and not the controller plugin, which attaches nothing on a
// worker: a change that reached both would restart the controller for nothing.
func TestAttachedVolumeLimitReachesOnlyTheNodePlugin(t *testing.T) {
	d := testDriver("simplyblock")
	d.Spec.MaxAttachedVolumesPerWorker = 40

	node := containerNamed(nodeDaemonSet(d, testImage).Spec.Template.Spec.Containers, "csi-node")
	if v, ok := argValue(node, "--max-attached-volumes-per-worker"); !ok || v != "40" {
		t.Errorf("node plugin --max-attached-volumes-per-worker = %q (set: %v), want \"40\"", v, ok)
	}
	controller := containerNamed(controllerStatefulSet(d, testImage).Spec.Template.Spec.Containers, "csi-controller")
	if v, ok := argValue(controller, "--max-attached-volumes-per-worker"); ok {
		t.Errorf("the controller plugin carries --max-attached-volumes-per-worker=%s", v)
	}
}

// U-116: no limit renders no flag, so a driver that sets none keeps the node
// plugin's template as it was and an operator upgrade restarts no node plugin.
func TestNoAttachedVolumeLimitRendersNothing(t *testing.T) {
	node := containerNamed(nodeDaemonSet(testDriver("simplyblock"), testImage).Spec.Template.Spec.Containers, "csi-node")
	if v, ok := argValue(node, "--max-attached-volumes-per-worker"); ok {
		t.Errorf("a driver with no limit renders --max-attached-volumes-per-worker=%s", v)
	}
}

// U-111: enableNVMeTCPModuleInstall adds the nvme-tcp-module init container.
// It runs the driver's own image under the driver's pull policy, so a mirrored
// or air-gapped registry needs nothing more, and it reaches the host through a
// mount of its root rather than the host's PID namespace, which would otherwise
// stay shared with the long-running plugin containers.
func TestNVMeTCPModuleInstallAddsTheInitContainer(t *testing.T) {
	const resolved = "registry.example/simplyblock/spdkcsi:resolved"
	d := testDriver("simplyblock")
	d.Spec.EnableNVMeTCPModuleInstall = ptr.To(true)
	d.Spec.ImagePullPolicy = corev1.PullIfNotPresent

	pod := nodeDaemonSet(d, resolved).Spec.Template.Spec
	init := containerNamed(pod.InitContainers, "nvme-tcp-module")
	if init == nil {
		t.Fatal("no nvme-tcp-module init container")
	}
	if init.Image != resolved || init.ImagePullPolicy != corev1.PullIfNotPresent {
		t.Errorf("image = %q %q, want the driver's %q %q",
			init.Image, init.ImagePullPolicy, resolved, corev1.PullIfNotPresent)
	}
	if init.SecurityContext == nil || init.SecurityContext.Privileged == nil ||
		!*init.SecurityContext.Privileged {
		t.Error("init container is not privileged")
	}
	if pod.HostPID {
		t.Error("hostPID = true, the plugin containers would share the host's PID namespace")
	}

	var hostRoot string
	for _, m := range init.VolumeMounts {
		if m.MountPath == "/host" {
			hostRoot = m.Name
		}
	}
	if hostRoot == "" {
		t.Fatal("the host's root is not mounted at /host")
	}
	for _, v := range pod.Volumes {
		if v.Name == hostRoot && (v.HostPath == nil || v.HostPath.Path != "/") {
			t.Errorf("volume %q = %+v, want hostPath /", hostRoot, v.VolumeSource)
		}
	}
	for _, c := range pod.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == hostRoot {
				t.Errorf("container %q mounts the host's root, only the init container may", c.Name)
			}
		}
	}
}

// U-112: unset or false adds neither the init container nor the host root
// volume, so the pod spec of a deployment that never set the field is the one
// the chart rendered.
func TestNVMeTCPModuleInstallOffAddsNothing(t *testing.T) {
	for _, enable := range []*bool{nil, ptr.To(false)} {
		d := testDriver("simplyblock")
		d.Spec.EnableNVMeTCPModuleInstall = enable

		pod := nodeDaemonSet(d, "img").Spec.Template.Spec
		if containerNamed(pod.InitContainers, "nvme-tcp-module") != nil {
			t.Errorf("enable = %v: nvme-tcp-module init container present", enable)
		}
		if pod.HostPID {
			t.Errorf("enable = %v: hostPID = true", enable)
		}
		for _, v := range pod.Volumes {
			if v.HostPath != nil && v.HostPath.Path == "/" {
				t.Errorf("enable = %v: volume %q mounts the host's root", enable, v.Name)
			}
		}
	}
}
