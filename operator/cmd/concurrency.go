// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The manager-wide reconcile concurrency: the --max-concurrent-reconciles flag
// and the config.Controller default it becomes. Lives in cmd because it is
// manager wiring, applied to every controller that does not set its own value.

package main

import (
	"flag"
	"fmt"

	"sigs.k8s.io/controller-runtime/pkg/config"
)

// defaultMaxConcurrentReconciles is how many objects of one kind reconcile at
// once when neither the flag nor the controller says otherwise.
//
// controller-runtime's own default is one, so a single object waiting on a slow
// control-plane call (up to the 30s HTTP timeout per call) held up every other
// object of its kind. Four lets a fleet of StorageNodes or StoragePools make
// progress past one slow object without multiplying the load on the control
// plane by much. A controller that depends on running one reconcile at a time
// pins MaxConcurrentReconciles to 1 in its own options, which wins over this.
const defaultMaxConcurrentReconciles = 4

// bindConcurrencyFlag registers --max-concurrent-reconciles on fs.
func bindConcurrencyFlag(fs *flag.FlagSet) *int {
	return fs.Int("max-concurrent-reconciles", defaultMaxConcurrentReconciles,
		"How many objects of one kind each controller reconciles at once, for every controller "+
			"that does not set its own value. Controllers that must run one reconcile at a time "+
			"keep one worker regardless.")
}

// controllerDefaults is the config.Controller the manager hands every
// controller. A value below one is refused rather than left to
// controller-runtime, which would silently fall back to one worker.
func controllerDefaults(maxConcurrentReconciles int) (config.Controller, error) {
	if maxConcurrentReconciles < 1 {
		return config.Controller{}, fmt.Errorf(
			"--max-concurrent-reconciles must be at least 1, got %d", maxConcurrentReconciles)
	}
	return config.Controller{MaxConcurrentReconciles: maxConcurrentReconciles}, nil
}
