// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Task Controller", func() {
	It("should ignore not-found resources and return no requeue", func() {
		controllerReconciler := &TaskReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
		}
		expectIgnoreNotFoundNoRequeue(controllerReconciler, "missing-task")
	})
})
