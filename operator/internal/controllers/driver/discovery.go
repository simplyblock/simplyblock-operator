// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Asking the API server whether this cluster has snapshot support.
//
// §4.1 reads the presence of a snapshot-controller from the API serving
// snapshot.storage.k8s.io/v1 rather than from any object, because that
// controller exists to reconcile those kinds and its Deployment is named
// differently by every distribution: kube-system/snapshot-controller on one,
// something else on the next, and nothing findable on a managed service that
// runs it outside the cluster.
//
// The answers come from the operator's shared served.Cache rather than a
// question per reconcile. Discovery is a round trip against the API server's
// aggregated document, the driver resyncs on a timer, and the set of served API
// groups changes when somebody installs a CRD rather than continuously. The
// cache's window bounds how long a cluster that has just gained snapshot
// support waits to be told.

package driver

import (
	"context"
	"errors"

	"github.com/simplyblock/atlas/kube/served"

	groupsnapshotapi "github.com/simplyblock/simplyblock-operator/internal/groupsnapshot"
)

// errNoServedCache is returned by a DiscoveredSnapshotAPI without a cache. The
// zero value refuses rather than reporting a cluster with no snapshot support,
// which would be indistinguishable from an answer.
var errNoServedCache = errors.New("no served-API cache is configured")

// DiscoveredSnapshotAPI answers [SnapshotAPI] from the API server's discovery
// document, through the operator's shared served.Cache.
type DiscoveredSnapshotAPI struct {
	// Served is the cache the questions go to.
	Served *served.Cache
}

// GroupSnapshotAPIVersion reports the newest version of
// groupsnapshot.storage.k8s.io at which the cluster serves every group
// snapshot resource, or the empty string when there is none. A version serving
// only some of them, such as a class CRD left behind by an earlier release, is
// passed over, as the image list's snapshot entries pass it over. Every error
// other than a version that is not served is returned.
func (d *DiscoveredSnapshotAPI) GroupSnapshotAPIVersion(ctx context.Context) (string, error) {
	if d.Served == nil {
		return "", errNoServedCache
	}
	return d.Served.NewestVersionServing(ctx, groupsnapshotapi.Group, groupsnapshotapi.Resources,
		groupsnapshotapi.Versions...)
}

// SnapshotAPIServed reports whether the cluster serves
// snapshot.storage.k8s.io/v1.
//
// A group that is not served comes back as a NotFound rather than as an empty
// list, and that is the ordinary answer here rather than a failure: it is what
// a cluster without the snapshot CRDs says. Every other error is returned, so a
// reconcile refuses rather than deciding from an API server it could not reach.
func (d *DiscoveredSnapshotAPI) SnapshotAPIServed(ctx context.Context) (bool, error) {
	if d.Served == nil {
		return false, errNoServedCache
	}
	return d.Served.GroupVersionServed(ctx, snapshotGroupVersion)
}
