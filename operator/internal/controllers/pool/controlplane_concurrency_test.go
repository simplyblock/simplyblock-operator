// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Concurrent reconciles of different objects share the reconciler's
// control-plane client, which is rebuilt when the published endpoint changes.
// The operator runs several workers per controller (--max-concurrent-reconciles),
// so this test drives the rebuild from many goroutines at once. Under -race, the
// detector checks the lock.

package pool

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// endpointKey carries, per call, the endpoint the test's resolver answers.
type endpointKey struct{}

func TestTheControlPlaneClientIsSafeAcrossConcurrentReconciles(t *testing.T) {
	resolve := func(ctx context.Context) string {
		endpoint, _ := ctx.Value(endpointKey{}).(string)
		return endpoint
	}
	r := &StoragePoolReconciler{EndpointResolver: resolve}

	var wg sync.WaitGroup
	for i := range 64 {
		endpoint := fmt.Sprintf("https://control-plane-%d.example:8080", i%3)
		wg.Go(func() {
			ctx := context.WithValue(context.Background(), endpointKey{}, endpoint)
			if got := r.apiClient(ctx).BaseURL; got != endpoint {
				t.Errorf("a call resolved to %s went to %s", endpoint, got)
			}
		})
	}
	wg.Wait()
}
