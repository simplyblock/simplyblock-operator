// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package sitecp builds the client of this site's control plane for a caller
// that resolves the endpoint and the credential on every call, so a changed
// endpoint or a rotated token reaches the next call without a restart. A
// cluster with no ControlPlane of its own, which runs the CSI driver only,
// reaches its storage host's instead. The Fence action of a
// VolumeGroupReplicationOps is its caller.
package sitecp

import (
	"context"
	"fmt"
	"net/http"

	atlaskube "github.com/simplyblock/atlas/kube"

	"github.com/simplyblock/atlas/controlplane"
)

// Resolver reaches the control plane the ControlPlane object names, with the
// credential it names.
type Resolver struct {
	// Endpoint resolves the control plane's base URL.
	Endpoint func(context.Context) string
	// Credential resolves a managed control plane's credential, false when the
	// control plane is this cluster's own.
	Credential func(context.Context) (string, bool)
	// Transport carries the operator's TLS to the control plane. Nil is the
	// default transport.
	Transport http.RoundTripper
	// StorageHost resolves the site's storage host, for a cluster that runs
	// the CSI driver only and has no ControlPlane of its own. Nil, or false,
	// is no storage host.
	StorageHost func(context.Context) (Host, bool)
}

// Host is the control plane of a site's storage host, as the cluster's Local
// remote cluster names it.
type Host struct {
	// Endpoint is the base URL of its management API.
	Endpoint string
	// Secret is the cluster secret it accepts.
	Secret string
	// CABundle is the PEM bundle its certificate is verified against. Empty
	// is the resolver's Transport.
	CABundle string
}

// Client builds the atlas client for one call. A local control plane trusts
// this operator's ServiceAccount token. A managed one, on another cluster,
// cannot verify it and takes the credential the ControlPlane names.
func (r *Resolver) Client(ctx context.Context) (*controlplane.Client, error) {
	endpoint := r.Endpoint(ctx)
	if endpoint == "" {
		if r.StorageHost != nil {
			if h, ok := r.StorageHost(ctx); ok && h.Endpoint != "" {
				return r.hostClient(h)
			}
		}
		return nil, fmt.Errorf("the control plane's endpoint is not known yet")
	}
	token, managed := r.Credential(ctx)
	if !managed {
		var err error
		if token, err = atlaskube.ServiceAccountToken(); err != nil {
			return nil, fmt.Errorf("the service-account token: %w", err)
		}
	}
	return controlplane.New(controlplane.Config{Endpoint: endpoint, Token: token, Transport: r.Transport})
}

// hostClient builds the client of a storage host's control plane.
func (r *Resolver) hostClient(h Host) (*controlplane.Client, error) {
	transport := r.Transport
	if h.CABundle != "" {
		var err error
		if transport, err = controlplane.CATransport([]byte(h.CABundle)); err != nil {
			return nil, fmt.Errorf("the storage host's CA bundle: %w", err)
		}
	}
	return controlplane.New(controlplane.Config{Endpoint: h.Endpoint, Token: h.Secret, Transport: transport})
}
