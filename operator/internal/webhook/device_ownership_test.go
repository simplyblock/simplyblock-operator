// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// No device is listed by two clusters on one worker.
//
// Nodes of two clusters on a worker share the host's devices, and each
// cluster's list is what it claims. A device on both lists is claimed by both:
// each formats it as a new device, or restarts on the other's data. The control
// plane refuses such a device at restart, but only for the node that restarts
// second. Admission refuses the list that would create the overlap, on the
// node's create, on the migration that brings a node onto the worker, and on
// the restart that adds a device.
//
// The nodes of one cluster on a worker (one per socket, or several per socket)
// list the same devices by design: the worker has one entry in the cluster's
// per-node configuration, and the host splits its devices among them.
//
// The lists are compared by device, not by string: a PCI address in either
// case, and a block device as a bare name or as its path under /dev. Two
// persistent names of one block device (a by-id link and the kernel name) are
// not recognizable as one here, because resolving a link needs the host. The
// control plane, which resolves them, refuses those at restart.

package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// otherCluster is the cluster of the nodes that compete for a worker's devices.
const otherCluster = "another-cluster"

// anotherNode is a node of another cluster on worker, listing devices.
func anotherNode(name, worker string, devices ...string) *simplyblockv1alpha2.StorageNode {
	return testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Name = name
		n.Spec.ClusterRef = otherCluster
		n.Spec.WorkerNode = worker
		n.Spec.Config.DeviceNames = listedDevices(devices)
	})
}

// aSlotNode is another node of the same cluster on worker, listing devices: one
// of the nodes a worker runs per socket.
func aSlotNode(name, worker string, devices ...string) *simplyblockv1alpha2.StorageNode {
	return testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Name = name
		n.Spec.WorkerNode = worker
		n.Spec.Config.DeviceNames = listedDevices(devices)
	})
}

// blockCluster is the test cluster built out of logical block devices.
func blockCluster() *simplyblockv1alpha2.StorageCluster {
	return nodeTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.DeviceClass = simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock
	})
}

func TestADeviceAnotherNodeOfTheWorkerListsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster *simplyblockv1alpha2.StorageCluster
		theirs  string
		ours    string
	}{
		{"one address in two cases", nodeTestCluster(nil), "0000:5E:00.0", "0000:5e:00.0"},
		{"a bare name and its path", blockCluster(), "/dev/sdb", "sdb"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := validatorFor(t, tc.cluster, anotherNode("sn-0", "worker-2", tc.theirs))
			node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
				n.Spec.Config.SetDevices([]string{tc.ours})
			})

			for _, user := range []string{someoneElse, operatorUser} {
				response := validator.Handle(context.Background(), createReq(t, node, user))
				if response.Allowed {
					t.Fatalf("%s was admitted from %s although sn-0 on the same worker lists %s",
						tc.ours, user, tc.theirs)
				}
				for _, want := range []string{"sn-0", tc.ours} {
					if !strings.Contains(response.Result.Message, want) {
						t.Errorf("the refusal does not name %s: %s", want, response.Result.Message)
					}
				}
			}
		})
	}
}

// The same address on two hosts is two devices.
func TestTheSameDeviceNameOnAnotherWorkerIsAdmitted(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), anotherNode("sn-0", "worker-1", "0000:5e:00.0"))
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})

	response := validator.Handle(context.Background(), createReq(t, node, someoneElse))
	if !response.Allowed {
		t.Errorf("a device of another worker was taken for this one's: %s", response.Result.Message)
	}
}

// Nodes of two clusters that split a worker's devices between them claim nothing
// of each other.
func TestNodesOfAWorkerWithDisjointDevicesAreAdmitted(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil), anotherNode("sn-0", "worker-2", "0000:5e:00.0"))
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5f:00.0"})
	})

	response := validator.Handle(context.Background(), createReq(t, node, someoneElse))
	if !response.Allowed {
		t.Errorf("a node with devices of its own was refused: %s", response.Result.Message)
	}
}

// The deployment builds every node of a worker with the worker's device list
// (one node per socket, or several per socket), and the host splits the devices
// among them. Those nodes are no claim against each other, whoever writes them.
func TestNodesOfOneClusterOnAWorkerShareItsList(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil),
		aSlotNode("sn-0", "worker-2", "0000:5e:00.0", "0000:5f:00.0"))
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0", "0000:5f:00.0"})
	})

	for _, user := range []string{someoneElse, operatorUser} {
		response := validator.Handle(context.Background(), createReq(t, node, user))
		if !response.Allowed {
			t.Errorf("the second node of a worker was refused from %s: %s", user, response.Result.Message)
		}
	}
}

// A node being deleted is on its way off the worker, and its replacement is not
// held back until it is gone.
func TestANodeBeingDeletedClaimsNoDevice(t *testing.T) {
	leaving := anotherNode("sn-0", "worker-2", "0000:5e:00.0")
	leaving.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	leaving.Finalizers = []string{"storage.simplyblock.io/test"}
	validator := validatorFor(t, nodeTestCluster(nil), leaving)
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})

	response := validator.Handle(context.Background(), createReq(t, node, someoneElse))
	if !response.Allowed {
		t.Errorf("a node being deleted held its device: %s", response.Result.Message)
	}
}

// A removed node keeps its object and holds nothing. Its worker and devices are
// free for the node that comes next, of whatever cluster.
//
// Regression: 2026-12-25, simplyblock-operator#1326.
func TestARemovedNodeClaimsNoDevice(t *testing.T) {
	removed := anotherNode("sn-0", "worker-2", "0000:5e:00.0")
	removed.Status.Phase = simplyblockv1alpha2.StorageNodePhaseRemoved
	validator := validatorFor(t, nodeTestCluster(nil), removed)
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})

	response := validator.Handle(context.Background(), createReq(t, node, someoneElse))
	if !response.Allowed {
		t.Errorf("a removed node held its device: %s", response.Result.Message)
	}
}

// Nodes that cannot be listed are an error, not an admission: the guard fails
// closed like the rest of this webhook, and the create is retried.
func TestNodesThatCannotBeListedAreAnError(t *testing.T) {
	validator := validatorFor(t, nodeTestCluster(nil))
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	validator.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(nodeTestCluster(nil)).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("the cache is not synced")
			},
		}).Build()
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})

	response := validator.Handle(context.Background(), createReq(t, node, someoneElse))
	if response.Allowed || response.Result.Code != http.StatusInternalServerError {
		t.Errorf("a failed list answered allowed=%v code %d, want an error", response.Allowed, response.Result.Code)
	}
}

// opsValidatorFor is the StorageNodeOps guard over objects.
func opsValidatorFor(t *testing.T, objects ...client.Object) *StorageNodeOpsValidator {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := simplyblockv1alpha2.AddToScheme(scheme); err != nil {
		t.Fatalf("add to scheme: %v", err)
	}
	return &StorageNodeOpsValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(),
	}
}

// migrationTarget is the worker every migration here moves sn-1 onto.
const migrationTarget = "worker-3"

// migrationOf is a migration of sn-1 onto migrationTarget, binding newDevices there.
func migrationOf(t *testing.T, newDevices ...string) admission.Request {
	t.Helper()
	return migrationOnto(t, migrationTarget, newDevices...)
}

// migrationOnto is a migration of sn-1 onto worker target, binding newDevices
// there.
func migrationOnto(t *testing.T, target string, newDevices ...string) admission.Request {
	t.Helper()
	ops := &simplyblockv1alpha2.StorageNodeOps{
		ObjectMeta: metav1.ObjectMeta{Name: "move-sn-1", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
			NodeRef: "sn-1",
			Action:  simplyblockv1alpha2.StorageNodeOpsActionMigrate,
			Migrate: &simplyblockv1alpha2.MigrateSpec{TargetWorkerNode: target, NewSsdPcie: newDevices},
		},
	}
	encoded, err := json.Marshal(ops)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: encoded},
	}}
}

// A migration carries the node's list onto the target, so a device of the list
// that a node of the target lists would be claimed twice there.
func TestAMigrationOntoAWorkerWhoseNodeListsTheDevicesIsRefused(t *testing.T) {
	moving := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})
	for _, tc := range []struct {
		name       string
		theirs     string
		newDevices []string
	}{
		{"a device the node lists", "0000:5e:00.0", nil},
		{"a device the migration adds", "0000:60:00.0", []string{"0000:60:00.0"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := opsValidatorFor(t, nodeTestCluster(nil), moving,
				anotherNode("sn-7", "worker-3", tc.theirs))

			response := validator.Handle(context.Background(), migrationOf(t, tc.newDevices...))
			if response.Allowed {
				t.Fatalf("the migration was admitted although sn-7 on worker-3 lists %s", tc.theirs)
			}
			for _, want := range []string{"sn-7", tc.theirs, "worker-3"} {
				if !strings.Contains(response.Result.Message, want) {
					t.Errorf("the refusal does not name %s: %s", want, response.Result.Message)
				}
			}
		})
	}
}

// The node's own list is no claim against itself, and the worker it leaves is
// not the one that matters.
func TestAMigrationOntoAWorkerWithOtherDevicesIsAdmitted(t *testing.T) {
	moving := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})
	validator := opsValidatorFor(t, nodeTestCluster(nil), moving,
		anotherNode("sn-7", "worker-3", "0000:5f:00.0"),
		anotherNode("sn-8", "worker-2", "0000:60:00.0"))

	response := validator.Handle(context.Background(), migrationOf(t, "0000:60:00.0"))
	if !response.Allowed {
		t.Errorf("a migration claiming nothing of another node was refused: %s", response.Result.Message)
	}
}

// The devices a migration adds join spec.config.deviceNames, so they are held to
// the cluster's class like the list they join.
func TestAMigrationsNewDevicesAreOfTheClusterSClass(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster *simplyblockv1alpha2.StorageCluster
		devices []string
		refused bool
	}{
		{"a path on a logical-block cluster", blockCluster(), []string{"/dev/disk/by-id/nvme-b"}, false},
		{"an address on a logical-block cluster", blockCluster(), []string{"0000:5e:00.0"}, true},
		{"a path on an NVMe cluster", nodeTestCluster(nil), []string{"/dev/disk/by-id/nvme-b"}, true},
		{"an address on an NVMe cluster", nodeTestCluster(nil), []string{"0000:5e:00.0"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			validator := opsValidatorFor(t, tc.cluster, testNode(nil))

			response := validator.Handle(context.Background(), migrationOf(t, tc.devices...))
			switch {
			case tc.refused && response.Allowed:
				t.Errorf("%v was admitted", tc.devices)
			case tc.refused && !strings.Contains(response.Result.Message, "spec.migrate.newSsdPcie"):
				t.Errorf("the refusal does not name the field: %s", response.Result.Message)
			case !tc.refused && !response.Allowed:
				t.Errorf("%v was refused: %s", tc.devices, response.Result.Message)
			}
		})
	}
}

// A node that cannot be read is admitted, as before: the operation's controller
// fails it with a reason of its own.
func TestAMigrationOfANodeThatCannotBeReadIsAdmitted(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), anotherNode("sn-7", "worker-3", "0000:5e:00.0"))

	response := validator.Handle(context.Background(), migrationOf(t, "0000:5e:00.0"))
	if !response.Allowed {
		t.Errorf("a migration of a missing node was refused here: %s", response.Result.Message)
	}
}

// restartOf is a restart of sn-1 adding newDevices to it.
func restartOf(t *testing.T, newDevices ...string) admission.Request {
	t.Helper()
	ops := &simplyblockv1alpha2.StorageNodeOps{
		ObjectMeta: metav1.ObjectMeta{Name: "restart-sn-1", Namespace: "default"},
		Spec: simplyblockv1alpha2.StorageNodeOpsSpec{
			NodeRef: "sn-1",
			Action:  simplyblockv1alpha2.StorageNodeOpsActionRestart,
			Restart: &simplyblockv1alpha2.NodeRestartSpec{NewSsdPcie: newDevices},
		},
	}
	encoded, err := json.Marshal(ops)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: encoded},
	}}
}

// A device a restart adds joins the node's list on its own worker, so one that
// another node of that worker lists would be claimed twice.
func TestARestartAddingADeviceAnotherNodeOfTheWorkerListsIsRefused(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), testNode(nil),
		anotherNode("sn-0", "worker-2", "0000:5E:00.0"))

	response := validator.Handle(context.Background(), restartOf(t, "0000:5e:00.0"))
	if response.Allowed {
		t.Fatal("the restart was admitted although sn-0 on the same worker lists the device")
	}
	for _, want := range []string{"sn-0", "0000:5e:00.0", "worker-2"} {
		if !strings.Contains(response.Result.Message, want) {
			t.Errorf("the refusal does not name %s: %s", want, response.Result.Message)
		}
	}
}

// Only the devices the restart adds are judged. An overlap the node's own list
// had before this guard existed is the control plane's to refuse at restart, and
// refusing every restart of the node over it would leave no way to restart it.
func TestARestartIsNotRefusedOverTheNodesOwnList(t *testing.T) {
	node := testNode(func(n *simplyblockv1alpha2.StorageNode) {
		n.Spec.Config.SetDevices([]string{"0000:5e:00.0"})
	})
	validator := opsValidatorFor(t, nodeTestCluster(nil), node,
		anotherNode("sn-0", "worker-2", "0000:5e:00.0"))

	for name, request := range map[string]admission.Request{
		"adding nothing":        restartOf(t),
		"adding another device": restartOf(t, "0000:60:00.0"),
	} {
		response := validator.Handle(context.Background(), request)
		if !response.Allowed {
			t.Errorf("a restart %s was refused over the node's own list: %s", name, response.Result.Message)
		}
	}
}

// A restart's device reaches the other nodes of the cluster on the worker as
// well, which share the worker's list: no claim.
func TestARestartAddingADeviceTheClustersOtherNodeOfTheWorkerListsIsAdmitted(t *testing.T) {
	validator := opsValidatorFor(t, nodeTestCluster(nil), testNode(nil),
		aSlotNode("sn-0", "worker-2", "0000:5e:00.0"))

	response := validator.Handle(context.Background(), restartOf(t, "0000:5e:00.0"))
	if !response.Allowed {
		t.Errorf("a device of the worker's own list was refused: %s", response.Result.Message)
	}
}

// On a logical-block cluster a device is named persistently. A kernel name is a
// position in one boot's enumeration order, which the control plane refuses at
// restart. The restart would then never come back, and a migration would bind
// another disk after the next reboot.
func TestKernelNamesAreRefusedForALogicalBlockCluster(t *testing.T) {
	for _, tc := range []struct {
		device  string
		refused bool
	}{
		{"sdb", true},
		{"/dev/sdb", true},
		{"/dev/nvme0n1", true},
		{"/dev/disk/by-id/nvme-b", false},
		{"/dev/disk/by-path/pci-0000:5e:00.0-nvme-1", false},
		{"/dev/mapper/mpatha", false},
	} {
		for name, request := range map[string]admission.Request{
			"spec.restart.newSsdPcie": restartOf(t, tc.device),
			"spec.migrate.newSsdPcie": migrationOf(t, tc.device),
		} {
			t.Run(name+" "+tc.device, func(t *testing.T) {
				validator := opsValidatorFor(t, blockCluster(), testNode(nil))
				response := validator.Handle(context.Background(), request)
				switch {
				case tc.refused && response.Allowed:
					t.Errorf("the kernel name %s was admitted", tc.device)
				case tc.refused && !strings.Contains(response.Result.Message, name):
					t.Errorf("the refusal does not name %s: %s", name, response.Result.Message)
				case tc.refused && !strings.Contains(response.Result.Message, "/dev/disk/"):
					t.Errorf("the refusal does not say what to use: %s", response.Result.Message)
				case !tc.refused && !response.Allowed:
					t.Errorf("%s was refused: %s", tc.device, response.Result.Message)
				}
			})
		}
	}
}

// The devices a restart adds are held to the cluster's class, like the list
// they join.
func TestARestartsNewDevicesAreOfTheClusterSClass(t *testing.T) {
	validator := opsValidatorFor(t, blockCluster(), testNode(nil))

	refused := validator.Handle(context.Background(), restartOf(t, "0000:5e:00.0"))
	if refused.Allowed {
		t.Error("a PCI address was admitted on a logical-block cluster")
	} else if !strings.Contains(refused.Result.Message, "spec.restart.newSsdPcie") {
		t.Errorf("the refusal does not name the field: %s", refused.Result.Message)
	}

	admitted := validator.Handle(context.Background(), restartOf(t, "/dev/disk/by-id/nvme-b"))
	if !admitted.Allowed {
		t.Errorf("a device path was refused on a logical-block cluster: %s", admitted.Result.Message)
	}
}
