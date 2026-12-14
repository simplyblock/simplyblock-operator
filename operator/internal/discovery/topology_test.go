// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The Kubernetes topology a draft reads off every worker's Node object
// (design-superclusters.md §5.7): the failure-domain label, by default
// topology.kubernetes.io/zone, and what the draft does when only some workers
// carry it.

package discovery

import (
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// withLabels is a worker's Node object carrying the labels given.
func withLabels(name string, labels map[string]string) corev1.Node {
	node := kubeWorker(name)
	node.Labels = labels
	return node
}

// zonedPlan plans a uniform fleet of the workers given, whose Node objects
// carry the labels given, under the failure-domain label the run names.
func zonedPlan(label string, labels map[string]map[string]string) Plan {
	nodes := make([]corev1.Node, 0, len(labels))
	for name, set := range labels {
		nodes = append(nodes, withLabels(name, set))
	}
	run := &simplyblockv1alpha2.DiscoverSpec{FailureDomainLabel: label}
	return Planner{KubeNodes: KubeNodesOf(nodes)}.Plan(uniformFleet(len(labels)), run)
}

// domainsByWorker maps every drafted worker to its group's failure domain.
func domainsByWorker(plan Plan) map[string]string {
	out := map[string]string{}
	for _, set := range plan.NodeSets {
		for _, group := range set.Groups {
			for _, worker := range group.Workers {
				out[worker] = group.FailureDomain
			}
		}
	}
	return out
}

// findingUnder is the plan's first finding under the reason, or none.
func findingUnder(plan Plan, reason string) *Finding {
	for i := range plan.Findings {
		if plan.Findings[i].Reason == reason {
			return &plan.Findings[i]
		}
	}
	return nil
}

func TestAWorkersZoneIsItsGroupsFailureDomain(t *testing.T) {
	plan := zonedPlan("", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "eu-west-1a"},
		"worker-2": {corev1.LabelTopologyZone: "eu-west-1b"},
	})

	got := domainsByWorker(plan)
	if got["worker-1"] != "eu-west-1a" || got["worker-2"] != "eu-west-1b" {
		t.Errorf("failure domains = %v, want each worker's zone verbatim", got)
	}
	if !plan.FailureDomains {
		t.Error("every worker carries a zone and the plan does not enable failure domains")
	}
}

func TestTheRunsFailureDomainLabelReplacesTheZone(t *testing.T) {
	plan := zonedPlan("example.com/rack", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "zone-a", "example.com/rack": "rack-1"},
		"worker-2": {corev1.LabelTopologyZone: "zone-a", "example.com/rack": "rack-2"},
	})

	if got := domainsByWorker(plan); got["worker-1"] != "rack-1" || got["worker-2"] != "rack-2" {
		t.Errorf("failure domains = %v, want each worker's rack", got)
	}
}

// A value the failureDomain field refuses is reported, naming the worker, and
// is not rewritten into one it accepts.
func TestAFailureDomainThatDoesNotFitIsReportedAndNotRewritten(t *testing.T) {
	plan := zonedPlan("example.com/rack", map[string]map[string]string{
		"worker-1": {"example.com/rack": "rack 1/a"},
		"worker-2": {"example.com/rack": "rack-2"},
	})

	if got := domainsByWorker(plan); got["worker-1"] != "" {
		t.Errorf("worker-1's failure domain = %q, want none", got["worker-1"])
	}
	found := findingUnder(plan, FailureDomainInvalid)
	if found == nil || !strings.Contains(found.Message, "worker-1") || !strings.Contains(found.Message, "rack 1/a") {
		t.Errorf("%s = %+v, want it to name worker-1 and its value", FailureDomainInvalid, found)
	}
}

// Every worker labeled, in a layout the control plane activates, enables
// failure domains on the template; no worker labeled leaves them unset and
// reports nothing.
func TestTheTemplateEnablesFailureDomainsOnlyWhenEveryWorkerHasOne(t *testing.T) {
	all := zonedPlan("", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"}, "worker-2": {corev1.LabelTopologyZone: "b"},
		"worker-3": {corev1.LabelTopologyZone: "c"},
	})
	none := zonedPlan("", map[string]map[string]string{"worker-1": nil, "worker-2": nil})

	for _, tc := range []struct {
		name string
		plan Plan
		want bool
	}{{"all", all, true}, {"none", none, false}} {
		template, err := ClusterTemplateFor("c", tc.plan, TemplateOptions{})
		if err != nil {
			t.Fatalf("%s: ClusterTemplateFor: %v", tc.name, err)
		}
		got := template.Template.EnableFailureDomains != nil && *template.Template.EnableFailureDomains
		if got != tc.want {
			t.Errorf("%s labeled: enableFailureDomains = %v, want %v", tc.name, got, tc.want)
		}
	}
	if len(none.Findings) != 0 {
		t.Errorf("an unlabeled fleet reported %+v, want nothing", none.Findings)
	}
}

// Some workers labeled into several domains is drafted, with the unlabeled
// ones named.
func TestSomeWorkersWithoutAFailureDomainAreReported(t *testing.T) {
	plan := zonedPlan("", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"}, "worker-3": {corev1.LabelTopologyZone: "b"},
		"worker-2": nil,
	})

	if plan.FailureDomains {
		t.Error("a fleet with an unlabeled worker enables failure domains")
	}
	found := findingUnder(plan, TopologyIncomplete)
	if found == nil || !strings.Contains(found.Message, "worker-2") || strings.Contains(found.Message, "worker-1") ||
		strings.Contains(found.Message, "worker-3") {
		t.Errorf("%s = %+v, want it to name worker-2 alone", TopologyIncomplete, found)
	}
}

// zonedPlanFD is zonedPlan with the run's enableFailureDomains override set.
func zonedPlanFD(enable *bool, labels map[string]map[string]string) Plan {
	nodes := make([]corev1.Node, 0, len(labels))
	for name, set := range labels {
		nodes = append(nodes, withLabels(name, set))
	}
	run := &simplyblockv1alpha2.DiscoverSpec{EnableFailureDomains: enable}
	return Planner{KubeNodes: KubeNodesOf(nodes)}.Plan(uniformFleet(len(labels)), run)
}

// groupCount is how many hardware groups a plan drafted, across its node sets.
func groupCount(plan Plan) int {
	n := 0
	for _, set := range plan.NodeSets {
		n += len(set.Groups)
	}
	return n
}

// enableFailureDomains:false reads no topology at all, so a fleet in three zones
// is drafted as one group with no failure domain, which is what a deployment that
// does not want its zones treated as failure domains states.
func TestFailureDomainsDisabledGroupsTheFleetAsOne(t *testing.T) {
	plan := zonedPlanFD(ptr.To(false), map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"},
		"worker-2": {corev1.LabelTopologyZone: "b"},
		"worker-3": {corev1.LabelTopologyZone: "c"},
	})

	if plan.FailureDomains {
		t.Error("enableFailureDomains:false still enabled failure domains")
	}
	if n := groupCount(plan); n != 1 {
		t.Fatalf("drafted %d groups, want one flat group", n)
	}
	for worker, domain := range domainsByWorker(plan) {
		if domain != "" {
			t.Errorf("worker %s carries failure domain %q, want none", worker, domain)
		}
	}
}

// With the mode disabled, the draft states enableFailureDomains false rather than
// leaving it unset, so a reviewer sees the choice was made.
func TestFailureDomainsDisabledWritesFalseOnTheDraft(t *testing.T) {
	plan := zonedPlanFD(ptr.To(false), map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"},
		"worker-2": {corev1.LabelTopologyZone: "b"},
		"worker-3": {corev1.LabelTopologyZone: "c"},
	})

	template, err := ClusterTemplateFor("c", plan, TemplateOptions{EnableFailureDomains: ptr.To(false)})
	if err != nil {
		t.Fatalf("ClusterTemplateFor: %v", err)
	}
	if template.Template.EnableFailureDomains == nil || *template.Template.EnableFailureDomains {
		t.Errorf("enableFailureDomains = %v, want an explicit false", template.Template.EnableFailureDomains)
	}
}

// Forcing the mode on where the topology cannot support it — one shared zone,
// so one failure domain — writes the mode on as the run states, keeps the zone
// on every group, and notes that the control plane will refuse to activate it
// until there are enough domains. The single-domain rule does not override a
// run that states the mode.
func TestFailureDomainsForcedOnWithoutEnoughDomainsIsNoted(t *testing.T) {
	plan := zonedPlanFD(ptr.To(true), map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"},
		"worker-2": {corev1.LabelTopologyZone: "a"},
		"worker-3": {corev1.LabelTopologyZone: "a"},
	})

	for worker, domain := range domainsByWorker(plan) {
		if domain != "a" {
			t.Errorf("%s's failure domain = %q, want a, as labeled", worker, domain)
		}
	}
	if found := findingUnder(plan, SingleFailureDomain); found != nil {
		t.Errorf("%s = %+v on a run that forces the mode on", SingleFailureDomain, found)
	}
	template, err := ClusterTemplateFor("c", plan, TemplateOptions{EnableFailureDomains: ptr.To(true)})
	if err != nil {
		t.Fatalf("ClusterTemplateFor: %v", err)
	}
	if template.Template.EnableFailureDomains == nil || !*template.Template.EnableFailureDomains {
		t.Errorf("enableFailureDomains = %v, want true as the run states", template.Template.EnableFailureDomains)
	}
	noted := false
	for _, note := range template.Notes {
		if strings.Contains(note, "enableFailureDomains") && strings.Contains(note, "refuse to activate") {
			noted = true
		}
	}
	if !noted {
		t.Errorf("notes = %v, want one saying the control plane will refuse to activate", template.Notes)
	}
}

// enableFailureDomains:true reads the topology and proposes the mode on, the same
// as the auto decision for a labeled fleet.
func TestFailureDomainsForcedOnReadsTheTopology(t *testing.T) {
	plan := zonedPlanFD(ptr.To(true), map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"},
		"worker-2": {corev1.LabelTopologyZone: "b"},
		"worker-3": {corev1.LabelTopologyZone: "c"},
	})

	if !plan.FailureDomains {
		t.Error("enableFailureDomains:true did not read the workers' failure domains")
	}
	if got := domainsByWorker(plan); got["worker-1"] != "a" || got["worker-3"] != "c" {
		t.Errorf("failure domains = %v, want each worker's zone", got)
	}
}

// fastGroup is the placement-group value the tests label most workers with.
const fastGroup = "fast"

// placementGrouped is n workers, each carrying the placement-group value pick returns,
// or none when it returns an empty one.
func placementGrouped(n int, pick func(i int) string) []Worker {
	return fleetOf(n, func(i int, w *Worker) {
		if value := pick(i); value != "" {
			w.Kube.Labels = map[string]string{PlacementGroupLabel: value}
		}
	})
}

// splitWithFindings runs the role split and the size split, keeping the
// findings.
func splitWithFindings(workers []Worker) ([]simplyblockv1alpha2.NodeSet, []Finding) {
	grouper := GroupByHardware{}
	return splitMembers(SplitByRole{}.Build(grouper.Group(workers)), workers, grouper, 1)
}

// findingIn is the first finding under the reason, or none.
func findingIn(findings []Finding, reason string) *Finding {
	for i := range findings {
		if findings[i].Reason == reason {
			return &findings[i]
		}
	}
	return nil
}

// Every worker labeled: one node set per value, named by it, and no split.
func TestPlacementGroupsFormTheNodeSets(t *testing.T) {
	sets, found := splitWithFindings(placementGrouped(40, func(i int) string {
		if i < 10 {
			return fastGroup
		}
		return "dense"
	}))
	got := sizes(sets)
	if got[fastGroup] != 10 || got["dense"] != 30 || len(got) != 2 {
		t.Errorf("sets = %v, want fast of 10 and dense of 30", got)
	}
	if len(found) != 0 {
		t.Errorf("findings = %+v, want none", found)
	}
}

// Some workers labeled: the unlabeled ones are split as usual, and named.
func TestUnlabeledWorkersBesidePlacementGroupsAreSplitAndReported(t *testing.T) {
	sets, found := splitWithFindings(placementGrouped(6, func(i int) string {
		if i < 4 {
			return fastGroup
		}
		return ""
	}))
	got := sizes(sets)
	if got[fastGroup] != 4 || got[DefaultNodeSetName+"-1"] != 2 || len(got) != 2 {
		t.Errorf("sets = %v, want fast of 4 and %s-1 of 2", got, DefaultNodeSetName)
	}
	incomplete := findingIn(found, PlacementGroupLabelIncomplete)
	if incomplete == nil || !strings.Contains(incomplete.Message, "worker-004") ||
		!strings.Contains(incomplete.Message, "worker-005") || strings.Contains(incomplete.Message, "worker-000") {
		t.Errorf("%s = %+v, want it to name worker-004 and worker-005 alone", PlacementGroupLabelIncomplete, incomplete)
	}
}

// A value whose workers are in two regions cannot be one member: it is
// reported, and the node sets it makes are still named apart.
func TestAPlacementGroupSpanningRegionsIsReported(t *testing.T) {
	workers := placementGrouped(4, func(int) string { return fastGroup })
	for i := range workers {
		region := "eu-west-1"
		if i%2 == 1 {
			region = "us-east-1"
		}
		workers[i].Kube.Labels[corev1.LabelTopologyRegion] = region
	}
	sets, found := splitWithFindings(workers)

	invalid := findingIn(found, PlacementGroupInvalid)
	if invalid == nil || !strings.Contains(invalid.Message, fastGroup) {
		t.Errorf("%s = %+v, want it to name the value fast", PlacementGroupInvalid, invalid)
	}
	seen := map[string]bool{}
	for _, set := range sets {
		if seen[set.Name] {
			t.Errorf("two node sets are named %s", set.Name)
		}
		seen[set.Name] = true
	}
}

// A value that cannot be a node set name is reported naming its workers, and
// they are split as unlabeled workers are.
func TestAPlacementGroupThatIsNotANameIsReported(t *testing.T) {
	sets, found := splitWithFindings(placementGrouped(4, func(i int) string {
		if i < 2 {
			return "Not_A-Name"
		}
		return fastGroup
	}))
	invalid := findingIn(found, PlacementGroupInvalid)
	if invalid == nil || !strings.Contains(invalid.Message, "worker-000") || !strings.Contains(invalid.Message, "worker-001") {
		t.Errorf("%s = %+v, want it to name worker-000 and worker-001", PlacementGroupInvalid, invalid)
	}
	for _, set := range sets {
		if set.Name == "Not_A-Name" {
			t.Error("a node set is named after the invalid value")
		}
	}
}

// A labeled node set over the storage-node limit is drafted as it is, for
// approval to refuse with MemberTooLarge.
func TestALargePlacementGroupIsNotSplit(t *testing.T) {
	sets, _ := splitWithFindings(placementGrouped(40, func(int) string { return "big" }))
	if got := sizes(sets); got["big"] != 40 || len(got) != 1 {
		t.Errorf("sets = %v, want big of 40", got)
	}
}

// enablesFailureDomains is whether the draft for the zones given turns failure
// domains on, and the note it writes about them.
func enablesFailureDomains(t *testing.T, zones ...string) (bool, string) {
	t.Helper()
	labels := map[string]map[string]string{}
	for i, zone := range zones {
		labels[fmt.Sprintf("worker-%d", i+1)] = map[string]string{corev1.LabelTopologyZone: zone}
	}
	template, err := ClusterTemplateFor("c", zonedPlan("", labels), TemplateOptions{})
	if err != nil {
		t.Fatalf("ClusterTemplateFor: %v", err)
	}
	for _, note := range template.Notes {
		if strings.Contains(note, "enableFailureDomains") {
			return ptr.BoolFromOrFalse(template.Template.EnableFailureDomains), note
		}
	}
	return ptr.BoolFromOrFalse(template.Template.EnableFailureDomains), ""
}

// A fleet labeled into fewer domains than the stripe needs, or into
// domains of unequal size, is one the control plane refuses to activate in
// failure-domain mode, so the draft leaves the mode off and says why. A single
// shared zone yields no failure domain at all (TestASingleFailureDomainIsNone).
func TestFailureDomainsTheControlPlaneRefusesAreNotEnabled(t *testing.T) {
	for _, tc := range []struct {
		name  string
		zones []string
		want  string
	}{
		{"two zones", []string{"a", "a", "b", "b"}, "at least 3"},
		{"unequal zones", []string{"a", "a", "b", "c"}, "equal"},
	} {
		on, note := enablesFailureDomains(t, tc.zones...)
		if on {
			t.Errorf("%s: enableFailureDomains is on", tc.name)
		}
		if !strings.Contains(note, tc.want) {
			t.Errorf("%s: note = %q, want it to say %q", tc.name, note, tc.want)
		}
	}
}

func TestBalancedFailureDomainsAreEnabled(t *testing.T) {
	if on, note := enablesFailureDomains(t, "a", "a", "b", "b", "c", "c"); !on {
		t.Errorf("six workers in three zones of two: enableFailureDomains is off (%s)", note)
	}
}

// One value shared by every worker separates nothing, so it is no failure
// domain: the CSI node plugin's placeholder zone, default, is the common case,
// and any other single value is the same (#1137).
func TestASingleFailureDomainIsNone(t *testing.T) {
	for _, tc := range []struct {
		name, label, value string
	}{
		{"the CSI placeholder", "", "default"},
		{"a real zone", "", "eu-west-1a"},
		{"the run's label", "example.com/rack", "rack-1"},
	} {
		key := tc.label
		if key == "" {
			key = corev1.LabelTopologyZone
		}
		plan := zonedPlan(tc.label, map[string]map[string]string{
			"worker-1": {key: tc.value}, "worker-2": {key: tc.value}, "worker-3": {key: tc.value},
		})
		for worker, domain := range domainsByWorker(plan) {
			if domain != "" {
				t.Errorf("%s: %s's failure domain = %q, want none", tc.name, worker, domain)
			}
		}
		if plan.FailureDomains {
			t.Errorf("%s: a single domain enables failure domains", tc.name)
		}
		found := findingUnder(plan, SingleFailureDomain)
		if found == nil || !strings.Contains(found.Message, tc.value) || !strings.Contains(found.Message, key) {
			t.Errorf("%s: %s = %+v, want it to name %s=%s", tc.name, SingleFailureDomain, found, key, tc.value)
		}
		template, err := ClusterTemplateFor("c", plan, TemplateOptions{})
		if err != nil {
			t.Fatalf("%s: ClusterTemplateFor: %v", tc.name, err)
		}
		if e := template.Template.EnableFailureDomains; e != nil && *e {
			t.Errorf("%s: the template enables failure domains", tc.name)
		}
	}
}

// Workers sharing one value beside unlabeled ones are still in one domain:
// the draft declares none and reports the single domain, whose message already
// asks for at least two distinct values, rather than TopologyIncomplete.
func TestASingleFailureDomainBesideUnlabeledWorkersIsNone(t *testing.T) {
	plan := zonedPlan("", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "default"}, "worker-2": {corev1.LabelTopologyZone: "default"},
		"worker-3": nil,
	})
	if got := domainsByWorker(plan); got["worker-1"] != "" || got["worker-2"] != "" {
		t.Errorf("failure domains = %v, want none", got)
	}
	if findingUnder(plan, SingleFailureDomain) == nil {
		t.Errorf("findings = %+v, want %s", plan.Findings, SingleFailureDomain)
	}
	if found := findingUnder(plan, TopologyIncomplete); found != nil {
		t.Errorf("%s = %+v, want the single domain reported instead", TopologyIncomplete, found)
	}
}

// A growth run adds workers to a cluster whose existing nodes carry their own
// domains, so one value among the new workers is a domain of that cluster:
// every group keeps it, and the approval check counts the cluster's domains.
func TestAGrowthRunKeepsASingleFailureDomain(t *testing.T) {
	nodes := []corev1.Node{
		withLabels("worker-1", map[string]string{corev1.LabelTopologyZone: "c"}),
		withLabels("worker-2", map[string]string{corev1.LabelTopologyZone: "c"}),
	}
	run := &simplyblockv1alpha2.DiscoverSpec{ClusterRef: "existing"}
	plan := Planner{KubeNodes: KubeNodesOf(nodes)}.Plan(uniformFleet(2), run)

	for worker, domain := range domainsByWorker(plan) {
		if domain != "c" {
			t.Errorf("%s's failure domain = %q, want c, as labeled", worker, domain)
		}
	}
	if found := findingUnder(plan, SingleFailureDomain); found != nil {
		t.Errorf("%s = %+v on a growth run", SingleFailureDomain, found)
	}
}

// A worker whose value the field refuses still carries a label, so the
// finding counts only the workers whose label is a failure domain and does
// not claim every labeled worker shares the value.
func TestASingleFailureDomainBesideAnInvalidLabelSaysWhichWorkers(t *testing.T) {
	plan := zonedPlan("", map[string]map[string]string{
		"worker-1": {corev1.LabelTopologyZone: "a"}, "worker-2": {corev1.LabelTopologyZone: "a"},
		"worker-3": {corev1.LabelTopologyZone: "-bad-"},
	})
	found := findingUnder(plan, SingleFailureDomain)
	if found == nil {
		t.Fatalf("findings = %+v, want %s", plan.Findings, SingleFailureDomain)
	}
	if strings.Contains(found.Message, "every labeled worker") {
		t.Errorf("%s = %q, claims every labeled worker shares the value", SingleFailureDomain, found.Message)
	}
}
