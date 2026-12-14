// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Connecting to the cluster, and the scheme the tool reads it through. The
// scheme carries both API versions, the retired kinds, and the core kinds,
// because the migration reads objects at v1alpha1, writes them at v1alpha2,
// retires the kinds the operator no longer serves, and reparents core objects
// that belong to neither.

package main

import (
	"fmt"

	snapshotv1 "github.com/kubernetes-csi/external-snapshotter/client/v8/apis/volumesnapshot/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/retired"
)

// newScheme builds the scheme the tool reads and writes through.
//
// CustomResourceDefinition is in it because the upgrade applies CRDs, waits for
// them to be established, and later switches their storage version, and none of
// that is reachable through the typed clients for the group being upgraded.
//
// The snapshot API is in it because §16.4 normalizes the handles a
// VolumeSnapshotContent carries as well as a PersistentVolume's. Registering a
// kind the cluster may not serve costs nothing and is what makes the absence
// legible: a kind that is registered and not served is reported and skipped,
// where one the scheme does not know fails the whole discovery. The retired kinds
// are in it for the same reason: the operator no longer serves them, and the
// upgrade still copies, absorbs, or refuses what is left of them.
func newScheme() *runtime.Scheme {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(snapshotv1.AddToScheme(scheme))
	utilruntime.Must(simplyblockv1alpha1.AddToScheme(scheme))
	utilruntime.Must(simplyblockv1alpha2.AddToScheme(scheme))
	utilruntime.Must(retired.AddToScheme(scheme))
	return scheme
}

// newClient connects to the cluster the flags name.
//
// It is a direct client rather than a cached one. A cache would serve a
// migration reads that are a reconcile behind the writes it just made, and the
// verification after every step is the one thing that must not be stale.
func newClient(global *globalOptions) (client.Client, error) {
	config, err := restConfig(global)
	if err != nil {
		return nil, err
	}
	c, err := client.New(config, client.Options{Scheme: newScheme()})
	if err != nil {
		return nil, fmt.Errorf("connecting to the cluster: %w", err)
	}
	return c, nil
}

// restConfig resolves the connection from the flags, then the default
// kubeconfig loading rules, and falls back to the in-cluster configuration when
// those find nothing.
//
// The fallback is clientcmd's rather than this function's: a deferred loading
// client config tries the in-cluster configuration when the merged kubeconfig
// is empty or is the default, which is what makes the binary work as a Job
// with no kubeconfig mounted.
func restConfig(global *globalOptions) (*rest.Config, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if global.Kubeconfig != "" {
		rules.ExplicitPath = global.Kubeconfig
	}

	overrides := &clientcmd.ConfigOverrides{}
	if global.Context != "" {
		overrides.CurrentContext = global.Context
	}

	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides).ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("no cluster to connect to: %w", err)
	}
	return config, nil
}
