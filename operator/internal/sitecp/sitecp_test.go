// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package sitecp

// The resolver reaches the control plane the ControlPlane object names, with
// the credential it names, read on every call.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/simplyblock/atlas/lvol"
)

const handle = lvol.VolumeHandle("11111111-1111-1111-1111-111111111111:22222222-2222-2222-2222-222222222222:33333333-3333-3333-3333-333333333333")

func TestTheClientUsesTheControlPlanesEndpointAndCredential(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := &Resolver{
		Endpoint:   func(context.Context) string { return srv.URL },
		Credential: func(context.Context) (string, bool) { return "admin-token", true },
	}
	c, err := r.Client(context.Background())
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	_, _ = c.Volume(context.Background(), handle)
	if auth != "Bearer admin-token" {
		t.Errorf("Authorization = %q, want the ControlPlane's credential", auth)
	}
}

func TestTheClientRefusesWithoutAnEndpoint(t *testing.T) {
	r := &Resolver{
		Endpoint:   func(context.Context) string { return "" },
		Credential: func(context.Context) (string, bool) { return "", false },
	}
	if _, err := r.Client(context.Background()); err == nil {
		t.Error("a resolver with no control-plane endpoint built a client")
	}
}

// A cluster that runs the CSI driver only has no ControlPlane: its control
// plane is its storage host's, which it reaches with the cluster secret of
// its Local remote cluster (realbed run 20261219-0011, a guest's fence).
func TestTheClientFallsBackToTheStorageHost(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := &Resolver{
		Endpoint:   func(context.Context) string { return "" },
		Credential: func(context.Context) (string, bool) { return "", false },
		StorageHost: func(context.Context) (Host, bool) {
			return Host{Endpoint: srv.URL, Secret: "cluster-secret"}, true
		},
	}
	c, err := r.Client(context.Background())
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	_, _ = c.Volume(context.Background(), handle)
	if auth != "Bearer cluster-secret" {
		t.Errorf("Authorization = %q, want the storage host's cluster secret", auth)
	}
}

// A ControlPlane, when there is one, wins over a storage host.
func TestTheControlPlaneWinsOverTheStorageHost(t *testing.T) {
	var hit string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := &Resolver{
		Endpoint:   func(context.Context) string { return srv.URL },
		Credential: func(context.Context) (string, bool) { return "admin-token", true },
		StorageHost: func(context.Context) (Host, bool) {
			return Host{Endpoint: "http://192.0.2.1:1", Secret: "cluster-secret"}, true
		},
	}
	c, err := r.Client(context.Background())
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	_, _ = c.Volume(context.Background(), handle)
	if hit != "Bearer admin-token" {
		t.Errorf("Authorization = %q, want the ControlPlane's credential", hit)
	}
}
