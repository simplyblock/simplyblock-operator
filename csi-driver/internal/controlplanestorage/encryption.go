// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Encrypted volumes: a LUKS2 container inside the loop file, opened as a
// dm-crypt mapping, under a volume key the key store wraps
// (design-controlplane-storage.md §5.9).

package controlplanestorage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/klog"

	"github.com/simplyblock/atlas/luks"
)

// mapperPrefix starts the name of every mapping the driver opens.
const mapperPrefix = "controlplane-storage-"

func mapperName(volume string) string { return mapperPrefix + volume }

// imageSize is how large a LoopFile volume's image is: its size, and the
// LUKS2 header in front of it when it is encrypted.
func imageSize(m volumeMeta) int64 {
	if m.Encryption != nil {
		return m.Size + luks.HeaderBytes
	}
	return m.Size
}

// newVolumeKeyStore is the store new volumes are encrypted with, nil when
// --key-store is empty.
func (d *Driver) newVolumeKeyStore() (KeyStore, error) {
	if d.cfg.KeyStore == "" {
		return nil, nil
	}
	ks := d.keyStore(d.cfg.KeyStore)
	if ks == nil || d.deps.Crypt == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"--key-store is %s and the plugin runs no such key store", d.cfg.KeyStore)
	}
	return ks, nil
}

func (d *Driver) keyStore(name string) KeyStore {
	for _, ks := range d.deps.KeyStores {
		if ks.Name() == name {
			return ks
		}
	}
	return nil
}

// requireEncryptionSupport refuses a node that cannot hold an encrypted
// volume: one without loop devices, or without dm_crypt. An encrypted volume
// never falls back to a directory, which would hold its data in plain form.
func (d *Driver) requireEncryptionSupport(ctx context.Context, backing Backing) error {
	if backing != BackingLoopFile {
		return status.Errorf(codes.FailedPrecondition,
			"volumes are encrypted and %s has no loop devices to hold an encrypted volume", d.cfg.NodeID)
	}
	if err := d.ensureModule(ctx, "dm_crypt"); err != nil {
		return status.Errorf(codes.FailedPrecondition,
			"volumes are encrypted and %s cannot load dm_crypt: %v", d.cfg.NodeID, status.Convert(err).Message())
	}
	return nil
}

// createEncrypted allocates the image with room for the header, formats it as
// LUKS2 under a new volume key, and creates the filesystem inside the
// mapping. It records the wrapped key in m, which the caller writes as the
// metadata file.
func (d *Driver) createEncrypted(ctx context.Context, ks KeyStore, m *volumeMeta) error {
	key, wrapped, err := ks.NewKey(ctx, m.Name)
	if err != nil {
		return err
	}
	defer clear(key)
	m.Encryption = &wrapped
	if r := d.deps.Recovery; r != nil {
		sealed, err := r.Seal(m.Name, key)
		if err != nil {
			return status.Error(codes.Internal, err.Error())
		}
		m.Recovery = &sealed
	}
	img := d.imagePath(m.Name)
	if err := d.run(ctx, "fallocate", "-l", strconv.FormatInt(imageSize(*m), 10), img); err != nil {
		return err
	}
	if err := d.deps.Crypt.Format(ctx, img, key); err != nil {
		return status.Errorf(codes.Internal, "format %s: %v", img, status.Convert(err).Message())
	}
	device, release, err := d.deps.Loops.Attach(img)
	if err != nil {
		return status.Errorf(codes.Internal, "attach %s: %v", img, err)
	}
	defer func() {
		if err := release(); err != nil {
			klog.Warningf("release %s after creating %s: %v", device, m.Name, err)
		}
	}()
	name := mapperName(m.Name)
	if err := d.deps.Crypt.Open(ctx, device, name, key); err != nil {
		return status.Errorf(codes.Internal, "open %s: %v", img, status.Convert(err).Message())
	}
	mkfsErr := d.run(ctx, "mkfs.ext4", "-q", "-F", "-m", "0", "-E", "nodiscard", d.deps.Crypt.MapperPath(name))
	// The mapping is closed even when the call was canceled during mkfs,
	// because nothing else would close it.
	if err := d.deps.Crypt.Close(context.WithoutCancel(ctx), name); err != nil {
		return status.Errorf(codes.Internal, "close %s: %v", name, err)
	}
	return mkfsErr
}

// stagingKey is the key NodeStageVolume opens an encrypted volume's mapping
// with. It is nil for a volume in plain form, and for one whose mapping is
// open already, which is used as it is.
func (d *Driver) stagingKey(ctx context.Context, m volumeMeta) ([]byte, error) {
	if m.Encryption == nil {
		return nil, nil
	}
	if d.deps.Crypt == nil {
		return d.volumeKey(ctx, m)
	}
	open, err := d.deps.Crypt.IsOpen(mapperName(m.Name))
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	if open {
		return nil, nil
	}
	return d.volumeKey(ctx, m)
}

// volumeKey unwraps an encrypted volume's key with the store its metadata
// names.
func (d *Driver) volumeKey(ctx context.Context, m volumeMeta) ([]byte, error) {
	ks := d.keyStore(m.Encryption.KeyStore)
	if ks == nil || d.deps.Crypt == nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s is encrypted under key store %q, which the plugin on %s does not run",
			m.Name, m.Encryption.KeyStore, d.cfg.NodeID)
	}
	key, err := ks.Key(ctx, m.Name, *m.Encryption)
	if status.Code(err) == codes.FailedPrecondition {
		// The newest KEK was removed or reverted: an older wrap still opens.
		if previous, _ := previousKey(ctx, ks, m); previous != nil {
			key, err = previous, nil
		}
	}
	if err != nil {
		return nil, err
	}
	// After a reboot nothing may have loaded dm_crypt yet.
	if err := d.ensureModule(ctx, "dm_crypt"); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition,
			"volume %s is encrypted and %s cannot load dm_crypt: %v", m.Name, d.cfg.NodeID, status.Convert(err).Message())
	}
	return key, nil
}

// previousKey unwraps the volume key from the first of the volume's previous
// wraps that opens, and returns the ID of the KEK it opened under. It returns
// nil when none opens.
func previousKey(ctx context.Context, ks KeyStore, m volumeMeta) ([]byte, string) {
	for _, w := range m.Previous {
		key, err := ks.Key(ctx, m.Name, w)
		if err == nil {
			return key, w.KeyID
		}
		klog.V(2).Infof("the previous wrap of volume %s under %s does not open: %v", m.Name, w.KeyID, err)
	}
	return nil, ""
}

// closeMapping closes a volume's mapping when one is open.
func (d *Driver) closeMapping(ctx context.Context, volume string) error {
	if d.deps.Crypt == nil {
		return nil
	}
	if err := d.deps.Crypt.Close(ctx, mapperName(volume)); err != nil {
		return status.Errorf(codes.Internal, "close %s: %v", mapperName(volume), err)
	}
	return nil
}

// zeroHeader overwrites an encrypted image's LUKS2 header with zeros and
// syncs it, which destroys every copy of the data-encryption key before the
// image is removed. An image not there has nothing to destroy.
func zeroHeader(img string) error {
	f, err := os.OpenFile(img, os.O_WRONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open %s to destroy its key: %w", img, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.WriteAt(make([]byte, min(st.Size(), luks.HeaderBytes)), 0); err != nil {
		_ = f.Close()
		return fmt.Errorf("zero the header of %s: %w", img, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync the header of %s: %w", img, err)
	}
	return f.Close()
}
