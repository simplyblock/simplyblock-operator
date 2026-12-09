// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Finding the ControlPlane of a namespace without knowing its name. The
// reconcilers, the resolvers, and the upgrade tool all read it, so the lookup
// and the ordering that picks one of several live here once.

package utils

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// FindControlPlane returns the ControlPlane in namespace, whatever its name.
// With several, it returns the oldest, the one ControlPlaneOlder ranks first.
// With none, the error is a NotFound, so apierrors.IsNotFound answers it.
func FindControlPlane(
	ctx context.Context, reader client.Reader, namespace string,
) (*simplyblockv1alpha2.ControlPlane, error) {
	var list simplyblockv1alpha2.ControlPlaneList
	if err := reader.List(ctx, &list, client.InNamespace(namespace)); err != nil {
		return nil, fmt.Errorf("list the ControlPlanes in %s: %w", namespace, err)
	}
	var oldest *simplyblockv1alpha2.ControlPlane
	for i := range list.Items {
		if oldest == nil || ControlPlaneOlder(&list.Items[i], oldest) {
			oldest = &list.Items[i]
		}
	}
	if oldest == nil {
		err := apierrors.NewNotFound(
			schema.GroupResource{Group: simplyblockv1alpha2.GroupVersion.Group, Resource: "controlplanes"}, "")
		err.ErrStatus.Message = fmt.Sprintf("no ControlPlane in namespace %s", namespace)
		return nil, err
	}
	return oldest, nil
}

// ControlPlaneOlder orders two ControlPlanes by creation time, then by namespace
// and name. The tie-break matters because a creation timestamp has one-second
// resolution, so two objects applied together compare equal on it.
func ControlPlaneOlder(a, b *simplyblockv1alpha2.ControlPlane) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	if a.Namespace != b.Namespace {
		return a.Namespace < b.Namespace
	}
	return a.Name < b.Name
}
