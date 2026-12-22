// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// RunWhileLeading: work that only one controller replica may do at a time,
// held behind a coordination.k8s.io Lease.
//
// The CSI sidecars elect their own leaders, which covers every CSI call. Work
// the controller plugin starts by itself, such as the consistency-group label
// watcher, is behind no sidecar, so with more than one replica it needs a
// lease of its own. It lives beside the Manager because both are the driver's
// Kubernetes plumbing; the operator elects through controller-runtime and has
// no use for it.

package kubernetes

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sclient "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
	"k8s.io/klog"
)

// The defaults match the CSI sidecars' (csi-lib-utils), so the plugin's work
// and the sidecars' hand over within the same bound when a replica dies.
const (
	DefaultLeaseDuration = 15 * time.Second
	DefaultRenewDeadline = 10 * time.Second
	DefaultRetryPeriod   = 5 * time.Second
)

// LeaderConfig names the Lease and this replica's claim on it. A zero duration
// takes the default.
type LeaderConfig struct {
	// Client is the API the Lease is read and written through. Nil runs the
	// work unguarded.
	Client k8sclient.Interface
	// Namespace and Name locate the Lease.
	Namespace string
	Name      string
	// Identity is this replica's name in the Lease's holderIdentity; the pod
	// name, so a reader can tell which pod leads.
	Identity string

	LeaseDuration time.Duration
	RenewDeadline time.Duration
	RetryPeriod   time.Duration
}

// RunWhileLeading calls work each time this replica acquires the Lease, with a
// context that is canceled when the Lease is lost. work may return at once and
// leave goroutines running on that context; they must stop when it is done.
// After a loss the replica stands for election again. RunWhileLeading returns
// when ctx is done, releasing the Lease if it holds it, so a standby takes
// over at its next retry rather than after the lease expires.
//
// With no client there is nothing to elect through, and work runs once on ctx.
func RunWhileLeading(ctx context.Context, cfg LeaderConfig, work func(context.Context)) {
	if cfg.Client == nil {
		work(ctx)
		<-ctx.Done()
		return
	}

	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Namespace: cfg.Namespace, Name: cfg.Name},
		Client:     cfg.Client.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: cfg.Identity},
	}
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock:            lock,
		LeaseDuration:   orDefault(cfg.LeaseDuration, DefaultLeaseDuration),
		RenewDeadline:   orDefault(cfg.RenewDeadline, DefaultRenewDeadline),
		RetryPeriod:     orDefault(cfg.RetryPeriod, DefaultRetryPeriod),
		ReleaseOnCancel: true,
		Name:            cfg.Name,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(leading context.Context) {
				klog.Infof("lease %s/%s acquired by %s", cfg.Namespace, cfg.Name, cfg.Identity)
				work(leading)
			},
			OnStoppedLeading: func() {
				klog.Infof("lease %s/%s no longer held by %s", cfg.Namespace, cfg.Name, cfg.Identity)
			},
		},
	})
	if err != nil {
		// Only an invalid configuration fails here, which is a programming
		// error in the caller rather than a state of the cluster.
		klog.Errorf("lease %s/%s: %v; the work it guards does not run", cfg.Namespace, cfg.Name, err)
		return
	}

	// Run returns when the lease is lost or ctx is done. A loss is followed by
	// another election, since the replica is still a valid standby.
	for ctx.Err() == nil {
		elector.Run(ctx)
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}
