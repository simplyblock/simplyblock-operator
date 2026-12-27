// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What CreateVolume decides about a new volume's filesystem: which types it
// refuses, the layout it writes into the volume context, and the nodes it pins
// the volume to.

package controller

import (
	"context"
	"maps"
	"testing"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8sfake "k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/atlas/kube"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

const (
	block4K  = "4096"
	block8K  = "8192"
	block16K = "16384"
)

// clusterNodes is a Kubernetes cluster whose nodes run the driver and carry the
// capability label with the given values, and one node that does not run it.
// An empty value is a node without the label.
func clusterNodes(labels ...string) []runtime.Object {
	objects := make([]runtime.Object, 0, 2+2*len(labels))
	objects = append(objects,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"}},
		&storagev1.CSINode{
			ObjectMeta: metav1.ObjectMeta{Name: "elsewhere"},
			Spec:       storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: "other.csi"}}},
		},
	)
	for i, label := range labels {
		name := "node-" + string(rune('a'+i))
		node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}
		if label != "" {
			node.Labels = map[string]string{kube.LabelXFSLargeBlockCapable: label}
		}
		objects = append(objects, node, &storagev1.CSINode{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       storagev1.CSINodeSpec{Drivers: []storagev1.CSINodeDriver{{Name: testDriverName}}},
		})
	}
	return objects
}

// assertLayout checks the context keys the node formats from, and that the
// volume is pinned exactly when its blocks are larger than 4 KiB.
func assertLayout(t *testing.T, vol *csi.Volume, stripe, block string) {
	t.Helper()
	vc := vol.GetVolumeContext()
	if vc[csicommon.CtxECStripeBytes] != stripe || vc[csicommon.CtxXFSBlockBytes] != block {
		t.Errorf("stripe %q, block %q, want %q and %q",
			vc[csicommon.CtxECStripeBytes], vc[csicommon.CtxXFSBlockBytes], stripe, block)
	}
	pinned := false
	for _, topology := range vol.GetAccessibleTopology() {
		pinned = pinned || topology.GetSegments()[kube.LabelXFSLargeBlockCapable] == "true"
	}
	if want := block != "" && block != block4K; pinned != want {
		t.Errorf("pinned to large-block nodes = %t, want %t", pinned, want)
	}
}

func TestCreateVolumeLaysOutXFS(t *testing.T) {
	capable := clusterNodes("true", "true")
	for name, tt := range map[string]struct {
		ndcs, clusterNDCS int
		nodes             []runtime.Object
		params            map[string]string
		fsType            string
		stripe, block     string
	}{
		"ndcs 1":                   {ndcs: 1, nodes: capable, stripe: block4K, block: block4K},
		"ndcs 2":                   {ndcs: 2, nodes: capable, stripe: block8K, block: block8K},
		"ndcs 4":                   {ndcs: 4, nodes: capable, stripe: block16K, block: block16K},
		"ndcs 4, xfs named":        {ndcs: 4, nodes: capable, fsType: "xfs", stripe: block16K, block: block16K},
		"the cluster's scheme":     {clusterNDCS: 2, nodes: capable, stripe: block8K, block: block8K},
		"the volume's scheme wins": {ndcs: 4, clusterNDCS: 2, nodes: capable, stripe: block16K, block: block16K},
		"no scheme known":          {nodes: capable},
		"unknown scheme":           {ndcs: 3, nodes: capable},
		"one node too old":         {ndcs: 4, nodes: clusterNodes("true", "false"), stripe: block16K, block: block4K},
		"one node not probed yet":  {ndcs: 2, nodes: clusterNodes("true", ""), stripe: block8K, block: block4K},
		"no node runs the driver":  {ndcs: 2, nodes: clusterNodes(), stripe: block8K, block: block4K},
		"no Kubernetes client":     {ndcs: 2, stripe: block8K, block: block4K},
		"class says auto": {
			ndcs: 2, nodes: capable,
			params: map[string]string{kube.ParamXFSBlockSize: "auto"}, stripe: block8K, block: block8K,
		},
		"class forces 4k": {
			ndcs: 2, nodes: capable,
			params: map[string]string{kube.ParamXFSBlockSize: "4K"}, stripe: block8K, block: block4K,
		},
		"class states its own layout": {
			ndcs: 2, nodes: capable,
			params: map[string]string{"xfs_su": "64k", "xfs_sw": "2"}, stripe: block8K, block: block4K,
		},
		"VDO": {
			ndcs: 2, nodes: capable,
			params: map[string]string{kube.ParamClientCompression: "true"},
		},
		"the class's scheme is stale": {
			ndcs: 2, nodes: capable,
			params: map[string]string{"distr_ndcs": "4"}, stripe: block8K, block: block8K,
		},
		"the class names our keys": {
			nodes:  capable,
			params: map[string]string{csicommon.CtxXFSBlockBytes: block16K, csicommon.CtxECStripeBytes: block16K},
		},
	} {
		t.Run(name, func(t *testing.T) {
			mock := newMockSBCLI()
			defer mock.Close()
			mock.volumeNDCS, mock.clusterNDCS = tt.ndcs, tt.clusterNDCS
			cs := newTestControllerServer(t, mock)
			if tt.nodes != nil {
				cs.kubeClient = k8sfake.NewClientset(tt.nodes...)
			}
			req := basicCreateVolumeRequest("pvc-xfs")
			req.VolumeCapabilities[0].GetMount().FsType = tt.fsType
			maps.Copy(req.Parameters, tt.params)

			resp, err := cs.CreateVolume(context.Background(), req)
			if err != nil {
				t.Fatalf("CreateVolume: %v", err)
			}
			assertLayout(t, resp.GetVolume(), tt.stripe, tt.block)
		})
	}
}

// A raw block volume has no filesystem of the driver's, so nothing is written
// and nothing is pinned.
func TestCreateVolumeLaysOutNoRawBlockVolume(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	mock.volumeNDCS = 4
	cs := newTestControllerServer(t, mock)
	cs.kubeClient = k8sfake.NewClientset(clusterNodes("true")...)
	req := basicCreateVolumeRequest("pvc-block")
	req.VolumeCapabilities[0].AccessType = &csi.VolumeCapability_Block{Block: &csi.VolumeCapability_BlockVolume{}}

	resp, err := cs.CreateVolume(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	assertLayout(t, resp.GetVolume(), "", "")
}

// On a striped volume the block has to divide the chunk each member takes, or
// mkfs.xfs refuses the stripe unit.
func TestStripedVolumeBlockDividesItsChunk(t *testing.T) {
	for chunk, block := range map[string]string{"64Ki": block16K, "16Ki": block16K, "8Ki": block4K} {
		t.Run(chunk, func(t *testing.T) {
			mock := newMockSBCLI()
			defer mock.Close()
			mock.volumeNDCS = 4
			cs := stripedServer(t, mock, storageNodes([]string{stripeNodeA, stripeNodeB}))
			cs.kubeClient = k8sfake.NewClientset(clusterNodes("true")...)
			req := stripedRequest("pvc-striped", "2", 10*gib)
			req.Parameters[kube.ParamStripeSize] = chunk
			assertLayout(t, createStriped(t, cs, req), block16K, block)
		})
	}
}

// A filesystem keeps its block size when it is cloned, so a clone takes the
// layout and the pinning of its source, whatever its own class and the nodes say
// by then. A source from before the layout was recorded has 4 KiB blocks.
func TestACloneKeepsItsSourcesLayout(t *testing.T) {
	for name, tt := range map[string]struct {
		attributes    map[string]string
		noPV          bool
		nodes         []runtime.Object
		stripe, block string
	}{
		"large blocks, nodes changed": {
			attributes: map[string]string{csicommon.CtxECStripeBytes: block16K, csicommon.CtxXFSBlockBytes: block16K},
			nodes:      clusterNodes("true", "false"), stripe: block16K, block: block16K,
		},
		"4K blocks": {
			attributes: map[string]string{csicommon.CtxECStripeBytes: block16K, csicommon.CtxXFSBlockBytes: block4K},
			nodes:      clusterNodes("true"), stripe: block16K, block: block4K,
		},
		"created before":    {nodes: clusterNodes("true")},
		"source PV is gone": {noPV: true, nodes: clusterNodes("true"), stripe: block16K, block: block16K},
	} {
		for _, from := range []string{"volume", "snapshot"} {
			t.Run(name+"/"+from, func(t *testing.T) {
				ctx := context.Background()
				mock := newMockSBCLI()
				defer mock.Close()
				mock.volumeNDCS = 4
				cs := newTestControllerServer(t, mock)
				source, err := cs.CreateVolume(ctx, basicCreateVolumeRequest("pvc-source"))
				if err != nil {
					t.Fatalf("create the source: %v", err)
				}
				sourceID := source.GetVolume().GetVolumeId()

				content := &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
					Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: sourceID},
				}}
				if from == "snapshot" {
					snap, err := cs.CreateSnapshot(ctx, &csi.CreateSnapshotRequest{SourceVolumeId: sourceID, Name: "snap"})
					if err != nil {
						t.Fatalf("CreateSnapshot: %v", err)
					}
					content = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
						Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: snap.GetSnapshot().GetSnapshotId()},
					}}
				}

				objects := tt.nodes
				if !tt.noPV {
					objects = append(objects, &corev1.PersistentVolume{
						ObjectMeta: metav1.ObjectMeta{Name: "pv-source"},
						Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
							CSI: &corev1.CSIPersistentVolumeSource{VolumeHandle: sourceID, VolumeAttributes: tt.attributes},
						}},
					})
				}
				cs.kubeClient = k8sfake.NewClientset(objects...)

				req := basicCreateVolumeRequest("pvc-clone")
				req.VolumeContentSource = content
				clone, err := cs.CreateVolume(ctx, req)
				if err != nil {
					t.Fatalf("clone: %v", err)
				}
				// The mock's clone of a volume states no scheme of its own.
				if tt.noPV && from == "volume" {
					assertLayout(t, clone.GetVolume(), "", "")
					return
				}
				assertLayout(t, clone.GetVolume(), tt.stripe, tt.block)
			})
		}
	}
}

// ext4 is refused for a new volume before anything is created, and accepted for
// one made from existing data, which is not formatted.
func TestCreateVolumeRefusesOtherFilesystems(t *testing.T) {
	for fsType, want := range map[string]codes.Code{
		"": codes.OK, "xfs": codes.OK, "ext4": codes.InvalidArgument, "ext3": codes.InvalidArgument,
		"btrfs": codes.InvalidArgument,
	} {
		t.Run(fsType, func(t *testing.T) {
			mock := newMockSBCLI()
			defer mock.Close()
			cs := newTestControllerServer(t, mock)
			req := basicCreateVolumeRequest("pvc-fs")
			req.VolumeCapabilities[0].GetMount().FsType = fsType
			_, err := cs.CreateVolume(context.Background(), req)
			if status.Code(err) != want {
				t.Fatalf("CreateVolume = %v, want %s", err, want)
			}
			if n := len(volumesNamed(mock)); (n == 1) != (want == codes.OK) {
				t.Errorf("the create made %d volumes", n)
			}
		})
	}
}

func TestCreateVolumeRestoresExt4(t *testing.T) {
	ctx := context.Background()
	mock := newMockSBCLI()
	defer mock.Close()
	mock.volumeNDCS = 4
	cs := newTestControllerServer(t, mock)
	source, err := cs.CreateVolume(ctx, basicCreateVolumeRequest("pvc-source"))
	if err != nil {
		t.Fatalf("create the source: %v", err)
	}
	cs.kubeClient = k8sfake.NewClientset(clusterNodes("true")...)

	req := basicCreateVolumeRequest("pvc-clone")
	req.VolumeCapabilities[0].GetMount().FsType = "ext4"
	req.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Volume{
		Volume: &csi.VolumeContentSource_VolumeSource{VolumeId: source.GetVolume().GetVolumeId()},
	}}
	clone, err := cs.CreateVolume(ctx, req)
	if err != nil {
		t.Fatalf("clone an ext4 volume: %v", err)
	}
	assertLayout(t, clone.GetVolume(), "", "")
}

func TestCreateVolumeRefusesAnUnknownBlockSize(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	cs := newTestControllerServer(t, mock)
	req := basicCreateVolumeRequest("pvc-bs")
	req.Parameters[kube.ParamXFSBlockSize] = "16k"
	if _, err := cs.CreateVolume(context.Background(), req); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("CreateVolume = %v, want InvalidArgument", err)
	}
}

// The ID of a striped snapshot carries its width, and its volume is still found.
func TestARestoredStripedSnapshotKeepsItsSourcesLayout(t *testing.T) {
	mock := newMockSBCLI()
	defer mock.Close()
	mock.volumeNDCS = 4
	cs := stripedServer(t, mock, storageNodes([]string{stripeNodeA, stripeNodeB}))
	vol := createStriped(t, cs, stripedRequest("pvc-striped", "2", 10*gib))
	snap := snapshotStriped(t, cs, vol.GetVolumeId(), "snapshot-1")
	cs.kubeClient = k8sfake.NewClientset(append(clusterNodes("true"), &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-source"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			CSI: &corev1.CSIPersistentVolumeSource{
				VolumeHandle: vol.GetVolumeId(),
				VolumeAttributes: map[string]string{
					csicommon.CtxECStripeBytes: block16K, csicommon.CtxXFSBlockBytes: block4K,
				},
			},
		}},
	})...)

	req := stripedRequest("pvc-restored", "2", 10*gib)
	req.VolumeContentSource = &csi.VolumeContentSource{Type: &csi.VolumeContentSource_Snapshot{
		Snapshot: &csi.VolumeContentSource_SnapshotSource{SnapshotId: snap.GetSnapshotId()},
	}}
	assertLayout(t, createStriped(t, cs, req), block16K, block4K)
}
