// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// How many devices a worker or a storage node hands over, for the device floors
// of erasurecoding.go.
//
// A document names an NVMe controller once by its PCI address, and the control
// plane takes every namespace on it as a device of its own, so the count the
// floors need is of namespaces. Where it cannot be read, the count is a lower
// bound, and a floor is asserted against a lower bound only when the bound
// already clears it: a floor reported short on a count known to be incomplete
// is a finding about the counting, not about the deployment.

package deployment

import (
	"context"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/discovery"
	"github.com/simplyblock/simplyblock-operator/internal/nodeprobe"
)

// deviceCount is how many devices something hands over. exact is false when n
// is only a lower bound.
type deviceCount struct {
	n     int
	exact bool
}

// less takes the journal devices off a count, since a dedicated journal
// carries no data.
func (c deviceCount) less(devices int) deviceCount {
	return deviceCount{n: max(0, c.n-devices), exact: c.exact}
}

// probeReports is what the discovery run a document came from read of each
// worker, keyed by worker. A document that names no run, written by hand or
// copied from one, has none, and neither has a run whose reports were cleaned
// up. Both leave the NVMe counts as lower bounds.
func probeReports(
	ctx context.Context, reader client.Reader, namespace string,
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
) (map[string]nodeprobe.Report, error) {
	run := config.Labels[nodeprobe.LabelRun]
	if run == "" || !namesNVMe(config) {
		return nil, nil
	}
	var maps corev1.ConfigMapList
	if err := reader.List(ctx, &maps, client.InNamespace(namespace),
		client.MatchingLabels(nodeprobe.ReportSelector(run))); err != nil {
		return nil, fmt.Errorf("listing the probe reports of run %s: %w", run, err)
	}
	reports := make(map[string]nodeprobe.Report, len(maps.Items))
	for i := range maps.Items {
		report, err := nodeprobe.ReportFromConfigMap(&maps.Items[i])
		if err != nil {
			// An unreadable report counts as a missing one, which leaves its
			// worker's count a lower bound rather than refusing the document
			// over a ConfigMap.
			continue
		}
		reports[report.Node] = report
	}
	return reports, nil
}

// namesNVMe reports whether any group of the document names an NVMe controller,
// the only class whose count the reports change.
func namesNVMe(config *simplyblockv1alpha2.ClusterDeploymentConfig) bool {
	for _, set := range config.Spec.NodeSets {
		for _, group := range set.Groups {
			if group.Devices != nil && len(group.Devices.NVMe) > 0 {
				return true
			}
		}
	}
	return false
}

// workerDevices is how many devices one worker of a group hands over.
//
// A logical block device is one device, so that count is exact. An NVMe
// controller hands over its namespaces, counted from the worker's probe report.
// A controller whose namespaces the report cannot show (no report, or a
// controller already detached from the kernel) counts as one, which is the
// fewest a controller worth naming has, and the count is a lower bound. Where a
// group names enough controllers for the floor that bound already clears it,
// and no namespace has to be read.
func (s stripeSubject) workerDevices(group simplyblockv1alpha2.NodeGroup, worker string) deviceCount {
	if group.Devices == nil {
		return deviceCount{}
	}
	if len(group.Devices.Block) > 0 {
		return deviceCount{n: len(group.Devices.Block), exact: true}
	}
	report, reported := s.reports[worker]
	count := deviceCount{exact: reported}
	for _, address := range group.Devices.NVMe {
		if !reported {
			count.n++
			continue
		}
		namespaces, known := discovery.NamespacesOn(report, address)
		if !known {
			count.n++
			count.exact = false
			continue
		}
		count.n += namespaces
	}
	return count
}

// nodeDevices is how many data devices a storage node the cluster already has
// hands over. known is false for a node nothing can count.
//
// The control plane's count comes first: it lists the node's storage devices,
// one per namespace and without the journal. The kernel cannot be asked
// instead, because a storage node's controllers are detached from it. Failing
// that count, the device names the node's configuration states are used, less
// the journal: a logical block device path is one device, and an NVMe
// controller is at least one.
func nodeDevices(node *simplyblockv1alpha2.StorageNode, journal int) (count deviceCount, known bool) {
	if resources := node.Status.Resources; resources != nil && resources.Devices != nil {
		return deviceCount{n: int(resources.Devices.Total), exact: true}, true
	}
	names := node.Spec.Config.DeviceNames
	if len(names) == 0 {
		return deviceCount{}, false
	}
	count = deviceCount{n: len(names), exact: true}
	for _, name := range names {
		if !strings.HasPrefix(name, "/dev/") {
			count.exact = false
		}
	}
	return count.less(journal), true
}
