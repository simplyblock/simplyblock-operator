// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The OLM bundle's upgrade range against the release modules. The Makefile
// writes olm.skipRange into the bundle, and OLM offers the bundle as the update
// of every installed release in that range. The range is only right while its
// lower bound is the oldest release the release upgrade accepts.

package registry

import (
	"os"
	"regexp"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade/releases"
)

// makefile is the operator's Makefile, relative to this package.
const makefile = "../../../../Makefile"

func TestTheBundleSkipRangeStartsAtTheOldestReleaseTheUpgradeAccepts(t *testing.T) {
	raw, err := os.ReadFile(makefile)
	if err != nil {
		t.Fatalf("reading %s: %v", makefile, err)
	}
	match := regexp.MustCompile(`(?m)^OLM_SKIP_RANGE_FROM\s*\?=\s*(\S+)\s*$`).FindSubmatch(raw)
	if match == nil {
		t.Fatalf("%s sets no OLM_SKIP_RANGE_FROM, so the bundle carries no olm.skipRange "+
			"and OLM offers it to no installed release", makefile)
	}
	from, err := releases.ParseVersion(string(match[1]))
	if err != nil {
		t.Fatalf("OLM_SKIP_RANGE_FROM: %v", err)
	}

	var newest releases.Module
	for _, m := range Modules(releases.Options{}) {
		if newest.Release == nil || m.Release.GreaterThan(newest.Release) {
			newest = m
		}
	}
	if newest.MinimumSource == nil {
		t.Fatalf("module %s declares no MinimumSource to compare the range with", newest.Release)
	}
	if !from.Equal(newest.MinimumSource) {
		t.Errorf("OLM_SKIP_RANGE_FROM is %s, want %s, the MinimumSource of module %s: "+
			"OLM would offer the bundle to releases the upgrade refuses, or withhold it from ones it accepts",
			from, newest.MinimumSource, newest.Release)
	}
}
