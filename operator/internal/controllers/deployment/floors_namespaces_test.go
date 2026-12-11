// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The device floors count NVMe namespaces, not the controllers a document names
// them by. A document names a controller once by its PCI address, the control
// plane hands every namespace on it to the data plane as a device of its own,
// and claiming a controller detaches it from the kernel whole, so a namespace
// counts only when every namespace sharing its controller is free to go.
//
// The namespaces are read from the probe reports of the discovery run the
// document came from. These cases sit beside floors_stripe_test.go because they
// are the same floors, answered with a different count.

package deployment

import (
	"fmt"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/blockdev"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

const (
	// theRun is the discovery run the documents of these cases came from.
	theRun = "initial-discovery"
	// theController is the one NVMe controller every worker of these cases
	// has, at the address groupsOf names first.
	theController = "0000:5e:00.0"
)

// namespaceOn is one NVMe namespace of the controller at address, free to hand
// over unless reasons say otherwise.
func namespaceOn(address, name string, reasons ...blockdev.Reason) nodeprobe.Device {
	device := nodeprobe.Device{
		Name:       name,
		Path:       "/dev/" + name,
		PCIAddress: address,
		SizeBytes:  375 << 30,
		Kind:       string(blockdev.KindDisk),
		Transport:  string(blockdev.TransportNVMe),
		NUMANode:   0,
		Available:  len(reasons) == 0,
	}
	for _, reason := range reasons {
		device.Rejections = append(device.Rejections, nodeprobe.Rejection{Reason: string(reason)})
	}
	return device
}

// reportOf is the probe report theRun wrote for worker, as the ConfigMap the
// probe stores it in.
func reportOf(t *testing.T, worker string, controllers []nodeprobe.Controller,
	devices ...nodeprobe.Device) client.Object {
	t.Helper()
	cm, err := nodeprobe.ConfigMap(theNamespace, theRun, nil, nodeprobe.Report{
		Version:         nodeprobe.ReportVersion,
		Node:            worker,
		ProbedAt:        metav1.Now(),
		Devices:         devices,
		NVMeControllers: controllers,
	})
	if err != nil {
		t.Fatalf("building the report of %s: %v", worker, err)
	}
	return cm
}

// oneNamespaceEach labels config as theRun's document and returns, for every
// worker, a report in which each controller the document names for it carries
// one namespace. It is what makes a controller count exact, for the cases that
// are about the floors rather than about reading namespaces.
func oneNamespaceEach(t *testing.T, config *simplyblockv1alpha2.ClusterDeploymentConfig) []client.Object {
	t.Helper()
	if config.Labels == nil {
		config.Labels = map[string]string{}
	}
	config.Labels[nodeprobe.LabelRun] = theRun
	addresses := map[string][]string{}
	for _, set := range config.Spec.NodeSets {
		for _, group := range set.Groups {
			if group.Devices == nil {
				continue
			}
			for _, worker := range group.Workers {
				addresses[worker] = append(addresses[worker], group.Devices.NVMe...)
			}
		}
	}
	out := make([]client.Object, 0, len(addresses))
	for worker, named := range addresses {
		controllers := make([]nodeprobe.Controller, 0, len(named))
		devices := make([]nodeprobe.Device, 0, len(named))
		for i, address := range named {
			controllers = append(controllers, nodeprobe.Controller{Address: address, Driver: "nvme", InUse: ptr.To(false)})
			devices = append(devices, namespaceOn(address, fmt.Sprintf("nvme%dn1", i)))
		}
		out = append(out, reportOf(t, worker, controllers, devices...))
	}
	return out
}

// kernelDriven is theController as the kernel presents it.
func kernelDriven() []nodeprobe.Controller {
	return []nodeprobe.Controller{{Address: theController, Driver: "nvme", InUse: ptr.To(false)}}
}

// Regression: 2026-12-11-device-floor-counts-controllers: #887's device floor
// counted the PCI addresses a document names, so a GCP worker with one NVMe
// controller carrying two 375G local SSD namespaces counted as one device. With
// enableJournalDevice that is one device less the journal, none, and approval
// was refused for a layout the control plane builds: it puts the journal on one
// namespace and data on the other (e2e run 48232741252). Every GCP e2e run from
// 48717515397 on stopped at "Approve the draft."
func TestTheDeviceFloorCountsNamespacesNotControllers(t *testing.T) {
	oneOne := &simplyblockv1alpha2.StripeSpec{DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1))}
	names := workerNames(3)

	for _, tc := range []struct {
		name        string
		controllers int // named per worker
		journal     bool
		// report is what each worker's probe found, nil for a run that left
		// no report.
		report   func(t *testing.T, worker string) client.Object
		reason   string // "": no stripe finding
		mentions []string
	}{
		{
			name: "one controller, two namespaces, one the journal", controllers: 1, journal: true,
			report: func(t *testing.T, worker string) client.Object {
				return reportOf(t, worker, kernelDriven(),
					namespaceOn(theController, "nvme0n1"), namespaceOn(theController, "nvme0n2"))
			},
		},
		{
			name: "one controller, one namespace, the journal", controllers: 1, journal: true,
			report: func(t *testing.T, worker string) client.Object {
				return reportOf(t, worker, kernelDriven(), namespaceOn(theController, "nvme0n1"))
			},
			reason:   StripeBelowMinimumDevices,
			mentions: []string{"group-1", "journal", "0"},
		},
		{
			// Claiming the controller takes the mounted namespace with it, so
			// the controller hands over nothing at all.
			name: "one controller, two namespaces, one mounted", controllers: 1,
			report: func(t *testing.T, worker string) client.Object {
				return reportOf(t, worker, kernelDriven(),
					namespaceOn(theController, "nvme0n1"),
					namespaceOn(theController, "nvme0n2", blockdev.ReasonMounted))
			},
			reason:   StripeBelowMinimumDevices,
			mentions: []string{"group-1", "0"},
		},
		{
			// Something drives the controller from userspace, a guest it is
			// passed through to or another product, so it is not this
			// cluster's to take.
			name: "one controller something holds", controllers: 1,
			report: func(t *testing.T, worker string) client.Object {
				return reportOf(t, worker, []nodeprobe.Controller{
					{Address: theController, Driver: "vfio-pci", InUse: ptr.To(true)},
				}, namespaceOn(theController, "nvme0n1"))
			},
			reason:   StripeBelowMinimumDevices,
			mentions: []string{"group-1", "0"},
		},
		{
			// A controller the kernel no longer drives presents no namespace to
			// count, so the floor is not asserted on a count nobody has.
			name: "one controller detached from the kernel, the journal", controllers: 1, journal: true,
			report: func(t *testing.T, worker string) client.Object {
				return reportOf(t, worker, []nodeprobe.Controller{
					{Address: theController, Driver: "vfio-pci", InUse: ptr.To(false)},
				})
			},
		},
		{
			name: "one controller, no report, the journal", controllers: 1, journal: true,
		},
		{
			// Enough controllers settle the floor without a namespace count.
			name: "two controllers, no report, the journal", controllers: 2, journal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
				c.Spec.Approved = false
				if c.Labels == nil {
					c.Labels = map[string]string{}
				}
				c.Labels[nodeprobe.LabelRun] = theRun
				c.Spec.Cluster.Stripe = oneOne
				c.Spec.NodeSets[0].Groups = groupsOf(names, tc.controllers, nil)
				if tc.journal {
					c.Spec.Cluster.EnableJournalDevice = ptr.To(true)
				}
			})
			objects := workers(names...)
			if tc.report != nil {
				for _, worker := range names {
					objects = append(objects, tc.report(t, worker))
				}
			}

			found := stripeFindings(findingsOf(t, config, objects...))
			if tc.reason == "" {
				if len(found) != 0 {
					t.Fatalf("stripe findings = %+v, want none", found)
				}
				return
			}
			if len(found) != 1 || found[0].reason != tc.reason {
				t.Fatalf("stripe findings = %+v, want one %s", found, tc.reason)
			}
			for _, want := range tc.mentions {
				if !strings.Contains(found[0].message, want) {
					t.Errorf("the finding does not mention %q: %s", want, found[0].message)
				}
			}
		})
	}
}

// Regression: 2026-12-11-device-floor-counts-controllers: the single-node
// floor counted controllers the same way, so a single-node 2+1 cluster on one
// controller with four namespaces, one of them the journal, was refused for
// having no data device.
func TestTheSingleNodeFloorCountsNamespaces(t *testing.T) {
	config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = false
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		c.Labels[nodeprobe.LabelRun] = theRun
		c.Spec.Cluster.ClusterMode = simplyblockv1alpha2.ClusterModeSingle
		c.Spec.Cluster.Stripe = &simplyblockv1alpha2.StripeSpec{
			DataChunks: ptr.To(int32(2)), ParityChunks: ptr.To(int32(1)),
		}
		c.Spec.Cluster.EnableJournalDevice = ptr.To(true)
		c.Spec.NodeSets[0].Groups = groupsOf([]string{"worker-1"}, 1, nil)
	})
	report := reportOf(t, "worker-1", kernelDriven(),
		namespaceOn(theController, "nvme0n1"), namespaceOn(theController, "nvme0n2"),
		namespaceOn(theController, "nvme0n3"), namespaceOn(theController, "nvme0n4"))

	objects := append(workers("worker-1"), report)
	if found := stripeFindings(findingsOf(t, config, objects...)); len(found) != 0 {
		t.Errorf("stripe findings = %+v, want none", found)
	}
}

// Regression: 2026-12-11-device-floor-counts-controllers: a storage node the
// cluster already has names its NVMe devices by controller too, and the kernel
// no longer presents that controller's namespaces once the data plane holds it.
// The control plane's count of the node's storage devices is the one that
// counts namespaces, and a growth document beside such a node was refused for
// a node that had a data device all along.
func TestAGrowthDocumentCountsAnExistingNodesNamespacesFromTheControlPlane(t *testing.T) {
	cluster := aCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.Stripe = &simplyblockv1alpha2.StripeSpec{
			DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1)),
		}
		c.Spec.StorageNodes = &simplyblockv1alpha2.StorageNodesSpec{EnableJournalDevice: ptr.To(true)}
	})
	existing := func(name, worker string) client.Object {
		node := aNode(name, worker).(*simplyblockv1alpha2.StorageNode)
		node.Spec.Config.DeviceNames = []string{theController}
		node.Status.Resources = &simplyblockv1alpha2.StorageNodeResources{
			Devices: &simplyblockv1alpha2.StorageNodeDevices{Online: 1, Total: 1},
		}
		return node
	}
	config := aDocument(func(c *simplyblockv1alpha2.ClusterDeploymentConfig) {
		c.Spec.Approved = false
		c.Spec.ClusterRef = theCluster
		c.Spec.Cluster = nil
		if c.Labels == nil {
			c.Labels = map[string]string{}
		}
		c.Labels[nodeprobe.LabelRun] = theRun
		c.Spec.NodeSets[0].Groups = groupsOf([]string{"worker-3"}, 1, nil)
	})
	objects := append(workers("worker-1", "worker-2", "worker-3"), cluster,
		existing("node-1", "worker-1"), existing("node-2", "worker-2"),
		reportOf(t, "worker-3", kernelDriven(),
			namespaceOn(theController, "nvme0n1"), namespaceOn(theController, "nvme0n2")))

	if found := stripeFindings(findingsOf(t, config, objects...)); len(found) != 0 {
		t.Errorf("stripe findings = %+v, want none", found)
	}
}

// hostGCPCase is the captured GCP fleet: six storage workers, each with one
// NVMe controller exporting two local SSD namespaces.
const hostGCPCase = "testdata/discovery/host/host-01-a-captured-nvme-fleet-on-gcp"

// Regression: 2026-12-11-device-floor-counts-controllers: the draft discovery
// writes for the captured GCP fleet, approved the way the GCP e2e approves it
// (1+1, enableJournalDevice), was refused because the floor counted each
// worker's one controller as one device and the journal took it. The control
// plane builds that layout with the journal on one namespace and data on the
// other. This drives the real draft and the real probe reports through the
// approval checks, so a change to either side of the count shows here.
func TestTheCapturedGCPFleetIsApprovedWithAJournalDevice(t *testing.T) {
	c, err := loadDiscoveryCase(hostGCPCase)
	if err != nil {
		t.Fatalf("load %s: %v", hostGCPCase, err)
	}
	draft := runDiscoveryCase(t, c)
	if draft.Config == nil {
		t.Fatalf("the run wrote no document: %s", draft.Failure)
	}

	config := draft.Config.DeepCopy()
	config.ResourceVersion = ""
	config.Spec.Approved = false
	config.Spec.Cluster.Stripe = &simplyblockv1alpha2.StripeSpec{
		DataChunks: ptr.To(int32(1)), ParityChunks: ptr.To(int32(1)),
	}
	config.Spec.Cluster.EnableJournalDevice = ptr.To(true)

	if found := stripeFindings(findingsOf(t, config, c.Objects...)); len(found) != 0 {
		t.Errorf("stripe findings = %+v, want none", found)
	}
}
