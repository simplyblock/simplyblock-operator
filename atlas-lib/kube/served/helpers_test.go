// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A discovery client that counts its calls and can be made to fail, for the
// cache tests.

package served

import (
	"sync"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakediscovery "k8s.io/client-go/discovery/fake"
)

type countingDiscovery struct {
	*fakediscovery.FakeDiscovery
	mu    sync.Mutex
	calls int
	err   error
}

func (d *countingDiscovery) answer() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls++
	return d.err
}

func (d *countingDiscovery) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.calls
}

func (d *countingDiscovery) ServerGroups() (*metav1.APIGroupList, error) {
	if err := d.answer(); err != nil {
		return nil, err
	}
	return d.FakeDiscovery.ServerGroups()
}

func (d *countingDiscovery) ServerResourcesForGroupVersion(gv string) (*metav1.APIResourceList, error) {
	if err := d.answer(); err != nil {
		return nil, err
	}
	return d.FakeDiscovery.ServerResourcesForGroupVersion(gv)
}
