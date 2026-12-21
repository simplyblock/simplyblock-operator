// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package utils

import "testing"

func TestFailureDomainIsTheUnit(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		chunks, parity, tolerance, domains int
		want                               bool
	}{
		{"1+1 on three domains spares one", 2, 1, 1, 3, true},
		{"1+1 on two domains spares none", 2, 1, 1, 2, false},
		{"2+1 on three domains spares none", 3, 1, 1, 3, false},
		{"2+1 on four domains spares one", 3, 1, 1, 4, true},
		{"2+2 at a tolerance of two on four domains", 4, 2, 2, 4, false},
		{"2+2 at a tolerance of two on five domains", 4, 2, 2, 5, true},
		{"2+2 at a tolerance of one on four domains", 4, 2, 1, 4, true},
		{"4+2 at a tolerance of one on five domains holds two chunks in one", 6, 2, 1, 5, false},
		{"no parity affords nothing down", 2, 0, 1, 5, false},
		{"a layout that is not known", 0, 0, 1, 5, false},
		{"a tolerance that is not known", 2, 1, 0, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FailureDomainIsTheUnit(tc.chunks, tc.parity, tc.tolerance, tc.domains); got != tc.want {
				t.Errorf("FailureDomainIsTheUnit(%d, %d, %d, %d) = %v, want %v",
					tc.chunks, tc.parity, tc.tolerance, tc.domains, got, tc.want)
			}
		})
	}
}
