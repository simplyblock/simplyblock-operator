// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TaskSpec defines the desired state of Task
type TaskSpec struct {
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Cluster Name"
	// ClusterName is the target storage cluster name.
	ClusterName string `json:"clusterName"`
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Task ID"
	// TaskID filters results to a specific backend task when set.
	TaskID string `json:"taskID,omitempty"`
}

// TaskStatus defines the observed state of Task.
type TaskStatus struct {
	// +operator-sdk:csv:customresourcedefinitions:type=status,displayName="Tasks"
	// Tasks is the currently reported task list for the query scope.
	Tasks []TaskEntry `json:"tasks,omitempty"`
}

type TaskEntry struct {
	// UUID is the backend task UUID.
	UUID string `json:"uuid,omitempty"`
	// TaskType is the backend task function/type name.
	TaskType string `json:"taskType,omitempty"`
	// TaskStatus is the backend lifecycle status for the task.
	TaskStatus string `json:"taskStatus,omitempty"`
	// TaskResult is the backend result payload/message.
	TaskResult string `json:"taskResult,omitempty"`
	// Canceled indicates whether the task was canceled.
	Canceled bool `json:"canceled,omitempty"`
	// Retried is the number of retry attempts made for the task.
	Retried *int32 `json:"retried,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +operator-sdk:csv:customresourcedefinitions:displayName="Task"

// Task is the Schema for the tasks API
type Task struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of Task
	// +required
	Spec TaskSpec `json:"spec"`

	// status defines the observed state of Task
	// +optional
	Status TaskStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// TaskList contains a list of Task
type TaskList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Task `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Task{}, &TaskList{})
}
