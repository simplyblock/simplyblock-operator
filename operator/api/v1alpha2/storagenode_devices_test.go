// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package v1alpha2

import (
	"encoding/json"
	"testing"
)

// An empty deviceNames names no device only where a node uses no local device.
// Anywhere else it is a list stored before the field told empty from unset,
// which meant every device, and is read as unset.
func TestAnEmptyDeviceListIsEveryDeviceOutsideAnArrayJournalCluster(t *testing.T) {
	var config StorageNodeConfig
	if err := json.Unmarshal([]byte(`{"deviceNames":[]}`), &config); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	if !config.StatesEmptyDeviceList() {
		t.Fatal("the decoded list does not state an empty list, so this proves nothing")
	}

	arrayJournal := &StorageCluster{Spec: StorageClusterSpec{
		MultiAttach: &MultiAttachSpec{Array: &StorageArraySpec{}},
	}}
	localJournal := &StorageCluster{Spec: StorageClusterSpec{
		MultiAttach: &MultiAttachSpec{Array: &StorageArraySpec{
			Journal: &StorageArrayJournal{Placement: StorageArrayJournalLocal},
		}},
	}}
	for name, tc := range map[string]struct {
		cluster *StorageCluster
		every   bool
	}{
		"a cluster of local devices":         {&StorageCluster{}, true},
		"an array cluster of local journals": {localJournal, true},
		"a node whose cluster is gone":       {nil, true},
		"an array-journal cluster":           {arrayJournal, false},
	} {
		if got := config.SelectsEveryDevice(tc.cluster); got != tc.every {
			t.Errorf("on %s an empty list selects every device: %v, want %v", name, got, tc.every)
		}
	}
}

// An unset list is every device on any cluster, and an allow list is never.
func TestAnUnsetListIsEveryDeviceAndAnAllowListIsNot(t *testing.T) {
	arrayJournal := &StorageCluster{Spec: StorageClusterSpec{
		MultiAttach: &MultiAttachSpec{Array: &StorageArraySpec{}},
	}}
	for _, cluster := range []*StorageCluster{nil, {}, arrayJournal} {
		if !(&StorageNodeConfig{}).SelectsEveryDevice(cluster) {
			t.Error("an unset list does not select every device")
		}
		allowing := StorageNodeConfig{PcieAllowList: []string{"0000:02:00.0"}}
		allowing.SetDevices(nil)
		if allowing.SelectsEveryDevice(cluster) || allowing.StatesEmptyDeviceList() {
			t.Error("a node with an allow list is read as listing nothing")
		}
	}
}
