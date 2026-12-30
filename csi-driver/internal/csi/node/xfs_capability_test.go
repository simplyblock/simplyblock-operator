// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The label a node's kernel earns it, and the operator's override of it.

package node

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/simplyblock/atlas/kube"
	"github.com/simplyblock/atlas/xfs"
)

func TestAdvertiseXFSLargeBlockCapability(t *testing.T) {
	const label = kube.LabelXFSLargeBlockCapable
	for name, tt := range map[string]struct {
		kernel      xfs.Kernel
		err         error
		labels      map[string]string
		want        string
		wantManaged bool
	}{
		"6.12": {
			kernel: xfs.Kernel{Major: 6, Minor: 12, PageBytes: 4096, HugePages: true},
			want:   vdoCapableTrue, wantManaged: true,
		},
		"5.14": {
			kernel: xfs.Kernel{Major: 5, Minor: 14, PageBytes: 4096, HugePages: true},
			want:   vdoCapableFalse, wantManaged: true,
		},
		"5.14 with 64K pages": {
			kernel: xfs.Kernel{Major: 5, Minor: 14, PageBytes: 65536, HugePages: true},
			want:   vdoCapableTrue, wantManaged: true,
		},
		"unreadable release": {err: errors.New("no such file"), want: vdoCapableFalse, wantManaged: true},
		"turned off by hand": {
			kernel: xfs.Kernel{Major: 6, Minor: 12, PageBytes: 4096, HugePages: true},
			labels: map[string]string{label: vdoCapableFalse}, want: vdoCapableFalse,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			client := kfake.NewSimpleClientset(testNode(tt.labels, nil))
			probe := func() (xfs.Kernel, error) { return tt.kernel, tt.err }
			if err := advertiseXFSLargeBlockCapability(ctx, client, "node-a", probe); err != nil {
				t.Fatalf("advertise: %v", err)
			}
			node, err := client.CoreV1().Nodes().Get(ctx, "node-a", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_, managed := node.Annotations[kube.AnnoXFSLargeBlockCapableManagedBy]
			if node.Labels[label] != tt.want || managed != tt.wantManaged {
				t.Errorf("label = %q, managed = %t, want %q, %t", node.Labels[label], managed, tt.want, tt.wantManaged)
			}
		})
	}
}
