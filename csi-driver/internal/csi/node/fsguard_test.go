// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the node server's PersistentVolumeClaim lookup: resolving the claim
// that owns a staged CSI volume, and reading the on-disk-filesystem annotation
// off it. Both routes to the claim are covered, since a volume provisioned
// before the provisioner stashed the claim's identity in the volume context can
// only be resolved through its PersistentVolume.
package node

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/simplyblock/atlas/volstack/layers"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
	sbkube "github.com/simplyblock/csi-driver/internal/kubernetes"
)

// testDriverName is the CSI driver name the fixtures below provision under.
const testDriverName = "test.csi.simplyblock.io"

const (
	pvcTestCluster = "8ffac363-0c46-4714-a71b-f9c0b58a1269"
	pvcTestPool    = "df34f16c-1a2b-3c4d-5e6f-7a8b9c0d1e2f"
	pvcTestLvol    = "8e2dcb9d-1b2c-4f3a-9d4e-5f6a7b8c9d0e"
	pvcTestHandle  = pvcTestCluster + ":" + pvcTestPool + ":" + pvcTestLvol

	// The claim every test resolves to. Nothing in the lookup depends on the
	// namespace or the name, so one identity serves all of them.
	pvcTestNamespace = "apps"
	pvcTestName      = "data"
)

// newPVCTestNodeServer builds a node server whose only wiring is a Kubernetes
// client and a cache manager over the given objects, which is all the claim
// lookup and the annotation write-back need. The client is returned so a test
// can assert on the writes that reached it.
func newPVCTestNodeServer(t *testing.T, objects ...runtime.Object) (*Server, *fake.Clientset) {
	t.Helper()

	client := fake.NewSimpleClientset(objects...)
	manager := sbkube.NewManager(client)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	manager.Start(ctx)

	deadline := time.Now().Add(5 * time.Second)
	for !manager.HasSynced() {
		if time.Now().After(deadline) {
			t.Fatal("kubernetes cache did not sync within timeout")
		}
		time.Sleep(5 * time.Millisecond)
	}

	return &Server{kubeClient: client, manager: manager}, client
}

// annotatedPVC returns the test claim carrying the on-disk-filesystem
// annotation, or a bare claim when value is empty.
func annotatedPVC(value string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: pvcTestNamespace, Name: pvcTestName},
	}
	if value != "" {
		pvc.Annotations = map[string]string{annotationOnDiskFilesystem: value}
	}
	return pvc
}

// boundPV returns a PersistentVolume bound to the test claim and carrying the
// test volume handle, which is how the fallback route finds the claim.
func boundPV() *corev1.PersistentVolume {
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-" + pvcTestName},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{
					Driver:       testDriverName,
					VolumeHandle: pvcTestHandle,
				},
			},
			ClaimRef: &corev1.ObjectReference{Namespace: pvcTestNamespace, Name: pvcTestName},
		},
	}
}

func TestPersistentVolumeClaimForVolume_FromVolumeContext(t *testing.T) {
	ns, _ := newPVCTestNodeServer(t, annotatedPVC("xfs"))

	pvc, err := ns.persistentVolumeClaimForVolume(context.Background(), pvcTestHandle, map[string]string{
		csicommon.CSIStorageNamespaceKey: pvcTestNamespace,
		csicommon.CSIStorageNameKey:      pvcTestName,
	})
	if err != nil {
		t.Fatalf("persistentVolumeClaimForVolume: unexpected error %v", err)
	}
	if pvc.Namespace != pvcTestNamespace || pvc.Name != pvcTestName {
		t.Fatalf("persistentVolumeClaimForVolume = %s/%s, want %s/%s",
			pvc.Namespace, pvc.Name, pvcTestNamespace, pvcTestName)
	}
}

func TestPersistentVolumeClaimForVolume_FromPersistentVolumeClaimRef(t *testing.T) {
	ns, _ := newPVCTestNodeServer(t, annotatedPVC("xfs"), boundPV())

	// No claim identity in the volume context: the claim has to be found through
	// the PersistentVolume that carries this volume handle.
	pvc, err := ns.persistentVolumeClaimForVolume(context.Background(), pvcTestHandle, map[string]string{})
	if err != nil {
		t.Fatalf("persistentVolumeClaimForVolume: unexpected error %v", err)
	}
	if pvc.Namespace != pvcTestNamespace || pvc.Name != pvcTestName {
		t.Fatalf("persistentVolumeClaimForVolume = %s/%s, want %s/%s",
			pvc.Namespace, pvc.Name, pvcTestNamespace, pvcTestName)
	}
}

func TestPersistentVolumeClaimForVolume_ClaimGone(t *testing.T) {
	ns, _ := newPVCTestNodeServer(t)

	_, err := ns.persistentVolumeClaimForVolume(context.Background(), pvcTestHandle, map[string]string{
		csicommon.CSIStorageNamespaceKey: pvcTestNamespace,
		csicommon.CSIStorageNameKey:      pvcTestName,
	})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("persistentVolumeClaimForVolume error = %v, want NotFound", err)
	}
}

func TestPersistentVolumeClaimForVolume_UnresolvableHandle(t *testing.T) {
	ns, _ := newPVCTestNodeServer(t)

	if _, err := ns.persistentVolumeClaimForVolume(context.Background(), "not-a-handle", nil); err == nil {
		t.Fatal("persistentVolumeClaimForVolume on an unparsable handle = nil error, want an error")
	}
}

// The annotation reads as a filesystem and, after an @, the lvol the record was
// written for. A claim that names no filesystem is the only reading that lets
// staging carry on with the filesystem the volume capability asked for. A value
// that is not a filesystem this driver creates, or an @ with nothing on one
// side of it, fails staging instead, since a device that may already hold data
// must not be handed to mkfs.
func TestRecordedFilesystem(t *testing.T) {
	const otherLvol = "0b1f6a2e-9c3d-4e5f-8a7b-6c5d4e3f2a1b"
	cases := []struct {
		name       string
		annotation string
		want       layers.PriorRecord
		wantError  bool
	}{
		{name: "xfs, written for this volume", annotation: "xfs@" + pvcTestLvol,
			want: layers.PriorRecord{FsType: "xfs", Owner: layers.RecordOwnerThisVolume}},
		{name: "ext4, written for this volume", annotation: "ext4@" + pvcTestLvol,
			want: layers.PriorRecord{FsType: "ext4", Owner: layers.RecordOwnerThisVolume}},
		{name: "case and whitespace", annotation: "  XFS@" + strings.ToUpper(pvcTestLvol) + " ",
			want: layers.PriorRecord{FsType: "xfs", Owner: layers.RecordOwnerThisVolume}},
		{name: "copied from another volume", annotation: "xfs@" + otherLvol,
			want: layers.PriorRecord{FsType: "xfs", Owner: layers.RecordOwnerAnotherVolume}},
		{name: "written before records named their volume", annotation: "xfs",
			want: layers.PriorRecord{FsType: "xfs", Owner: layers.RecordOwnerUnnamed}},
		{name: "no annotation", annotation: "", want: layers.PriorRecord{}},
		{name: "unsupported filesystem", annotation: "btrfs", wantError: true},
		{name: "unsupported filesystem with a volume", annotation: "btrfs@" + pvcTestLvol, wantError: true},
		{name: "not a filesystem at all", annotation: "; rm -rf /", wantError: true},
		{name: "a volume with no filesystem", annotation: "@" + pvcTestLvol, wantError: true},
		{name: "an @ naming no volume", annotation: "xfs@", wantError: true},
		{name: "a second @", annotation: "xfs@" + pvcTestLvol + "@x", wantError: true},
		{name: "a volume that is not a UUID", annotation: "xfs@ " + pvcTestLvol, wantError: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns, _ := newPVCTestNodeServer(t, annotatedPVC(tc.annotation))

			got, err := ns.recordedFilesystem(context.Background(), pvcTestHandle, map[string]string{
				csicommon.CSIStorageNamespaceKey: pvcTestNamespace,
				csicommon.CSIStorageNameKey:      pvcTestName,
			})
			if tc.wantError {
				if err == nil {
					t.Fatalf("recordedFilesystem(%q) = %+v, nil, want an error", tc.annotation, got)
				}
				if got != (layers.PriorRecord{}) {
					t.Fatalf("recordedFilesystem(%q) = %+v alongside its error, want no record", tc.annotation, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("recordedFilesystem(%q): unexpected error %v", tc.annotation, err)
			}
			if got != tc.want {
				t.Fatalf("recordedFilesystem(%q) = %+v, want %+v", tc.annotation, got, tc.want)
			}
		})
	}
}

// A claim that cannot be read leaves it unsettled whether the blank probe means
// a blank device or a failed read, which is the doubt the annotation exists to
// resolve. Staging fails there rather than formatting through it.
func TestRecordedFilesystem_NoClaim(t *testing.T) {
	ns, _ := newPVCTestNodeServer(t)

	got, err := ns.recordedFilesystem(context.Background(), pvcTestHandle, nil)
	if err == nil {
		t.Fatalf("recordedFilesystem without a claim = %+v, nil, want an error", got)
	}
	if got != (layers.PriorRecord{}) {
		t.Fatalf("recordedFilesystem without a claim = %+v alongside its error, want no record", got)
	}
}

// Formatting is irreversible, so the only device staging may format is one it
// positively read as blank. These cases cover the two readings that are not
// that, and must therefore fail staging rather than fall through to mkfs. The
// probe itself lives in atlas's blockdev package now. What this pins is the
// driver's boundary: that every refusal the prober raises still fails staging.
// patchedFilesystems returns the on-disk-filesystem value of every claim patch
// the node server sent, in order, so a test can assert both what was written and
// that nothing was written at all.
func patchedFilesystems(t *testing.T, client *fake.Clientset) []string {
	t.Helper()

	var written []string
	for _, action := range client.Actions() {
		patch, ok := action.(k8stesting.PatchAction)
		if !ok || action.GetResource().Resource != "persistentvolumeclaims" {
			continue
		}
		var body struct {
			Metadata struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		}
		if err := json.Unmarshal(patch.GetPatch(), &body); err != nil {
			t.Fatalf("claim patch is not valid JSON: %v", err)
		}
		written = append(written, body.Metadata.Annotations[annotationOnDiskFilesystem])
	}
	return written
}

func TestRecordOnDiskFilesystem(t *testing.T) {
	cases := []struct {
		name       string
		annotation string
		staged     string
		want       []string
	}{
		{name: "claim not annotated yet", annotation: "", staged: "ext4",
			want: []string{"ext4@" + pvcTestLvol}},
		{name: "claim already records this volume", annotation: "xfs@" + pvcTestLvol, staged: "xfs", want: nil},
		{name: "claim records another filesystem", annotation: "ext4@" + pvcTestLvol, staged: "xfs",
			want: []string{"xfs@" + pvcTestLvol}},
		// Records written before they named their volume are upgraded on the
		// next stage, so the volume's own record soon vouches for it again.
		{name: "claim carries a record naming no volume", annotation: "xfs", staged: "xfs",
			want: []string{"xfs@" + pvcTestLvol}},
		{name: "claim carries a record copied from another volume",
			annotation: "xfs@0b1f6a2e-9c3d-4e5f-8a7b-6c5d4e3f2a1b", staged: "xfs",
			want: []string{"xfs@" + pvcTestLvol}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns, client := newPVCTestNodeServer(t, annotatedPVC(tc.annotation))

			ns.recordOnDiskFilesystem(context.Background(), pvcTestHandle, map[string]string{
				csicommon.CSIStorageNamespaceKey: pvcTestNamespace,
				csicommon.CSIStorageNameKey:      pvcTestName,
			}, tc.staged)

			got := patchedFilesystems(t, client)
			if len(got) != len(tc.want) {
				t.Fatalf("recordOnDiskFilesystem wrote %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("recordOnDiskFilesystem wrote %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// The volume is staged and mounted by the time the annotation is written, so a
// claim that cannot be reached is a bookkeeping loss, never a staging failure.
func TestRecordOnDiskFilesystem_NoClaim(t *testing.T) {
	ns, client := newPVCTestNodeServer(t)

	ns.recordOnDiskFilesystem(context.Background(), pvcTestHandle, nil, "ext4")

	if got := patchedFilesystems(t, client); len(got) != 0 {
		t.Fatalf("recordOnDiskFilesystem without a claim wrote %v, want no writes", got)
	}
}

// A volume staged before records named their volume may never take a fresh
// stage again, so the already-staged and restage paths upgrade its record from
// the filesystem its stash names.
func TestRerecordStagedFilesystem(t *testing.T) {
	cases := []struct {
		name       string
		annotation string
		stash      map[string]string
		want       []string
	}{
		{name: "record naming no volume", annotation: "xfs",
			stash: map[string]string{stagedFsTypeKey: "xfs"}, want: []string{"xfs@" + pvcTestLvol}},
		{name: "record of this volume", annotation: "xfs@" + pvcTestLvol,
			stash: map[string]string{stagedFsTypeKey: "xfs"}, want: nil},
		{name: "stash names no filesystem", annotation: "xfs",
			stash: map[string]string{}, want: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ns, client := newPVCTestNodeServer(t, annotatedPVC(tc.annotation))
			parent := t.TempDir()
			stash := map[string]string{
				csicommon.CSIStorageNamespaceKey: pvcTestNamespace,
				csicommon.CSIStorageNameKey:      pvcTestName,
			}
			for k, v := range tc.stash {
				stash[k] = v
			}
			if err := stashVolumeContext(stash, parent); err != nil {
				t.Fatalf("stash: %v", err)
			}

			ns.rerecordStagedFilesystem(context.Background(), pvcTestHandle, parent)

			if got := patchedFilesystems(t, client); !slices.Equal(got, tc.want) {
				t.Fatalf("rerecordStagedFilesystem wrote %v, want %v", got, tc.want)
			}
		})
	}
}

// A staged volume whose stash cannot be read has nothing to record from, and
// the call it runs under goes on.
func TestRerecordStagedFilesystem_NoStash(t *testing.T) {
	ns, client := newPVCTestNodeServer(t, annotatedPVC("xfs"))

	ns.rerecordStagedFilesystem(context.Background(), pvcTestHandle, t.TempDir())

	if got := patchedFilesystems(t, client); len(got) != 0 {
		t.Fatalf("rerecordStagedFilesystem without a stash wrote %v, want no writes", got)
	}
}
