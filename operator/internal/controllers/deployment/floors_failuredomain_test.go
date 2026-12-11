// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The failure-domain floor holds only a cluster that places by failure domain.
// A group's failureDomain reaches the control plane only for a cluster created
// with enableFailureDomains (storagenode_controller.go sends it nowhere else),
// so with the mode off the declared domains decide nothing about where a
// stripe's chunks go, and a floor on their count protects nothing. These cases
// sit beside floors_stripe_test.go, which holds the device floors.

package deployment

import (
	"slices"
	"testing"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// reasonsOf is the reasons of a document's findings, for cases asserting which
// check answered.
func reasonsOf(findings []finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.reason)
	}
	return out
}

// Regression: 2026-12-11-failure-domain-floor-without-the-mode: #887's
// failure-domain floor counted the domains a document's groups declare whether
// or not the cluster places by them. The GCP e2e labels its workers
// multi-cluster-a and multi-cluster-b to split them into two clusters.
// Discovery reads the zones, leaves enableFailureDomains off because two
// domains are too few for 2+1, and the e2e narrows the draft to cluster A's
// three workers. Approval was refused for 1+1 in one domain (e2e run
// 48783413881), on a cluster the control plane never tells about domains.
func TestTheFailureDomainFloorHoldsOnlyAClusterInFailureDomainMode(t *testing.T) {
	stripe := func(d, p int32) *simplyblockv1alpha2.StripeSpec {
		return &simplyblockv1alpha2.StripeSpec{DataChunks: ptr.To(d), ParityChunks: ptr.To(p)}
	}

	for _, tc := range []struct {
		name    string
		stripe  *simplyblockv1alpha2.StripeSpec
		workers int
		domains []string
		mode    *bool // enableFailureDomains
		want    string
		notWant string
	}{
		{name: "the e2e's cluster A: 1+1 in one zone, the mode unset", stripe: stripe(1, 1), workers: 3,
			domains: []string{"multi-cluster-a"}, notWant: StripeBelowMinimumFailureDomains},
		{name: "1+1 in one zone, the mode off", stripe: stripe(1, 1), workers: 3,
			domains: []string{"rack-a"}, mode: ptr.To(false), notWant: StripeBelowMinimumFailureDomains},
		{name: "2+1 across two zones, the mode unset", stripe: stripe(2, 1), workers: 4,
			domains: []string{"rack-a", "rack-b"}, notWant: StripeBelowMinimumFailureDomains},
		{
			// The mode on is still checked, by the control plane's own rule.
			name: "1+1 in one zone, the mode on", stripe: stripe(1, 1), workers: 3,
			domains: []string{"rack-a"}, mode: ptr.To(true), want: FailureDomainLayout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names := workerNames(tc.workers)
			config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
				c.Spec.Approved = false
				c.Spec.Cluster.Stripe = tc.stripe
				c.Spec.Cluster.EnableFailureDomains = tc.mode
				c.Spec.NodeSets[0].Groups = groupsOf(names, 1, tc.domains)
			})
			reasons := reasonsOf(findingsOf(t, config, workers(names...)...))
			if tc.notWant != "" && slices.Contains(reasons, tc.notWant) {
				t.Errorf("findings = %v, want no %s", reasons, tc.notWant)
			}
			if tc.want != "" && !slices.Contains(reasons, tc.want) {
				t.Errorf("findings = %v, want %s", reasons, tc.want)
			}
		})
	}
}

// Regression: 2026-12-11-failure-domain-floor-without-the-mode: a growth
// document is held to the floor only when the cluster it grows places by
// failure domain, and then with the domains its nodes already have.
func TestAGrowthDocumentIsHeldToTheDomainFloorOnlyInFailureDomainMode(t *testing.T) {
	twoOne := &simplyblockv1alpha2.StripeSpec{DataChunks: ptr.To(int32(2)), ParityChunks: ptr.To(int32(1))}
	existing := func(name, worker, domain string) *simplyblockv1alpha2.StorageNode {
		node := aNode(name, worker).(*simplyblockv1alpha2.StorageNode)
		node.Spec.Config.FailureDomain = domain
		node.Spec.Config.DeviceNames = []string{"0000:5e:00.0"}
		return node
	}
	growth := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = false
		c.Spec.ClusterRef = theCluster
		c.Spec.Cluster = nil
		c.Spec.NodeSets[0].Groups = groupsOf([]string{"worker-3", "worker-4"}, 1, []string{"rack-a"})
	})

	for _, tc := range []struct {
		name string
		mode *bool
		want bool
	}{
		{name: "the mode on", mode: ptr.To(true), want: true},
		{name: "the mode off", mode: ptr.To(false)},
		{name: "the mode unset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cluster := aCluster(func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.Stripe = twoOne
				c.Spec.EnableFailureDomains = tc.mode
			})
			objects := append(workers("worker-1", "worker-2", "worker-3", "worker-4"), cluster,
				existing("node-1", "worker-1", "rack-a"), existing("node-2", "worker-2", "rack-b"))
			got := slices.Contains(reasonsOf(findingsOf(t, growth.DeepCopy(), objects...)),
				StripeBelowMinimumFailureDomains)
			if got != tc.want {
				t.Errorf("%s reported = %v, want %v", StripeBelowMinimumFailureDomains, got, tc.want)
			}
		})
	}
}
