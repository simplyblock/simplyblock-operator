// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package cluster

// The site's storage host, for a cluster that runs the CSI driver only. It is
// read from the aggregate CSI Secret, which this package owns.

import (
	"context"
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StorageHostEntry is the entry of the site's storage host in the aggregate
// CSI Secret in namespace: the Local entry a SimplyblockDriver wrote for
// spec.remoteClusters. False when there is none, as on a cluster that runs its
// own StorageCluster, or when the Secret cannot be read.
func StorageHostEntry(ctx context.Context, reader client.Reader, namespace string) (CSIClusterEntry, bool) {
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: csiCredentialsSecret}, &secret); err != nil {
		return CSIClusterEntry{}, false
	}
	var creds CSICredentials
	if err := json.Unmarshal(secret.Data["secret.json"], &creds); err != nil {
		return CSIClusterEntry{}, false
	}
	for _, e := range creds.Clusters {
		if e.Local && e.Remote && e.ClusterEndpoint != "" {
			return e, true
		}
	}
	return CSIClusterEntry{}, false
}
