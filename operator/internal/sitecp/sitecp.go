// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Package sitecp builds the client of this site's control plane for a caller
// that resolves the endpoint and the credential on every call, so a changed
// endpoint or a rotated token reaches the next call without a restart. The
// Fence action of a VolumeGroupReplicationOps is its caller.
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
}

// Client builds the atlas client for one call. A local control plane trusts
// this operator's ServiceAccount token. A managed one, on another cluster,
// cannot verify it and takes the credential the ControlPlane names.
func (r *Resolver) Client(ctx context.Context) (*controlplane.Client, error) {
	endpoint := r.Endpoint(ctx)
	if endpoint == "" {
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
