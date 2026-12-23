// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Encrypted volumes against the harnesses of volume_test.go, node_test.go,
// and sweep_test.go, with cryptsetup replaced by a fake that records its
// calls and a key store that wraps by reversing. Scenarios U-149 to U-162 of
// test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/mount-utils"

	"github.com/simplyblock/atlas/luks"
	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

const fakeStore = "Fake"

type cryptCall struct {
	device, name string
	key          []byte
}

// fakeCrypt records cryptsetup's calls and keeps the set of open mappings.
type fakeCrypt struct {
	formats   []cryptCall
	opens     []cryptCall
	closes    []string
	open      map[string]bool
	formatErr error
}

func (c *fakeCrypt) Format(_ context.Context, device string, key []byte) error {
	c.formats = append(c.formats, cryptCall{device: device, key: slices.Clone(key)})
	return c.formatErr
}

func (c *fakeCrypt) Open(_ context.Context, device, name string, key []byte) error {
	c.opens = append(c.opens, cryptCall{device: device, name: name, key: slices.Clone(key)})
	if c.open[name] {
		return errors.New("Device " + name + " already exists.")
	}
	c.open[name] = true
	return nil
}

func (c *fakeCrypt) Close(ctx context.Context, name string) error {
	// cryptsetup does not start under a canceled context.
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.open[name] {
		c.closes = append(c.closes, name)
		delete(c.open, name)
	}
	return nil
}

func (c *fakeCrypt) IsOpen(name string) (bool, error) { return c.open[name], nil }

func (c *fakeCrypt) MapperPath(name string) string { return "/dev/mapper/" + name }

// fakeKeyStore hands out a key derived from the volume's name and wraps it by
// reversing it, so a test can tell what was formatted with and unwrap it.
type fakeKeyStore struct{ err error }

func (fakeKeyStore) Name() string { return fakeStore }

func (k fakeKeyStore) NewKey(_ context.Context, volume string) ([]byte, WrappedKey, error) {
	if k.err != nil {
		return nil, WrappedKey{}, k.err
	}
	key := bytes.Repeat([]byte(volume), 64)[:64]
	return key, WrappedKey{KeyStore: fakeStore, KeyID: "1-00000001", Wrapped: reversed(key)}, nil
}

func (k fakeKeyStore) Key(_ context.Context, _ string, w WrappedKey) ([]byte, error) {
	if k.err != nil {
		return nil, k.err
	}
	return reversed(w.Wrapped), nil
}

func (k fakeKeyStore) Wrap(_ context.Context, _ string, key []byte) (WrappedKey, error) {
	if k.err != nil {
		return WrappedKey{}, k.err
	}
	return WrappedKey{KeyStore: fakeStore, KeyID: "1-00000001", Wrapped: reversed(key)}, nil
}

func (k fakeKeyStore) Rewrap(_ context.Context, _ string, w WrappedKey) (WrappedKey, bool, error) {
	return w, false, k.err
}

func (k fakeKeyStore) Holds(context.Context, WrappedKey) (bool, error) { return true, k.err }

func reversed(b []byte) []byte {
	r := slices.Clone(b)
	slices.Reverse(r)
	return r
}

// encrypt turns the harness's driver into one that encrypts new volumes, on a
// node whose dm_crypt module is loaded.
func (h *harness) encrypt(t *testing.T, keys *fakeKeyStore) *fakeCrypt {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(h.sys, "module", "dm_crypt"), 0o755); err != nil {
		t.Fatal(err)
	}
	c := &fakeCrypt{open: map[string]bool{}}
	h.d.cfg.KeyStore = fakeStore
	h.d.deps.Crypt = c
	h.d.deps.KeyStores = []KeyStore{keys}
	return c
}

// detached stands for autoclear after CreateVolume released its loop device.
func (h *harness) detached() { clear(h.loops.attached) }

const (
	mapper = "controlplane-storage-pvc-a"
	// loopDevice is the device fakeLoops attaches every image as.
	loopDevice = "/dev/loop9"
)

func readMetaOf(t *testing.T, d *Driver) volumeMeta {
	t.Helper()
	m, found, err := d.readMeta("pvc-a")
	if err != nil || !found {
		t.Fatalf("metadata of pvc-a: found %v, %v", found, err)
	}
	return m
}

// U-149.
func TestCreateVolumeEncryptsWithAKeyStore(t *testing.T) {
	h := newHarness(t, 100*gib)
	c := h.encrypt(t, &fakeKeyStore{})
	h.create(t, createReq("pvc-a", gib))

	want := "fallocate -l " + strconv.FormatInt(gib+luks.HeaderBytes, 10) + " " + h.d.imagePath("pvc-a")
	if !slices.Contains(h.run.calls, want) {
		t.Fatalf("calls %q lack %q", h.run.calls, want)
	}
	if len(c.formats) != 1 || c.formats[0].device != h.d.imagePath("pvc-a") || len(c.formats[0].key) != 64 {
		t.Fatalf("formats = %+v, want the image formatted with a 64-byte key", c.formats)
	}
	key := c.formats[0].key
	if len(c.opens) != 1 || c.opens[0].device != loopDevice || c.opens[0].name != mapper ||
		!bytes.Equal(c.opens[0].key, key) {
		t.Fatalf("opens = %+v, want %s opened on the attached device with the key", c.opens, mapper)
	}
	mkfs := "mkfs.ext4 -q -F -m 0 -E nodiscard /dev/mapper/" + mapper
	if !slices.Contains(h.run.calls, mkfs) {
		t.Fatalf("calls %q lack %q", h.run.calls, mkfs)
	}
	if !slices.Equal(c.closes, []string{mapper}) || h.loops.released != 1 {
		t.Fatalf("closes %v and %d releases, want the mapping closed and the device released", c.closes, h.loops.released)
	}
	m := readMetaOf(t, h.d)
	if m.Size != gib || m.Encryption == nil || m.Encryption.KeyStore != fakeStore {
		t.Fatalf("metadata %+v, want the requested size and the wrapped key", m)
	}
	if !bytes.Equal(reversed(m.Encryption.Wrapped), key) {
		t.Fatal("the metadata's wrapped key does not unwrap to the key formatted with")
	}
}

// U-150.
func TestCreateVolumeWithoutAKeyStoreRunsNoCryptsetup(t *testing.T) {
	h := newHarness(t, 100*gib)
	c := h.encrypt(t, &fakeKeyStore{})
	h.d.cfg.KeyStore = ""
	h.create(t, createReq("pvc-a", gib))
	if len(c.formats)+len(c.opens) != 0 {
		t.Fatalf("cryptsetup ran: %+v %+v", c.formats, c.opens)
	}
	if m := readMetaOf(t, h.d); m.Encryption != nil {
		t.Fatalf("metadata carries encryption %+v", m.Encryption)
	}
}

func assertNothingCreated(t *testing.T, h *harness) {
	t.Helper()
	for _, p := range []string{h.d.imagePath("pvc-a"), h.d.dirPath("pvc-a"), h.d.metaPath("pvc-a")} {
		if exists(p) {
			t.Fatalf("%s exists", p)
		}
	}
}

// U-151.
func TestEncryptionRefusesANodeWithoutLoopDevices(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.encrypt(t, &fakeKeyStore{})
	h.loops.probeErr = []error{os.ErrNotExist}
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("CreateVolume = %v, want FailedPrecondition", err)
	}
	assertNothingCreated(t, h)
}

// U-152.
func TestEncryptionRefusesANodeWithoutDMCrypt(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.encrypt(t, &fakeKeyStore{})
	if err := os.RemoveAll(filepath.Join(h.sys, "module", "dm_crypt")); err != nil {
		t.Fatal(err)
	}
	h.run.fail["modprobe"] = 1
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "dm_crypt") {
		t.Fatalf("CreateVolume = %v, want FailedPrecondition naming dm_crypt", err)
	}
	assertNothingCreated(t, h)
}

// U-153.
func TestAFailedLuksFormatLeavesNoVolume(t *testing.T) {
	h := newHarness(t, 100*gib)
	c := h.encrypt(t, &fakeKeyStore{})
	c.formatErr = status.Error(codes.Internal, "cryptsetup luksFormat exited 1: Cannot format device")
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
	if status.Code(err) != codes.Internal || !strings.Contains(err.Error(), "Cannot format device") {
		t.Fatalf("CreateVolume = %v, want Internal with cryptsetup's output", err)
	}
	assertNothingCreated(t, h)
}

// encNodeHarness is a node harness whose one volume is encrypted.
func encNodeHarness(t *testing.T, keys *fakeKeyStore) (*nodeHarness, *fakeCrypt) {
	t.Helper()
	h := newHarness(t, 100*gib)
	c := h.encrypt(t, keys)
	n := &nodeHarness{harness: h, mounter: mount.NewFakeMounter(nil), now: time.Unix(1_800_000_000, 0)}
	h.d.deps.Mounter = n.mounter
	h.create(t, createReq("pvc-a", 10*gib))
	h.detached()
	h.loops.released = 0
	c.opens, c.closes = nil, nil
	kubelet := t.TempDir()
	n.staging = filepath.Join(kubelet, "staging")
	n.target = filepath.Join(kubelet, "pods", "mount")
	return n, c
}

// U-154.
func TestStageOpensTheMappingAndMountsIt(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatalf("stage: %v", err)
	}
	key, _, _ := fakeKeyStore{}.NewKey(context.Background(), "pvc-a")
	if len(c.opens) != 1 || c.opens[0].device != loopDevice || c.opens[0].name != mapper ||
		!bytes.Equal(c.opens[0].key, key) {
		t.Fatalf("opens = %+v, want %s opened on /dev/loop9 with the volume's key", c.opens, mapper)
	}
	mps := n.mountsAt(n.staging)
	if len(mps) != 1 || mps[0].Device != "/dev/mapper/"+mapper || mps[0].Type != "ext4" {
		t.Fatalf("staging mounts = %+v, want the mapping as ext4", mps)
	}
}

// U-155.
func TestStageUsesAnOpenMapping(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	c.open[mapper] = true
	n.loops.attached[n.d.imagePath("pvc-a")] = loopDevice
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if len(c.opens) != 0 {
		t.Fatalf("opens = %+v, want none", c.opens)
	}
	if mps := n.mountsAt(n.staging); len(mps) != 1 || mps[0].Device != "/dev/mapper/"+mapper {
		t.Fatalf("staging mounts = %+v, want the open mapping", mps)
	}
}

// U-156.
func TestStageWithoutTheKeyIsUnavailable(t *testing.T) {
	keys := &fakeKeyStore{}
	n, c := encNodeHarness(t, keys)
	keys.err = status.Error(codes.Unavailable, "read the KEK Secret: connection refused")
	err := n.stage(BackingLoopFile)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("stage = %v, want Unavailable", err)
	}
	if len(c.opens) != 0 || len(n.mountsAt(n.staging)) != 0 {
		t.Fatalf("opens %+v, mounts %+v, want neither", c.opens, n.mountsAt(n.staging))
	}
}

// U-157.
func TestStageRefusesAnUnknownKeyStore(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	m := readMetaOf(t, n.d)
	m.Encryption.KeyStore = "Vault"
	if err := n.d.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	err := n.stage(BackingLoopFile)
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "Vault") {
		t.Fatalf("stage = %v, want FailedPrecondition naming Vault", err)
	}
	if len(c.opens) != 0 {
		t.Fatalf("opens = %+v, want none", c.opens)
	}
}

// U-158.
func TestUnstageClosesTheMapping(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatal(err)
	}
	unstage := func() {
		t.Helper()
		if _, err := n.d.Node().NodeUnstageVolume(context.Background(), &csi.NodeUnstageVolumeRequest{
			VolumeId: "pvc-a", StagingTargetPath: n.staging,
		}); err != nil {
			t.Fatalf("unstage: %v", err)
		}
	}
	unstage()
	if len(n.mountsAt(n.staging)) != 0 || !slices.Equal(c.closes, []string{mapper}) {
		t.Fatalf("mounts %+v, closes %v, want unmounted and %s closed", n.mountsAt(n.staging), c.closes, mapper)
	}
	unstage()
	if len(c.closes) != 1 {
		t.Fatalf("a repeated unstage closed again: %v", c.closes)
	}
}

// headerFilled writes 0xff over an image's header and the first block past
// it, and returns a hard link to the image that outlives its removal.
func headerFilled(t *testing.T, d *Driver, name string) string {
	t.Helper()
	img := d.imagePath(name)
	f, err := os.OpenFile(img, os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xff}, luks.HeaderBytes+4096), 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Link(img, link); err != nil {
		t.Fatal(err)
	}
	return link
}

// headerState reads a linked image's header and the block after it.
func headerState(t *testing.T, link string) (headerZero, nextIntact bool) {
	t.Helper()
	b, err := os.ReadFile(link)
	if err != nil {
		t.Fatal(err)
	}
	header, next := b[:luks.HeaderBytes], b[luks.HeaderBytes:luks.HeaderBytes+4096]
	return !slices.ContainsFunc(header, func(x byte) bool { return x != 0 }),
		!slices.ContainsFunc(next, func(x byte) bool { return x != 0xff })
}

// U-159.
func TestDeleteZeroesTheHeaderBeforeRemoving(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.encrypt(t, &fakeKeyStore{})
	h.create(t, createReq("pvc-a", gib))
	h.detached()
	link := headerFilled(t, h.d, "pvc-a")
	if _, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-a")); err != nil {
		t.Fatalf("DeleteVolume: %v", err)
	}
	assertNothingCreated(t, h)
	if zero, intact := headerState(t, link); !zero || !intact {
		t.Fatalf("header zeroed %v, block after it intact %v, want both", zero, intact)
	}
}

// U-160.
func TestDeleteRefusesAnOpenEncryptedVolume(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.encrypt(t, &fakeKeyStore{})
	h.create(t, createReq("pvc-a", gib))
	link := headerFilled(t, h.d, "pvc-a")
	h.loops.attached[h.d.imagePath("pvc-a")] = loopDevice
	_, err := h.d.Controller().DeleteVolume(context.Background(), delReq("pvc-a"))
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("DeleteVolume = %v, want FailedPrecondition", err)
	}
	if zero, _ := headerState(t, link); zero {
		t.Fatal("the header of an attached volume was zeroed")
	}
}

// U-161.
func TestTheHeaderCountsAgainstCapacity(t *testing.T) {
	for _, tc := range []struct {
		name string
		free int64
		code codes.Code
	}{
		{"one byte short of the header", gib + luks.HeaderBytes - 1, codes.ResourceExhausted},
		{"exactly the size and the header", gib + luks.HeaderBytes, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.free)
			h.encrypt(t, &fakeKeyStore{})
			_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
			if status.Code(err) != tc.code {
				t.Fatalf("CreateVolume = %v, want %s", err, tc.code)
			}
		})
	}
	// A volume created encrypted promises its header too.
	d := newTestDriver(t, fakeFS{size: 100 * gib, free: 50 * gib})
	if err := d.writeMeta(volumeMeta{Name: "pvc-a", Size: gib, Backing: BackingLoopFile,
		Encryption: &WrappedKey{KeyStore: fakeStore}}); err != nil {
		t.Fatal(err)
	}
	reserve := 100 * gib * 15 / 100
	if got, want := mustAvailable(t, d), 50*gib-reserve-gib-luks.HeaderBytes; got != want {
		t.Fatalf("available = %d, want %d with the image and its header promised", got, want)
	}
}

// U-162.
func TestTheSweepZeroesTheHeader(t *testing.T) {
	h := newSweepHarness(t)
	h.encrypt(t, &fakeKeyStore{})
	h.volume(t, "pvc-a", BackingLoopFile, gib, time.Hour)
	m := readMetaOf(t, h.d)
	m.Encryption = &WrappedKey{KeyStore: fakeStore, KeyID: "1-00000001"}
	if err := h.d.writeMeta(m); err != nil {
		t.Fatal(err)
	}
	at := sweepNow.Add(-time.Hour)
	if err := os.Chtimes(h.d.metaPath("pvc-a"), at, at); err != nil {
		t.Fatal(err)
	}
	link := headerFilled(t, h.d, "pvc-a")
	if deleted := h.sweep(t); !slices.Equal(deleted, []string{"pvc-a"}) {
		t.Fatalf("swept %v, want pvc-a", deleted)
	}
	if zero, _ := headerState(t, link); !zero {
		t.Fatal("the sweep removed an encrypted image without zeroing its header")
	}
}

// U-176: a create interrupted with its mapping open (the plugin died during
// mkfs, or the call was canceled) is completed by the retry, which closes
// the mapping before it starts again.
func TestARetriedCreateClosesTheMappingItLeftOpen(t *testing.T) {
	t.Run("plugin died", func(t *testing.T) {
		h := newHarness(t, 100*gib)
		c := h.encrypt(t, &fakeKeyStore{})
		// What the dead attempt left: an image, no metadata, the mapping open.
		if err := os.WriteFile(h.d.imagePath("pvc-a"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		c.open[mapper] = true
		h.create(t, createReq("pvc-a", gib))
		if c.open[mapper] || len(c.closes) != 2 {
			t.Fatalf("closes %v, open %v, want the leftover closed before the new create", c.closes, c.open)
		}
	})
	t.Run("call canceled during mkfs", func(t *testing.T) {
		h := newHarness(t, 100*gib)
		c := h.encrypt(t, &fakeKeyStore{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.run.hook["mkfs.ext4"] = cancel
		_, _ = h.d.Controller().CreateVolume(ctx, createReq("pvc-a", gib))
		if c.open[mapper] {
			t.Fatal("a canceled create left its mapping open")
		}
	})
}

// failingMounter fails every mount.
type failingMounter struct{ *mount.FakeMounter }

func (failingMounter) Mount(string, string, string, []string) error {
	return errors.New("mount: wrong fs type, bad option, bad superblock")
}

// U-177: a stage that opened the mapping and then failed to mount closes it
// again, so the loop device detaches and the volume can be deleted.
func TestAFailedStageMountClosesTheMapping(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	n.d.deps.Mounter = failingMounter{n.mounter}
	if err := n.stage(BackingLoopFile); err == nil {
		t.Fatal("stage succeeded with a failing mount")
	}
	if len(c.opens) != 1 || c.open[mapper] {
		t.Fatalf("opens %d, still open %v, want the mapping opened and closed again", len(c.opens), c.open[mapper])
	}
}

// U-178: staging after a reboot loads dm_crypt when it is not loaded.
func TestStageLoadsDMCrypt(t *testing.T) {
	n, c := encNodeHarness(t, &fakeKeyStore{})
	module := filepath.Join(n.sys, "module", "dm_crypt")
	if err := os.RemoveAll(module); err != nil {
		t.Fatal(err)
	}
	n.run.hook["modprobe"] = func() { _ = os.MkdirAll(module, 0o755) }
	if err := n.stage(BackingLoopFile); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if n.run.count("modprobe") != 1 || len(c.opens) != 1 {
		t.Fatalf("%d modprobe calls and %d opens, want dm_crypt loaded before the open",
			n.run.count("modprobe"), len(c.opens))
	}
}

// U-180: with encryption on, the largest volume a node offers leaves room
// for the header, so the scheduler never places a claim CreateVolume refuses.
func TestGetCapacityLeavesRoomForTheHeader(t *testing.T) {
	h := newHarness(t, 10*gib)
	h.encrypt(t, &fakeKeyStore{})
	resp, err := h.d.Controller().GetCapacity(context.Background(), &csi.GetCapacityRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetMaximumVolumeSize().GetValue(); got != 10*gib-luks.HeaderBytes {
		t.Fatalf("maximum volume size %d, want %d", got, 10*gib-luks.HeaderBytes)
	}
	if _, err := h.d.Controller().CreateVolume(context.Background(),
		createReq("pvc-a", resp.GetMaximumVolumeSize().GetValue())); err != nil {
		t.Fatalf("a volume of the maximum size was refused: %v", err)
	}
}

// U-182: with a recovery key configured, CreateVolume records a recovery copy
// under that key, which the private half opens to the key the volume was
// formatted with.
func TestCreateVolumeRecordsARecoveryCopy(t *testing.T) {
	h := newHarness(t, 100*gib)
	c := h.encrypt(t, &fakeKeyStore{})
	private, public := recoveryPair(t)
	h.d.deps.Recovery = public
	h.create(t, createReq("pvc-a", gib))
	m := readMetaOf(t, h.d)
	if m.Recovery == nil || m.Recovery.KeyID != public.ID() {
		t.Fatalf("recovery copy %+v, want one under %s", m.Recovery, public.ID())
	}
	key, err := recoverykey.Open(private, "pvc-a", *m.Recovery)
	if err != nil || !bytes.Equal(key, c.formats[0].key) {
		t.Fatalf("the recovery copy opens to another key (%v)", err)
	}
}

// U-183: without a recovery key, CreateVolume records no recovery copy.
func TestCreateVolumeWithoutARecoveryKeyRecordsNoCopy(t *testing.T) {
	h := newHarness(t, 100*gib)
	h.encrypt(t, &fakeKeyStore{})
	h.create(t, createReq("pvc-a", gib))
	if m := readMetaOf(t, h.d); m.Recovery != nil {
		t.Fatalf("recovery copy %+v without a recovery key", m.Recovery)
	}
}
