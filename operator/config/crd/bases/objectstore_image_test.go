// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// An ObjectStore names no gateway image unless it overrides the image list's
// default, so the CRD admits one without spec.image (design-image-list.md
// §4.2, test plan I-52).

package bases

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// The object is unstructured, so spec.image is absent rather than the empty
// string the typed object would serialize.
func TestAnObjectStoreWithoutAnImageIsAdmitted(t *testing.T) { // I-52 (admission)
	store := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": simplyblockv1alpha2.GroupVersion.String(),
		"kind":       "ObjectStore",
		"metadata":   map[string]any{"namespace": "default", "name": "store-without-image"},
		"spec": map[string]any{
			"port":    int64(8000),
			"buckets": map[string]any{"storageClassName": "simplyblock-pnfs", "capacityBytes": int64(1 << 30)},
		},
	}}
	if err := ruleServer(t).Create(t.Context(), store); err != nil {
		t.Fatalf("an ObjectStore without spec.image was refused: %v", err)
	}
}
