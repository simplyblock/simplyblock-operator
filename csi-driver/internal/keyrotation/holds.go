// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The pools held back after a rekeyed path did not come back, kept in a file on
// the host so that a hold outlives the node plugin.
//
// A hold kept only in the process ends with it, and a plugin restart is an
// ordinary event: a crash, a DaemonSet rollout, or an operator who restarts the
// plugin because a path went away. The restarted watcher's first sight of a
// settled pool is a pass, which rekeys the subsystem's next live path whatever
// state the refused one is in, removed (6.12) or still reconnecting (Rocky
// 9.5), so the next one would be given the key the target just refused and the
// subsystem would be left without a usable path.

package keyrotation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// holdsPath is where the node plugin keeps its holds: a file in the guardian's
// state directory, which the node DaemonSet mounts from the host
// (/var/lib/simplyblock/guardian) in both the chart and the operator's
// workloads. A directory of its own would need a new mount in both, and a
// plugin running under a DaemonSet without it would write the file into the
// container and lose it on restart without a word.
const holdsPath = "/var/run/simplyblock/guardian/dhchap-key-holds.json"

// halt holds a pool back at a generation until a deadline, because a path of it
// is being given that generation's key, or was given it and was not seen to
// come back.
type halt struct {
	generation int64
	until      time.Time
	// subsystem and host name the path whose key was written, for the log and
	// for whoever reads the file on the host.
	subsystem string
	host      string
}

// persistedHold is one hold as the file stores it.
type persistedHold struct {
	Cluster    string    `json:"cluster"`
	Pool       string    `json:"pool"`
	Generation int64     `json:"generation"`
	Until      time.Time `json:"until"`
	Subsystem  string    `json:"subsystem"`
	Host       string    `json:"host"`
}

type holdsFile struct {
	Holds []persistedHold `json:"holds"`
}

// holdStore reads and writes the holds file at path. It carries no key
// material: a hold names a pool, a generation, and a path, never a secret.
type holdStore struct{ path string }

// load reads the holds. A missing file is no holds; a file that cannot be read
// or parsed is an error, since it may hide one.
func (s holdStore) load() (map[poolKey]halt, error) {
	holds := map[poolKey]halt{}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return holds, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", s.path, err)
	}
	var file holdsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse %s: %w", s.path, err)
	}
	for _, h := range file.Holds {
		holds[poolKey{cluster: h.Cluster, pool: h.Pool}] = halt{
			generation: h.Generation, until: h.Until, subsystem: h.Subsystem, host: h.Host,
		}
	}
	return holds, nil
}

// save replaces the file with holds. It writes a temporary file beside it and
// renames that over it, so that a plugin killed mid-write leaves the old file
// or the new one, never part of either.
func (s holdStore) save(holds map[poolKey]halt) error {
	file := holdsFile{Holds: make([]persistedHold, 0, len(holds))}
	for key, h := range holds {
		file.Holds = append(file.Holds, persistedHold{
			Cluster: key.cluster, Pool: key.pool,
			Generation: h.generation, Until: h.until.UTC(), Subsystem: h.subsystem, Host: h.host,
		})
	}
	sort.Slice(file.Holds, func(i, j int) bool {
		a, b := file.Holds[i], file.Holds[j]
		return a.Cluster < b.Cluster || (a.Cluster == b.Cluster && a.Pool < b.Pool)
	})
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the holds: %w", err)
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(s.path)+".*")
	if err != nil {
		return fmt.Errorf("write the holds: %w", err)
	}
	_, writeErr := tmp.Write(data)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write %s: %w", tmp.Name(), err)
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("replace %s: %w", s.path, err)
	}
	return nil
}
