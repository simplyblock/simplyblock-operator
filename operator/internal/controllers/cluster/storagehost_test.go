// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package cluster

// StorageHostEntry finds, in the aggregate CSI Secret, the site's storage host:
// the Local entry a SimplyblockDriver wrote for spec.remoteClusters.

import (
	"context"
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func csiSecretWith(t *testing.T, entries ...CSIClusterEntry) *corev1.Secret {
	t.Helper()
	raw, err := json.Marshal(CSICredentials{Clusters: entries})
	if err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: csiCredentialsSecret, Namespace: "simplyblock"},
		Data:       map[string][]byte{"secret.json": raw},
	}
}

func storageHostClient(t *testing.T, secret *corev1.Secret) *fake.ClientBuilder {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	b := fake.NewClientBuilder().WithScheme(s)
	if secret != nil {
		b = b.WithObjects(secret)
	}
	return b
}

func TestStorageHostEntryIsTheLocalRemoteCluster(t *testing.T) {
	secret := csiSecretWith(t,
		CSIClusterEntry{ClusterID: "B", ClusterEndpoint: "http://b:15000", ClusterSecret: "sb", Peer: true, Remote: true},
		CSIClusterEntry{ClusterID: "A", ClusterEndpoint: "http://a:15000", ClusterSecret: "sa", Local: true, Remote: true},
	)
	c := storageHostClient(t, secret).Build()

	got, ok := StorageHostEntry(context.Background(), c, "simplyblock")
	if !ok || got.ClusterID != "A" || got.ClusterEndpoint != "http://a:15000" || got.ClusterSecret != "sa" {
		t.Fatalf("StorageHostEntry = %+v, %v; want cluster A", got, ok)
	}
}

func TestStorageHostEntryIgnoresAStorageClustersOwnEntry(t *testing.T) {
	// A cluster with its own StorageCluster is its own storage host.
	secret := csiSecretWith(t,
		CSIClusterEntry{ClusterID: "A", ClusterEndpoint: "http://cp:5000", ClusterSecret: "sa", Local: true},
	)
	c := storageHostClient(t, secret).Build()

	if got, ok := StorageHostEntry(context.Background(), c, "simplyblock"); ok {
		t.Fatalf("StorageHostEntry = %+v, want none", got)
	}
}

func TestStorageHostEntryWithoutTheSecret(t *testing.T) {
	c := storageHostClient(t, nil).Build()

	if got, ok := StorageHostEntry(context.Background(), c, "simplyblock"); ok {
		t.Fatalf("StorageHostEntry = %+v, want none", got)
	}
}
