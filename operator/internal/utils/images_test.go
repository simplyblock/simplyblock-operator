// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Which names the control plane reports are the image that was asked for.

package utils

import "testing"

func TestSameImage(t *testing.T) {
	const asked = "simplyblock/ultra:26.5.0"
	for _, tc := range []struct {
		name            string
		asked, reported string
		want            bool
	}{
		{"the same name", asked, asked, true},
		{"behind a registry prefix", asked, "registry.example.com/proxy/" + asked, true},
		{"another tag behind the prefix", asked, "registry.example.com/simplyblock/ultra:26.4.0", false},
		{"a longer repository name", asked, "not-" + asked, false},
		{"asked with a prefix the report lacks", "registry.example.com/" + asked, asked, false},
		{"nothing reported", asked, "", false},
		{"nothing asked for", "", asked, false},
		{"nothing asked for, a name ending in a slash", "", "registry.example.com/", false},
		{"neither", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SameImage(tc.asked, tc.reported); got != tc.want {
				t.Errorf("SameImage(%q, %q) = %t, want %t", tc.asked, tc.reported, got, tc.want)
			}
		})
	}
}
