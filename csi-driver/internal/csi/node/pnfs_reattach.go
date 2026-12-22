// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Reattaching the namespace of a mounted pNFS volume after the kernel removed
// it.
//
// A namespace that loses every path for longer than its controller loss timeout
// is removed. The connection monitor repairs only devices that still exist, and
// the guardian restarts pods, which a pNFS mount does not need: the mount is
// NFS, and its client looks the device up again. So attaching the namespace is
// the whole repair, and the primer that notices the missing device does it.

package node

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"k8s.io/klog"

	"github.com/simplyblock/atlas/nfsclient"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

const (
	// reattachTimeout bounds one attempt, which holds the volume's lock.
	reattachTimeout = time.Minute
	// reattachRetryMin doubles with each failure in a row, up to
	// reattachRetryMax.
	reattachRetryMin = 5 * time.Second
	reattachRetryMax = time.Minute
)

// deviceReattacher attaches the namespaces of mounted pNFS volumes again. Each
// attempt runs beside the primer's loop, one at a time per volume.
type deviceReattacher struct {
	// locks are the node service's volume locks, which unstage holds from
	// unmount to detach.
	locks   *csicommon.VolumeLocks
	attach  func(ctx context.Context, volumeID string) error
	mounted func(stagingPath string) bool
	now     func() time.Time

	mu    sync.Mutex
	state map[string]*reattachState
}

type reattachState struct {
	running  bool
	failures int
	retryAt  time.Time
}

// NewDeviceReattacher returns the reattacher KeepLayoutsPrimed takes.
func (ns *Server) NewDeviceReattacher() *deviceReattacher {
	return &deviceReattacher{
		locks: ns.volumeLocks,
		attach: func(ctx context.Context, volumeID string) error {
			spec, ok := backingVolumeOf(volumeID)
			if !ok {
				return fmt.Errorf("pnfs: %q is not a pNFS volume handle", volumeID)
			}
			return ns.attachBacking(ctx, spec)
		},
		mounted: isNFSMounted,
		now:     time.Now,
		state:   map[string]*reattachState{},
	}
}

// isNFSMounted reads the mount table rather than the path, which can block on
// a server that does not answer.
func isNFSMounted(path string) bool {
	mounts, err := nfsclient.ReadMountstats()
	if err != nil {
		return false
	}
	for _, m := range mounts {
		if m.MountPoint == path {
			return true
		}
	}
	return false
}

// request starts an attempt for the volume staged at stagingPath, unless one
// is running or the wait after the last failure is not over.
func (r *deviceReattacher) request(ctx context.Context, stagingPath string) {
	volumeID := filepath.Base(stagingPath)
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.state[volumeID]
	if st == nil {
		st = &reattachState{}
		r.state[volumeID] = st
	}
	if st.running || r.now().Before(st.retryAt) {
		return
	}
	st.running = true
	go func() {
		err := r.reattach(ctx, volumeID, stagingPath)
		r.finished(volumeID, err)
	}()
}

func (r *deviceReattacher) reattach(ctx context.Context, volumeID, stagingPath string) error {
	unlock := r.locks.Lock(volumeID)
	defer unlock()
	// Checked under the lock: an unstage that held it has detached the volume.
	if !r.mounted(stagingPath) {
		return nil
	}
	klog.Warningf("pnfs: %s is mounted but its namespace is gone; attaching it again", volumeID)
	ctx, cancel := context.WithTimeout(ctx, reattachTimeout)
	defer cancel()
	if err := r.attach(ctx, volumeID); err != nil {
		return err
	}
	klog.Infof("pnfs: attached the namespace of %s again", volumeID)
	return nil
}

func (r *deviceReattacher) finished(volumeID string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		delete(r.state, volumeID)
		return
	}
	st := r.state[volumeID]
	st.running = false
	wait := reattachRetryMax
	if st.failures < 4 {
		wait = min(reattachRetryMin<<st.failures, reattachRetryMax)
	}
	st.failures++
	st.retryAt = r.now().Add(wait)
	klog.Warningf("pnfs: could not attach the namespace of %s, retrying in %s: %v", volumeID, wait, err)
}
