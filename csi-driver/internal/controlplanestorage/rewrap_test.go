// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The rewrap pass against the harness of volume_test.go, the Secret key store
// over a scripted Secret, and real recovery keys. Scenarios U-189 to U-198 and
// U-204 to U-206 and U-208 of test-plan-controlplane-storage.md.

package controlplanestorage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

// recoveryPair generates a recovery key and returns its private half as the
// key file holds it and its parsed public half.
func recoveryPair(t *testing.T) ([]byte, *recoverykey.PublicKey) {
	t.Helper()
	private, public, _, err := recoverykey.Generate()
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	r, err := recoverykey.Parse(public)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return []byte(private), r
}

type rewrapHarness struct {
	*harness
	src    *secretSource
	ks     *SecretKeyStore
	crypt  *fakeCrypt
	events []string
	// private is what the recovery Secret holds, nil when it does not exist.
	private      []byte
	privateReads int
}

// newRewrapHarness returns a driver that encrypts with the Secret store over
// a Secret holding kekV1.
func newRewrapHarness(t *testing.T) *rewrapHarness {
	t.Helper()
	h := &rewrapHarness{harness: newHarness(t, 100*gib)}
	h.crypt = h.encrypt(t, &fakeKeyStore{})
	h.ks, h.src = newSecretStore(map[string][]byte{kekV1: kekOf(1)})
	h.d.cfg.KeyStore = SecretKeyStoreName
	h.d.deps.KeyStores = []KeyStore{h.ks}
	h.d.deps.Event = func(reason, message string) { h.events = append(h.events, reason+": "+message) }
	h.d.deps.RecoveryPrivateKey = func(context.Context) ([]byte, error) {
		h.privateReads++
		return h.private, nil
	}
	return h
}

func (h *rewrapHarness) rewrap(t *testing.T) []string {
	t.Helper()
	changed, err := h.d.Rewrap(context.Background())
	if err != nil {
		t.Fatalf("Rewrap: %v", err)
	}
	return changed
}

func (h *rewrapHarness) meta(t *testing.T, name string) volumeMeta {
	t.Helper()
	m, found, err := h.d.readMeta(name)
	if err != nil || !found {
		t.Fatalf("metadata of %s: found %v, %v", name, found, err)
	}
	return m
}

// metaBytes is pvc-a's metadata file as it is on disk.
func (h *rewrapHarness) metaBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(h.d.metaPath("pvc-a"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// formatted is the key pvc-a was formatted with.
func (h *rewrapHarness) formatted(t *testing.T) []byte {
	t.Helper()
	for _, f := range h.crypt.formats {
		if strings.Contains(f.device, "pvc-a") {
			return f.key
		}
	}
	t.Fatal("pvc-a was never formatted")
	return nil
}

func (h *rewrapHarness) opensTo(t *testing.T, name string, want []byte) {
	t.Helper()
	m := h.meta(t, name)
	got, err := h.ks.Key(context.Background(), name, *m.Encryption)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s's wrapped key opens to another key (%v)", name, err)
	}
}

func hasEvent(events []string, reason, volume string) bool {
	return slices.ContainsFunc(events, func(e string) bool {
		return strings.HasPrefix(e, reason+": ") && strings.Contains(e, volume)
	})
}

// U-189.
func TestRewrapMovesAVolumeToTheNewestKEK(t *testing.T) {
	h := newRewrapHarness(t)
	h.create(t, createReq("pvc-a", gib))
	formats, opens := len(h.crypt.formats), len(h.crypt.opens)
	h.src.data[kekV2] = kekOf(2)

	if changed := h.rewrap(t); !slices.Equal(changed, []string{"pvc-a"}) {
		t.Fatalf("rewrapped %v, want pvc-a", changed)
	}
	if id := h.meta(t, "pvc-a").Encryption.KeyID; id != kekV2 {
		t.Fatalf("wrapped under %s, want %s", id, kekV2)
	}
	h.opensTo(t, "pvc-a", h.formatted(t))
	if !hasEvent(h.events, rewrappedReason, "pvc-a") {
		t.Fatalf("events %v lack %s for pvc-a", h.events, rewrappedReason)
	}
	if len(h.crypt.formats) != formats || len(h.crypt.opens) != opens {
		t.Fatal("the rewrap ran cryptsetup")
	}
}

// U-190.
func TestRewrapLeavesACurrentVolumeAlone(t *testing.T) {
	h := newRewrapHarness(t)
	private, public := recoveryPair(t)
	_ = private
	h.d.deps.Recovery = public
	h.create(t, createReq("pvc-a", gib))
	before := h.metaBytes(t)
	if changed := h.rewrap(t); len(changed) != 0 || len(h.events) != 0 {
		t.Fatalf("rewrapped %v with events %v", changed, h.events)
	}
	if !bytes.Equal(h.metaBytes(t), before) {
		t.Fatal("the metadata file of a current volume was rewritten")
	}
}

// U-191 and U-192: a missing copy is added, and a copy under another
// recovery key is replaced.
func TestRewrapSealsUnderTheConfiguredRecoveryKey(t *testing.T) {
	h := newRewrapHarness(t)
	h.create(t, createReq("pvc-a", gib))
	key := h.formatted(t)

	p1, r1 := recoveryPair(t)
	h.d.deps.Recovery = r1
	h.rewrap(t)
	m := h.meta(t, "pvc-a")
	if m.Recovery == nil || m.Recovery.KeyID != r1.ID() {
		t.Fatalf("recovery copy %+v, want one under %s", m.Recovery, r1.ID())
	}
	if got, err := recoverykey.Open(p1, "pvc-a", *m.Recovery); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the added copy opens to another key (%v)", err)
	}

	p2, r2 := recoveryPair(t)
	h.d.deps.Recovery = r2
	h.rewrap(t)
	m = h.meta(t, "pvc-a")
	if m.Recovery == nil || m.Recovery.KeyID != r2.ID() {
		t.Fatalf("recovery copy %+v, want it replaced by one under %s", m.Recovery, r2.ID())
	}
	if got, err := recoverykey.Open(p2, "pvc-a", *m.Recovery); err != nil || !bytes.Equal(got, key) {
		t.Fatalf("the replacing copy opens to another key (%v)", err)
	}
}

// U-193.
func TestRewrapKeepsACopyWhenNoRecoveryKeyIsConfigured(t *testing.T) {
	h := newRewrapHarness(t)
	_, r := recoveryPair(t)
	h.d.deps.Recovery = r
	h.create(t, createReq("pvc-a", gib))
	h.d.deps.Recovery = nil
	before := h.metaBytes(t)
	h.rewrap(t)
	if !bytes.Equal(h.metaBytes(t), before) {
		t.Fatal("removing the recovery key changed the volume's metadata")
	}
}

// U-194.
func TestRewrapRecoversAVolumeWhoseKEKIsLost(t *testing.T) {
	h := newRewrapHarness(t)
	private, r := recoveryPair(t)
	h.d.deps.Recovery = r
	h.create(t, createReq("pvc-a", gib))
	// The Secret was lost and the operator created a new one.
	h.src.data = map[string][]byte{kekV2: kekOf(2)}
	h.private = private

	if changed := h.rewrap(t); !slices.Equal(changed, []string{"pvc-a"}) {
		t.Fatalf("rewrapped %v, want pvc-a", changed)
	}
	if id := h.meta(t, "pvc-a").Encryption.KeyID; id != kekV2 {
		t.Fatalf("wrapped under %s, want %s", id, kekV2)
	}
	h.opensTo(t, "pvc-a", h.formatted(t))
	if !hasEvent(h.events, recoveredReason, "pvc-a") {
		t.Fatalf("events %v lack %s for pvc-a", h.events, recoveredReason)
	}
}

// U-195: a lost KEK without a recovery copy, or without the recovery Secret,
// leaves the volume as it is and fails the pass for it alone.
func TestRewrapCannotRecoverWithoutCopyOrSecret(t *testing.T) {
	for _, tc := range []struct {
		name        string
		withCopy    bool
		wantPrivate int
	}{
		{name: "no recovery copy", wantPrivate: 0},
		{name: "no recovery Secret", withCopy: true, wantPrivate: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newRewrapHarness(t)
			_, r := recoveryPair(t)
			if tc.withCopy {
				h.d.deps.Recovery = r
			}
			h.create(t, createReq("pvc-a", gib))
			h.d.deps.Recovery = nil
			h.src.data = map[string][]byte{kekV2: kekOf(2)}
			// A healthy volume beside it still gets its copy.
			h.create(t, createReq("pvc-b", gib))
			h.d.deps.Recovery = r
			before := h.metaBytes(t)

			changed, err := h.d.Rewrap(context.Background())
			if err == nil || !strings.Contains(err.Error(), "pvc-a") {
				t.Fatalf("Rewrap error %v, want one naming pvc-a", err)
			}
			if !slices.Equal(changed, []string{"pvc-b"}) {
				t.Fatalf("rewrapped %v, want pvc-b", changed)
			}
			if !bytes.Equal(h.metaBytes(t), before) && !tc.withCopy {
				t.Fatal("the unrecoverable volume's metadata changed")
			}
			if m := h.meta(t, "pvc-a"); m.Encryption.KeyID != kekV1 {
				t.Fatalf("the unrecoverable volume names %s, want %s still", m.Encryption.KeyID, kekV1)
			}
			if h.privateReads != tc.wantPrivate {
				t.Fatalf("read the recovery Secret %d times, want %d", h.privateReads, tc.wantPrivate)
			}
		})
	}
}

// U-196.
func TestRewrapWritesNothingWhileTheSecretIsUnreadable(t *testing.T) {
	h := newRewrapHarness(t)
	h.create(t, createReq("pvc-a", gib))
	_, r := recoveryPair(t)
	h.d.deps.Recovery = r
	h.src.err = errors.New("connection refused")
	before := h.metaBytes(t)
	if _, err := h.d.Rewrap(context.Background()); err == nil {
		t.Fatal("Rewrap succeeded without the Secret")
	}
	if !bytes.Equal(h.metaBytes(t), before) || h.privateReads != 0 {
		t.Fatalf("metadata rewritten or recovery Secret read (%d) while the KEK Secret is unreadable", h.privateReads)
	}
}

// U-197.
func TestRewrapSkipsAVolumeDeletedSinceTheListing(t *testing.T) {
	h := newRewrapHarness(t)
	changed, err := h.d.rewrapOne(context.Background(), "pvc-gone", &recoverySecret{})
	if err != nil || changed {
		t.Fatalf("rewrapOne of a missing volume = %v, %v", changed, err)
	}
}

// U-198.
func TestRewrapLeavesAPlainVolumeAlone(t *testing.T) {
	h := newRewrapHarness(t)
	h.d.cfg.KeyStore = ""
	h.create(t, createReq("pvc-a", gib))
	h.d.cfg.KeyStore = SecretKeyStoreName
	h.src.data[kekV2] = kekOf(2)
	_, r := recoveryPair(t)
	h.d.deps.Recovery = r
	before := h.metaBytes(t)
	if changed := h.rewrap(t); len(changed) != 0 {
		t.Fatalf("rewrapped plain volumes %v", changed)
	}
	if !bytes.Equal(h.metaBytes(t), before) {
		t.Fatal("a plain volume's metadata was rewritten")
	}
}

// kekV3 is the third key-encryption key of the rotation tests.
const kekV3 = "3-5d0a6f12"

// previousIDs lists the KEK IDs of a volume's previous wraps in file order.
func previousIDs(m volumeMeta) []string {
	ids := make([]string, 0, len(m.Previous))
	for _, w := range m.Previous {
		ids = append(ids, w.KeyID)
	}
	return ids
}

// U-204: each rotation keeps the wrap it replaces, newest first, and every
// kept wrap opens to the volume key.
func TestRewrapKeepsThePreviousWraps(t *testing.T) {
	h := newRewrapHarness(t)
	h.create(t, createReq("pvc-a", gib))
	key := h.formatted(t)
	h.src.data[kekV2] = kekOf(2)
	h.rewrap(t)
	h.src.data[kekV3] = kekOf(3)
	h.rewrap(t)

	m := h.meta(t, "pvc-a")
	if m.Encryption.KeyID != kekV3 || !slices.Equal(previousIDs(m), []string{kekV2, kekV1}) {
		t.Fatalf("wrapped under %s with previous %v, want %s with [%s %s]",
			m.Encryption.KeyID, previousIDs(m), kekV3, kekV2, kekV1)
	}
	for _, w := range m.Previous {
		got, err := h.ks.Key(context.Background(), "pvc-a", w)
		if err != nil || !bytes.Equal(got, key) {
			t.Fatalf("the previous wrap under %s opens to another key (%v)", w.KeyID, err)
		}
	}
}

// U-205: with the newest KEK removed from the Secret, the volume still stages
// through its previous wrap, and the pass wraps it under the newest KEK left
// without reading the recovery Secret.
func TestARemovedNewestKEKFallsBackToThePreviousWrap(t *testing.T) {
	h := newRewrapHarness(t)
	_, r := recoveryPair(t)
	h.d.deps.Recovery = r
	h.create(t, createReq("pvc-a", gib))
	key := h.formatted(t)
	h.src.data[kekV2] = kekOf(2)
	h.rewrap(t)
	// A GitOps revert takes the new KEK out of the Secret again.
	delete(h.src.data, kekV2)
	ctx := context.Background()
	if _, err := h.ks.load(ctx); err != nil {
		t.Fatal(err)
	}

	got, err := h.d.volumeKey(ctx, h.meta(t, "pvc-a"))
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("staging after the revert: %v", err)
	}
	h.events = nil
	if changed := h.rewrap(t); !slices.Equal(changed, []string{"pvc-a"}) {
		t.Fatalf("rewrapped %v, want pvc-a", changed)
	}
	m := h.meta(t, "pvc-a")
	if m.Encryption.KeyID != kekV1 || len(m.Previous) != 0 {
		t.Fatalf("wrapped under %s with previous %v, want %s with none", m.Encryption.KeyID, previousIDs(m), kekV1)
	}
	h.opensTo(t, "pvc-a", key)
	if h.privateReads != 0 {
		t.Fatalf("read the recovery Secret %d times", h.privateReads)
	}
	if !hasEvent(h.events, rewrappedReason, "pvc-a") {
		t.Fatalf("events %v lack %s for pvc-a", h.events, rewrappedReason)
	}
	// A KMIP key can be deactivated rather than gone, so the event says
	// only that the current wrap did not open.
	for _, e := range h.events {
		if !strings.HasPrefix(e, rewrappedReason) || !strings.Contains(e, "pvc-a") {
			continue
		}
		if strings.Contains(e, "was gone") || !strings.Contains(e, "did not open") {
			t.Fatalf("event %q claims the KEK was gone, want that its wrap did not open", e)
		}
	}
}

// U-206: a previous wrap is dropped once its KEK leaves the Secret, the
// current wrap stays as it is, and no event is emitted.
func TestRewrapDropsAPreviousWrapWhoseKEKIsGone(t *testing.T) {
	h := newRewrapHarness(t)
	h.create(t, createReq("pvc-a", gib))
	h.src.data[kekV2] = kekOf(2)
	h.rewrap(t)
	current := h.meta(t, "pvc-a").Encryption
	delete(h.src.data, kekV1)
	h.events = nil

	if changed := h.rewrap(t); !slices.Equal(changed, []string{"pvc-a"}) {
		t.Fatalf("rewrote %v, want pvc-a", changed)
	}
	m := h.meta(t, "pvc-a")
	if len(m.Previous) != 0 {
		t.Fatalf("kept the previous wraps %v", previousIDs(m))
	}
	if m.Encryption.KeyID != current.KeyID || !bytes.Equal(m.Encryption.Wrapped, current.Wrapped) {
		t.Fatal("the current wrap changed")
	}
	if len(h.events) != 0 {
		t.Fatalf("emitted %v", h.events)
	}
	if changed := h.rewrap(t); len(changed) != 0 {
		t.Fatalf("the next pass rewrote %v", changed)
	}
}

// U-208: a create whose directory sync fails after the rename leaves no
// metadata file, so the retry creates the volume again instead of reporting
// one whose data the failed create removed.
func TestACreateWhoseMetadataSyncFailsIsCreatedAgain(t *testing.T) {
	h := newRewrapHarness(t)
	sync := syncDir
	syncDir = func(string) error { return errors.New("input/output error") }
	_, err := h.d.Controller().CreateVolume(context.Background(), createReq("pvc-a", gib))
	syncDir = sync
	if err == nil {
		t.Fatal("CreateVolume succeeded although the metadata was not synced")
	}
	if exists(h.d.metaPath("pvc-a")) {
		t.Fatal("the failed create left its metadata file")
	}
	formats := len(h.crypt.formats)
	h.create(t, createReq("pvc-a", gib))
	if len(h.crypt.formats) != formats+1 || !exists(h.d.imagePath("pvc-a")) {
		t.Fatal("the retry did not create the volume again")
	}
}
