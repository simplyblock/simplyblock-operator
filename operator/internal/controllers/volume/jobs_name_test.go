// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package volume

import (
	"regexp"
	"strings"
	"testing"
)

// A PersistentVolumeOps re-created under a name a failed one used must not find
// the failed one's Jobs: the Job name carries the operation's UID, so a leftover
// Job of another instance is never taken for this one's check.
func TestJobNameIsPerOperationInstance(t *testing.T) {
	node := "gke-sbcilium-default-pool-fe3ab31a-1svz"
	first := jobName(modeValidate, "mig-gke2", "f999cfea-7007-4a30-9dd0-f47ed155d00d", node)
	second := jobName(modeValidate, "mig-gke2", "bfd347fa-82a2-489f-ac45-ff736df0a177", node)
	if first == second {
		t.Fatalf("two instances of operation mig-gke2 on %s share the Job name %s", node, first)
	}
	if again := jobName(modeValidate, "mig-gke2", "f999cfea-7007-4a30-9dd0-f47ed155d00d", node); again != first {
		t.Fatalf("the name is not stable for one instance: %s then %s", first, again)
	}
	if !strings.HasPrefix(first, "pvops-validate-") {
		t.Fatalf("validate Job name %s lacks its prefix", first)
	}
	if release := jobName(modeRelease, "mig-gke2", "f999cfea-7007-4a30-9dd0-f47ed155d00d", node); !strings.HasPrefix(release, "pvops-release-") || release == first {
		t.Fatalf("release Job name %s must differ from the validate name by its prefix", release)
	}
}

// Job names are DNS labels: a long operation name on a long node name still fits.
func TestJobNameFitsALabel(t *testing.T) {
	name := jobName(modeValidate,
		"persistentvolumeops-for-pvc-0123456789abcdef0123456789abcdef",
		"f999cfea-7007-4a30-9dd0-f47ed155d00d",
		"ip-10-10-100-123.us-east-2.compute.internal")
	if len(name) > 63 {
		t.Fatalf("Job name %q is %d characters, over the 63 of a label", name, len(name))
	}
	if strings.Contains(name, "--") || strings.HasSuffix(name, "-") {
		t.Fatalf("Job name %q is not a clean label", name)
	}
}

// Job names are Kubernetes object names, so a node name that is long, upper-case or
// dotted must still produce a valid DNS-1123 label — and two different nodes must
// never collide, or the second node's validation would silently reuse the first's Job.
func TestNodeSuffix(t *testing.T) {
	label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	cases := []string{
		"worker-1",
		"vm04.simplyblock4.localdomain",
		"WORKER-UPPER.example.com",
		"ip-10-0-1-23.eu-central-1.compute.internal",
		strings.Repeat("very-long-node-name", 10),
		"node_with_underscores",
		"1.2.3.4",
		"",
	}
	seen := map[string]string{}
	for _, node := range cases {
		t.Run(node, func(t *testing.T) {
			suffix := nodeSuffix(node)
			if !label.MatchString(suffix) {
				t.Errorf("nodeSuffix(%q) = %q, which is not a valid DNS-1123 label", node, suffix)
			}
			full := jobName(modeValidate, "mig-gke2", "f999cfea-7007-4a30-9dd0-f47ed155d00d", node)
			if len(full) > 63 {
				t.Errorf("job name %q is %d chars, over the 63-char label limit", full, len(full))
			}
			if other, dup := seen[suffix]; dup {
				t.Errorf("nodeSuffix(%q) collides with nodeSuffix(%q) = %q", node, other, suffix)
			}
			seen[suffix] = node
		})
	}

	// Same node, same suffix: the Job is recreated under the same name across
	// reconciles rather than piling up duplicates.
	if a, b := nodeSuffix("worker-1"), nodeSuffix("worker-1"); a != b {
		t.Errorf("nodeSuffix is not deterministic: %q vs %q", a, b)
	}
	// Hosts that share a short name but differ in domain must not collide.
	if a, b := nodeSuffix("vm04.dc1.example.com"), nodeSuffix("vm04.dc2.example.com"); a == b {
		t.Errorf("nodeSuffix collides for different FQDNs with the same host part: %q", a)
	}
}
