// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The per-volume metadata file: what a volume is, recorded next to it, so the
// capacity computation and every later call read the same facts the volume
// context carries.

package controlplanestorage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/simplyblock/csi-driver/internal/recoverykey"
)

// Backing is how a volume is stored on the node.
type Backing string

const (
	// BackingLoopFile is a preallocated ext4 image attached as a loop device.
	BackingLoopFile Backing = "LoopFile"
	// BackingDirectory is a plain directory whose size nothing enforces.
	BackingDirectory Backing = "Directory"
)

// BackingAttribute is the volume-context key carrying the backing.
const BackingAttribute = "storage.simplyblock.io/backing"

// metaSuffix ends the name of a volume's metadata file, which sits next to
// the volume under the root.
const metaSuffix = ".json"

// volumeMeta is one volume's metadata file.
type volumeMeta struct {
	Name    string  `json:"name"`
	Size    int64   `json:"size"`
	Backing Backing `json:"backing"`
	// Encryption is the wrapped volume key of an encrypted volume, and nil
	// for a volume stored in plain form (design §5.9).
	Encryption *WrappedKey `json:"encryption,omitempty"`
	// Previous holds the volume key wrapped under older key-encryption keys
	// that its store still holds, newest first, so that removing or reverting
	// the newest one leaves a working wrap (design §5.9.5).
	Previous []WrappedKey `json:"previousEncryption,omitempty"`
	// Recovery is the volume key sealed under the recovery key, when one was
	// configured (design §5.9.4).
	Recovery *recoverykey.Wrap `json:"recovery,omitempty"`
}

func (d *Driver) metaPath(name string) string {
	return filepath.Join(d.cfg.Root, name+metaSuffix)
}

// writeMeta writes the metadata file under a temporary name and renames it
// into place, so the file is either absent or complete.
func (d *Driver) writeMeta(m volumeMeta) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(d.cfg.Root, "."+m.Name+metaSuffix+".*")
	if err != nil {
		return fmt.Errorf("write metadata of %s: %w", m.Name, err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write metadata of %s: %w", m.Name, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync metadata of %s: %w", m.Name, err)
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), d.metaPath(m.Name)); err != nil {
		return fmt.Errorf("write metadata of %s: %w", m.Name, err)
	}
	// The rename is durable only once the directory is synced. The rewrap
	// pass reports a new wrap after this returns, and an administrator
	// removes a key on that report (design §5.9.5).
	return syncDir(d.cfg.Root)
}

// syncDir fsyncs a directory, making the renames inside it durable. Tests
// replace it to fail after a rename.
var syncDir = func(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return f.Close()
}

// readMeta reads one volume's metadata. A volume without a metadata file is
// reported with found false, and no error.
func (d *Driver) readMeta(name string) (volumeMeta, bool, error) {
	b, err := os.ReadFile(d.metaPath(name))
	if errors.Is(err, os.ErrNotExist) {
		return volumeMeta{}, false, nil
	}
	if err != nil {
		return volumeMeta{}, false, err
	}
	var m volumeMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return volumeMeta{}, false, fmt.Errorf("parse metadata of %s: %w", name, err)
	}
	return m, true, nil
}

// listMeta reads every volume's metadata under the root.
func (d *Driver) listMeta() ([]volumeMeta, error) {
	entries, err := os.ReadDir(d.cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", d.cfg.Root, err)
	}
	var metas []volumeMeta
	for _, e := range entries {
		name, ok := strings.CutSuffix(e.Name(), metaSuffix)
		if !ok || e.IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		m, found, err := d.readMeta(name)
		if err != nil {
			return nil, err
		}
		if found {
			metas = append(metas, m)
		}
	}
	return metas, nil
}
