// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A removed StorageNode keeps its object and holds nothing. These pin the one
// place that says so, and that no reader says it again in its own words.

package v1alpha2

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestOnlyARemovedNodeHoldsNoWorker(t *testing.T) {
	for _, phase := range []StorageNodePhase{
		"", StorageNodePhasePending, StorageNodePhaseProvisioning, StorageNodePhaseOnline,
		StorageNodePhaseDegraded, StorageNodePhaseOffline, StorageNodePhaseFailed,
		StorageNodePhaseRemoving,
	} {
		node := &StorageNode{Status: StorageNodeStatus{Phase: phase}}
		if !node.HoldsWorker() {
			t.Errorf("a node in phase %q holds no worker, want it to hold its worker", phase)
		}
	}
	removed := &StorageNode{Status: StorageNodeStatus{Phase: StorageNodePhaseRemoved, UUID: "node-uuid"}}
	if removed.HoldsWorker() {
		t.Error("a removed node holds its worker, want it to hold nothing")
	}
}

// An object converted from v1alpha1 has the control plane's status and no phase
// until its first sync.
//
// Regression: review of simplyblock-operator#1348. Only the phase was asked, and
// such a node counted as holding the worker it was removed from.
func TestANodeWithTheRemovedStatusAndNoPhaseHoldsNoWorker(t *testing.T) {
	node := &StorageNode{Status: StorageNodeStatus{Status: StorageNodeStatusRemoved, UUID: "node-uuid"}}
	if node.HoldsWorker() {
		t.Error("a node the control plane reports as removed holds its worker, want it to hold nothing")
	}
}

// A node being deleted still has its backend node on the worker.
func TestANodeBeingDeletedStillHoldsItsWorker(t *testing.T) {
	now := metav1.Now()
	node := &StorageNode{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &now},
		Status:     StorageNodeStatus{Phase: StorageNodePhaseOnline},
	}
	if !node.HoldsWorker() {
		t.Error("a node being deleted holds no worker, want it to hold its worker until it is gone")
	}
}

// removedCompared matches a StorageNode's phase, or the control plane's status
// stored beside it, compared with removed.
var removedCompared = regexp.MustCompile(
	`Status\.Phase\s*[!=]=\s*(\w+\.)?StorageNodePhaseRemoved|` +
		`Status\.Status\s*[!=]=\s*(\w+\.)?(Storage)?[Nn]odeStatusRemoved\b`)

// removedComparedOnPurpose lists the files that compare the phase themselves,
// with how often and why. Anything else asks HoldsWorker.
var removedComparedOnPurpose = map[string]int{
	// The method itself, which asks the phase and the status.
	"api/v1alpha2/storagenode_helpers.go": 2,
	// syncStatus keeps a removed object removed when its record is deleted.
	// That is about what the object is, not about what it holds.
	"internal/controllers/node/storagenode_controller.go": 1,
	// A document asks what became of the nodes it created: one that was removed
	// never comes online, so nothing waits for it.
	"internal/controllers/deployment/expansion.go": 3,
}

// Regression: simplyblock-operator#1338 — about ten readers each skipped a
// removed node in their own words, and one of them did it by half
// (rankContenders read a removed node's failure domain). A reader added later
// that compares the phase itself fails here and is pointed at the method.
func TestTheRemovedPhaseIsComparedOnlyWhereListed(t *testing.T) {
	root := filepath.Join("..", "..")
	found := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if count := len(removedCompared.FindAll(raw, -1)); count > 0 {
			relative, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			found[filepath.ToSlash(relative)] = count
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for file, count := range found {
		if allowed := removedComparedOnPurpose[file]; count != allowed {
			t.Errorf("%s compares a node with removed %d times, want %d: ask node.HoldsWorker()",
				file, count, allowed)
		}
	}
	for file, allowed := range removedComparedOnPurpose {
		if found[file] != allowed {
			t.Errorf("%s compares a node with removed %d times, want %d: update the list",
				file, found[file], allowed)
		}
	}
}
