// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests of reattaching a mounted pNFS volume's namespace, driven through the
// primer's per-tick pass with the fabric and the clock faked.

package node

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/simplyblock/atlas/nfsclient"

	csicommon "github.com/simplyblock/csi-driver/internal/csi/common"
)

const stagedVolume = "c:p:6e17"

// lostNamespace is a mounted pNFS volume whose namespace the kernel removed.
// An attach that succeeds brings the namespace back under a new device node.
type lostNamespace struct {
	mu        sync.Mutex
	device    string
	attaches  int
	attachErr error
	unmounted bool
	block     chan struct{}
}

func (l *lostNamespace) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.attaches
}

// primer returns a primer over the lost namespace, and the locks its
// reattacher shares with unstage.
func (l *lostNamespace) primer(t *testing.T) (*layoutPrimer, *csicommon.VolumeLocks) {
	t.Helper()
	real := namespaceIdentity
	namespaceIdentity = func(context.Context, string) (string, string, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.device == "" {
			return "", "", errors.New("no device")
		}
		return "deadbeef", l.device, nil
	}
	t.Cleanup(func() { namespaceIdentity = real })

	locks := csicommon.NewVolumeLocks()
	p := newLayoutPrimer(primeDriver)
	p.reattacher = &deviceReattacher{
		locks: locks,
		attach: func(context.Context, string) error {
			if l.block != nil {
				<-l.block
			}
			l.mu.Lock()
			defer l.mu.Unlock()
			l.attaches++
			if l.attachErr != nil {
				return l.attachErr
			}
			l.device = "/dev/nvme0n2"
			return nil
		},
		mounted: func(string) bool {
			l.mu.Lock()
			defer l.mu.Unlock()
			return !l.unmounted
		},
		now:   time.Now,
		state: map[string]*reattachState{},
	}
	return p, locks
}

func tick(p *layoutPrimer) {
	reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})
	synctest.Wait()
}

// Regression: SFAM-2850. A client that lost every path to a pNFS volume for
// longer than the controller loss timeout had its namespace removed by the
// kernel, and nothing attached it again. The mount kept working through the
// metadata server until the volume was staged anew.
func TestAMountedVolumeWhoseNamespaceIsGoneIsAttachedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := deviceAliasRecording(t)
		lost := &lostNamespace{}
		p, _ := lost.primer(t)

		tick(p)
		tick(p)

		if len(*calls) != 1 || (*calls)[0] != "deadbeef@/dev/nvme0n2" {
			t.Errorf("aliases = %v, want the namespace back and aliased as deadbeef@/dev/nvme0n2", *calls)
		}
		if got := lost.count(); got != 1 {
			t.Errorf("attached %d times, want 1", got)
		}
	})
}

// The target may stay down for long, so failed attempts back off.
func TestFailedReattachesBackOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := &lostNamespace{attachErr: errors.New("target down")}
		p, _ := lost.primer(t)

		for start := time.Now(); time.Since(start) < 10*time.Minute; time.Sleep(primeInterval) {
			tick(p)
		}

		if got := lost.count(); got < 10 || got > 15 {
			t.Errorf("attached %d times in 10 minutes of failures, want 10 to 15", got)
		}
	})
}

// An attach to a dead target blocks, and the primer serves every mount.
func TestARunningReattachNeitherHoldsThePrimerNorOverlaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := &lostNamespace{block: make(chan struct{})}
		p, _ := lost.primer(t)

		tick(p)
		tick(p)
		close(lost.block)
		synctest.Wait()

		if got := lost.count(); got != 1 {
			t.Errorf("attached %d times, want 1", got)
		}
	})
}

// Attaching a volume an unstage has just detached would leave its namespace
// connected with nothing to release it.
func TestAVolumeUnstagedMeanwhileIsNotAttachedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lost := &lostNamespace{}
		p, locks := lost.primer(t)

		// The unstage holds the lock until after the attempt has started.
		unlock := locks.Lock(stagedVolume)
		reconcileDeviceAliases(context.Background(), p, []nfsclient.Mount{pnfsMount(stagingMount, 6)})
		lost.mu.Lock()
		lost.unmounted = true
		lost.mu.Unlock()
		unlock()
		synctest.Wait()

		if got := lost.count(); got != 0 {
			t.Errorf("attached %d times after the unstage, want 0", got)
		}
	})
}
