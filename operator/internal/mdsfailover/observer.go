// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Kubernetes observer: reads the StatefulSet, its pods, and their nodes into
// an Observation (design-pnfs-mds-standby.md §7.2).
//
// Every read is retried 3 times, 2 seconds apart, and a read that still fails
// fails the whole observation. A pass that cannot read what its decision
// depends on learns nothing, and is never counted as having seen a loss.

package mdsfailover

import (
	"context"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// ClusterLabel is the pod and StatefulSet label carrying the storage
	// cluster's ID.
	ClusterLabel = "storage.simplyblock.io/cluster-id"
	// ContainerName is the runner container whose ID names a boot.
	ContainerName = "mds-runner"

	revisionLabel = "controller-revision-hash"

	// defaultLeaseDuration is the kubelet's default, used for a Lease that
	// does not state its own.
	defaultLeaseDuration = 40 * time.Second
	// leaseReadTimeout bounds the uncached Lease GET, so a hung API server
	// cannot stall the pass; a read that times out says nothing.
	leaseReadTimeout = time.Second
)

// Sessions says which pods have a csi-link session now.
type Sessions interface {
	HasSession(pod string) bool
	// SessionSince is when the pod's session completed its handshake, zero
	// without one.
	SessionSince(pod string) time.Time
}

// KubeObserver observes one StatefulSet of the metadata server.
type KubeObserver struct {
	Client client.Client
	// LeaseReader reads the kubelet Leases uncached (mgr.GetAPIReader), so a
	// stalled watch never freezes them. Nil reads no Lease.
	LeaseReader client.Reader
	Namespace   string
	StatefulSet string
	Sessions    Sessions
	Clock       Clock

	// leases is when this observer last saw the active node's Lease renewal
	// change, on its own clock, so a node's clock skew never makes a Lease look
	// stale. Only the node read in the latest pass is kept.
	mu     sync.Mutex
	leases map[string]leaseSeen
}

type leaseSeen struct {
	renewed time.Time // the Lease's renewTime, as the node wrote it
	seenAt  time.Time // when this observer first saw that value
}

// Observe reads the StatefulSet, its pods, and each pod's node.
func (o *KubeObserver) Observe(ctx context.Context) (Observation, error) {
	sts, err := readWithRetry(ctx, o.Clock, func() (*appsv1.StatefulSet, error) {
		var s appsv1.StatefulSet
		err := o.Client.Get(ctx, client.ObjectKey{Namespace: o.Namespace, Name: o.StatefulSet}, &s)
		return &s, err
	})
	if err != nil {
		return Observation{}, fmt.Errorf("reading StatefulSet %s: %w", o.StatefulSet, err)
	}
	rec, err := ParseRecord(sts.Annotations)
	if err != nil {
		return Observation{}, err
	}
	obs := Observation{
		Cluster:        sts.Labels[ClusterLabel],
		StatefulSet:    sts.Name,
		StatefulSetUID: string(sts.UID),
		Version:        sts.ResourceVersion,
		Record:         rec,
		StateVolume:    sts.Annotations[AnnotationStateVolume],
		UpdateRevision: sts.Status.UpdateRevision,
	}
	if sts.Spec.Replicas != nil {
		obs.Replicas = int(*sts.Spec.Replicas)
	}

	pods, err := readWithRetry(ctx, o.Clock, func() ([]corev1.Pod, error) {
		var list corev1.PodList
		selector := labels.SelectorFromSet(sts.Spec.Selector.MatchLabels)
		err := o.Client.List(ctx, &list, client.InNamespace(o.Namespace), client.MatchingLabelsSelector{Selector: selector})
		return list.Items, err
	})
	if err != nil {
		return Observation{}, fmt.Errorf("listing the pods of %s: %w", o.StatefulSet, err)
	}
	activeNode := ""
	for i := range pods {
		g, err := o.guest(ctx, &pods[i], pods[i].Name == rec.Active)
		if err != nil {
			return Observation{}, err
		}
		if pods[i].Name == rec.Active {
			activeNode = g.Node
		}
		obs.Guests = append(obs.Guests, g)
	}
	o.keepLease(activeNode)
	sortGuests(obs.Guests)
	return obs, nil
}

// guest reads one pod and its node. Only the active's silence decides
// anything, so only its node's Lease is read.
func (o *KubeObserver) guest(ctx context.Context, pod *corev1.Pod, active bool) (Guest, error) {
	g := Guest{
		Pod:        pod.Name,
		Ordinal:    Ordinal(pod.Name),
		Node:       pod.Spec.NodeName,
		UID:        string(pod.UID),
		Instance:   Instance(pod),
		PodIP:      pod.Status.PodIP,
		Revision:   pod.Labels[revisionLabel],
		Ready:      podReady(pod),
		Deleting:   !pod.DeletionTimestamp.IsZero(),
		HasSession: o.Sessions != nil && o.Sessions.HasSession(pod.Name),
	}
	if g.HasSession {
		g.SessionSince = o.Sessions.SessionSince(pod.Name)
	}
	if g.Node == "" {
		return g, nil
	}
	node, err := readWithRetry(ctx, o.Clock, func() (*corev1.Node, error) {
		var n corev1.Node
		err := o.Client.Get(ctx, client.ObjectKey{Name: g.Node}, &n)
		return &n, err
	})
	switch {
	case apierrors.IsNotFound(err):
		// A node that is gone is not Ready, and is silent.
		g.NodeSilent = true
		return g, nil
	case err != nil:
		return Guest{}, fmt.Errorf("reading node %s: %w", g.Node, err)
	}
	switch nodeReadyStatus(node) {
	case corev1.ConditionTrue:
		g.NodeReady = true
	case corev1.ConditionUnknown:
		// The node controller's verdict after its grace: silence it measured.
		g.NodeSilent = true
		return g, nil
	}
	// A kubelet reporting NotReady still renews its Lease, so a stale Lease is
	// silence whatever the node's Ready condition says.
	if active && o.leaseStale(ctx, g.Node) {
		g.NodeReady, g.NodeSilent = false, true
	}
	return g, nil
}

// leaseStale is a node whose kubelet Lease this observer has seen unchanged
// for half the Lease's duration: two missed renewals, since the kubelet renews
// every quarter. A Lease it cannot read says nothing, so the node's condition
// stands, as it did before Leases were read. A Lease seen for the first time
// is fresh.
func (o *KubeObserver) leaseStale(ctx context.Context, node string) bool {
	if o.LeaseReader == nil {
		return false
	}
	readCtx, cancel := context.WithTimeout(ctx, leaseReadTimeout)
	defer cancel()
	var l coordinationv1.Lease
	if err := o.LeaseReader.Get(readCtx, client.ObjectKey{Namespace: corev1.NamespaceNodeLease, Name: node}, &l); err != nil {
		return false
	}
	if l.Spec.RenewTime == nil {
		return false
	}
	renewed := l.Spec.RenewTime.Time
	now := o.Clock.Now()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.leases == nil {
		o.leases = map[string]leaseSeen{}
	}
	seen, ok := o.leases[node]
	if !ok || !seen.renewed.Equal(renewed) {
		o.leases[node] = leaseSeen{renewed: renewed, seenAt: now}
		return false
	}
	duration := defaultLeaseDuration
	if d := l.Spec.LeaseDurationSeconds; d != nil && *d > 0 {
		duration = time.Duration(*d) * time.Second
	}
	return now.Sub(seen.seenAt) > duration/2
}

// keepLease forgets every node's Lease but node's, so node churn cannot grow
// the map. An empty node forgets them all.
func (o *KubeObserver) keepLease(node string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for n := range o.leases {
		if n != node {
			delete(o.leases, n)
		}
	}
}

// Instance names one boot of a metadata server's guest: the pod's UID and its
// runner container's ID, the assembledBy format. A pod with no running runner
// yet is named by its UID alone, which matches no recorded instance.
func Instance(pod *corev1.Pod) string {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == ContainerName && c.ContainerID != "" {
			return string(pod.UID) + "/" + c.ContainerID
		}
	}
	return string(pod.UID)
}

// Ordinal is the number a StatefulSet's pod name ends in, or -1.
func Ordinal(pod string) int {
	if _, n, ok := utils.SplitMDSPodName(pod); ok {
		return int(n)
	}
	return -1
}

func sortGuests(gs []Guest) {
	for i := 1; i < len(gs); i++ {
		for j := i; j > 0 && gs[j].Ordinal < gs[j-1].Ordinal; j-- {
			gs[j], gs[j-1] = gs[j-1], gs[j]
		}
	}
}

func podReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

func nodeReadyStatus(node *corev1.Node) corev1.ConditionStatus {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status
		}
	}
	return corev1.ConditionFalse
}
