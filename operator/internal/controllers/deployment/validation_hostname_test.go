// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What validation says about workers whose storage node APIs would be published
// under one name.

package deployment

import (
	"slices"
	"testing"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func documentOf(groups ...[]string) *simplyblockv1alpha2.ClusterDeploymentConfig {
	doc := &simplyblockv1alpha2.ClusterDeploymentConfig{}
	set := simplyblockv1alpha2.NodeSet{Name: "discovered"}
	for _, workers := range groups {
		set.Groups = append(set.Groups, simplyblockv1alpha2.NodeGroup{Workers: workers})
	}
	doc.Spec.NodeSets = []simplyblockv1alpha2.NodeSet{set}
	return doc
}

// vm12 of two DNS domains, in two groups: one published name, two agents.
func TestWorkersOfTwoDomainsWithOneFirstLabelAreReported(t *testing.T) {
	doc := documentOf(
		[]string{"vm12.simplyblock2.localdomain", "vm13.simplyblock2.localdomain"},
		[]string{"vm12.simplyblock3.localdomain", "vm14.simplyblock3.localdomain"})
	want := []string{"vm12.simplyblock2.localdomain and vm12.simplyblock3.localdomain"}
	if found := workersSharingAHostname(doc); !slices.Equal(found, want) {
		t.Errorf("the workers sharing a hostname are %v, want %v", found, want)
	}
}

func TestWorkersWithDifferentFirstLabelsAreNotReported(t *testing.T) {
	doc := documentOf([]string{"vm12.a", "vm13.a"}, []string{"vm92.b", "worker-1"})
	if found := workersSharingAHostname(doc); len(found) > 0 {
		t.Errorf("workers with names of their own are reported: %v", found)
	}
}

// The same worker in two groups is duplicateWorkers' finding, not this one.
func TestAWorkerListedTwiceDoesNotShareAHostnameWithItself(t *testing.T) {
	doc := documentOf([]string{"vm12.a"}, []string{"vm12.a"})
	if found := workersSharingAHostname(doc); len(found) > 0 {
		t.Errorf("a worker listed twice is reported as two workers: %v", found)
	}
}
