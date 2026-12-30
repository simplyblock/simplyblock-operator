// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// spec.discover.mode states what a discovery run drafts for, and the two rules
// on DiscoverSpec hold it against clusterRef when the run is created: Grow
// requires a cluster, and New refuses one. A run that states no mode is
// admitted as before, with or without a clusterRef.

package bases

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func discoverRun(spec simplyblockv1alpha2.DiscoverSpec) *simplyblockv1alpha2.OperatorOps {
	return &simplyblockv1alpha2.OperatorOps{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "discover-mode-", Namespace: "default"},
		Spec: simplyblockv1alpha2.OperatorOpsSpec{
			Action:   simplyblockv1alpha2.OperatorOpsActionDiscover,
			Discover: &spec,
		},
	}
}

func TestADiscoveryModeIsHeldAgainstItsClusterRef(t *testing.T) {
	const cluster = "cluster-a"
	cases := []struct {
		name   string
		spec   simplyblockv1alpha2.DiscoverSpec
		denied string
	}{
		{name: "no mode and no cluster", spec: simplyblockv1alpha2.DiscoverSpec{}},
		{name: "no mode and a cluster", spec: simplyblockv1alpha2.DiscoverSpec{ClusterRef: cluster}},
		{name: "New and no cluster", spec: simplyblockv1alpha2.DiscoverSpec{
			Mode: simplyblockv1alpha2.DiscoverModeNew,
		}},
		{name: "Grow and a cluster", spec: simplyblockv1alpha2.DiscoverSpec{
			Mode: simplyblockv1alpha2.DiscoverModeGrow, ClusterRef: cluster,
		}},
		{
			name:   "Grow and no cluster",
			spec:   simplyblockv1alpha2.DiscoverSpec{Mode: simplyblockv1alpha2.DiscoverModeGrow},
			denied: "mode Grow adds the workers to an existing cluster and requires clusterRef",
		},
		{
			name: "New and a cluster",
			spec: simplyblockv1alpha2.DiscoverSpec{
				Mode: simplyblockv1alpha2.DiscoverModeNew, ClusterRef: cluster,
			},
			denied: "mode New drafts a new cluster and cannot be combined with clusterRef",
		},
		{
			name:   "a mode the API does not know",
			spec:   simplyblockv1alpha2.DiscoverSpec{Mode: "Expand"},
			denied: "Unsupported value",
		},
	}
	c := ruleServer(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := c.Create(context.Background(), discoverRun(tc.spec))
			switch {
			case tc.denied == "" && err != nil:
				t.Fatalf("the run was refused: %v", err)
			case tc.denied != "" && err == nil:
				t.Fatalf("the run was admitted, want a refusal saying %q", tc.denied)
			case tc.denied != "" && !strings.Contains(err.Error(), tc.denied):
				t.Fatalf("the refusal is %q, and it does not say %q", err, tc.denied)
			}
		})
	}
}
