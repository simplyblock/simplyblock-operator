// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Every list that names devices by PCI address admits only PCI addresses, checked
// by a real apiserver because the rule is the CRD schema's.
//
// Regression: simplyblock-operator#203 — pcieAllowList and pcieDenyList on a
// StorageNode and on a discovery run's device filter, and newSsdPcie on a
// migration, accepted any string and passed it to the storage node, which binds
// devices by that address.

package webhook

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const pciAddressInTest = "0000:3b:00.0"

// pciListCases are the entries every PCI address list is checked with: an
// address, upper-case hex included, is admitted, and anything else is refused.
var pciListCases = []struct {
	name    string
	entry   string
	refused bool
}{
	{name: "an address", entry: pciAddressInTest},
	{name: "an address in upper case", entry: "0000:AF:1F.7"},
	{name: "a device name", entry: "nvme0n1", refused: true},
	{name: "an address without its domain", entry: "3b:00.0", refused: true},
	{name: "an address with a trailing argument", entry: pciAddressInTest + " --force", refused: true},
	{name: "an empty entry", entry: "", refused: true},
}

// admitted creates obj and checks the apiserver's answer: refused with a message
// naming field when refused is set, and admitted otherwise.
func admitted(t *testing.T, c client.Client, obj client.Object, field string, refused bool) {
	t.Helper()
	ctx := context.Background()
	err := c.Create(ctx, obj)
	if err == nil {
		t.Cleanup(func() { _ = c.Delete(ctx, obj) })
	}
	switch {
	case refused && err == nil:
		t.Errorf("admitted, want a refusal naming %s", field)
	case refused && !strings.Contains(err.Error(), field):
		t.Errorf("refused for another reason: %v", err)
	case !refused && err != nil:
		t.Errorf("refused: %v", err)
	}
}

func TestAStorageNodesPCIListsAdmitOnlyAddresses(t *testing.T) {
	c := apiServer(t)
	for _, list := range []string{"pcieAllowList", "pcieDenyList"} {
		for _, tc := range pciListCases {
			t.Run(list+"/"+tc.name, func(t *testing.T) {
				node := &simplyblockv1alpha2.StorageNode{
					ObjectMeta: metav1.ObjectMeta{GenerateName: "pci-", Namespace: "default"},
					Spec: simplyblockv1alpha2.StorageNodeSpec{
						ClusterRef: "production",
						WorkerNode: "worker-a",
						Config: simplyblockv1alpha2.StorageNodeConfig{
							Sizing: simplyblockv1alpha2.StorageNodeSizing{VCPUCount: ptrTo(int32(4))},
						},
					},
				}
				if list == "pcieAllowList" {
					node.Spec.Config.PcieAllowList = []string{tc.entry} //nolint:staticcheck // SA1019: the deprecated field is kept, and validated, for one release
				} else {
					node.Spec.Config.PcieDenyList = []string{tc.entry} //nolint:staticcheck // SA1019: the deprecated field is kept, and validated, for one release
				}
				admitted(t, c, node, list, tc.refused)
			})
		}
	}
}

func TestADiscoveryRunsPCIFiltersAdmitOnlyAddresses(t *testing.T) {
	c := apiServer(t)
	for _, list := range []string{"pcieAllowList", "pcieDenyList"} {
		for _, tc := range pciListCases {
			t.Run(list+"/"+tc.name, func(t *testing.T) {
				filter := &simplyblockv1alpha2.DeviceFilter{}
				if list == "pcieAllowList" {
					filter.PcieAllowList = []string{tc.entry}
				} else {
					filter.PcieDenyList = []string{tc.entry}
				}
				ops := &simplyblockv1alpha2.OperatorOps{
					ObjectMeta: metav1.ObjectMeta{GenerateName: "discover-", Namespace: "default"},
					Spec: simplyblockv1alpha2.OperatorOpsSpec{
						Action:   simplyblockv1alpha2.OperatorOpsActionDiscover,
						Discover: &simplyblockv1alpha2.DiscoverSpec{DeviceFilter: filter},
					},
				}
				admitted(t, c, ops, list, tc.refused)
			})
		}
	}
}

// A migration's new devices are spelled the way spec.config.deviceNames spells
// them, because they are merged into it: a PCI address on an NVMe cluster, a
// device path on a logical block one. Which of the two a cluster takes is the
// StorageNodeOps webhook's to decide, and the schema keeps out what is neither.
var newDeviceCases = []struct {
	name    string
	entry   string
	refused bool
}{
	{name: "an address", entry: pciAddressInTest},
	{name: "an address in upper case", entry: "0000:AF:1F.7"},
	{name: "a device path", entry: "/dev/disk/by-id/nvme-Samsung_SSD_S5GXNG0N"},
	{name: "a device name", entry: "nvme0n1"},
	{name: "an address with a trailing argument", entry: pciAddressInTest + " --force", refused: true},
	{name: "a path with a trailing argument", entry: "/dev/sdb --force", refused: true},
	{name: "an empty entry", entry: "", refused: true},
}

func TestAMigrationsNewDevicesAreDeviceNames(t *testing.T) {
	c := apiServer(t)
	for _, tc := range newDeviceCases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &simplyblockv1alpha2.StorageNodeOps{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "migrate-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
					NodeRef: "node-a",
					Action:  simplyblockv1alpha2.StorageNodeOpsActionMigrate,
					Migrate: &simplyblockv1alpha2.MigrateSpec{
						TargetWorkerNode: "worker-b",
						NewSsdPcie:       []string{tc.entry},
					},
				},
			}
			admitted(t, c, ops, "newSsdPcie", tc.refused)
		})
	}
}

// A restart's new devices are spelled like a migration's, for the same reason.
func TestARestartsNewDevicesAreDeviceNames(t *testing.T) {
	c := apiServer(t)
	for _, tc := range newDeviceCases {
		t.Run(tc.name, func(t *testing.T) {
			ops := &simplyblockv1alpha2.StorageNodeOps{
				ObjectMeta: metav1.ObjectMeta{GenerateName: "restart-", Namespace: "default"},
				Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
					NodeRef: "node-a",
					Action:  simplyblockv1alpha2.StorageNodeOpsActionRestart,
					Restart: &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: []string{tc.entry}},
				},
			}
			admitted(t, c, ops, "newSsdPcie", tc.refused)
		})
	}
}
