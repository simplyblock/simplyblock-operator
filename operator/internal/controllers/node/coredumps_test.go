// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package node

// Whether a crash of the node's SPDK leaves a core its host keeps, as the SPDK
// launcher found the host's core_pattern when SPDK started (operator#1218):
// a node that keeps none carries the CoreDumpsNotKept problem from the day it
// starts, not from its first crash.

import (
	"encoding/json"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/problems"
)

const apport = "|/usr/share/apport/apport -p%p -s%s"

func coresPipedToApport() *subscriptions.CoreDumps {
	return &subscriptions.CoreDumps{
		Capturable: false, Code: "PipedElsewhere", CorePattern: apport, Kind: "pipe",
		Reason: "core_pattern pipes cores to /usr/share/apport/apport, which keeps them where the SPDK " +
			"container cannot read them",
	}
}

func coresKept() *subscriptions.CoreDumps {
	return &subscriptions.CoreDumps{
		Capturable: true, Code: "Captured", Kind: "path", Location: "/var/simplyblock/cores",
		CorePattern: "/var/lib/systemd/coredump/core.%e.%p.%t",
	}
}

func reportCoreDumps(api *scriptedControlPlane, d *subscriptions.CoreDumps) {
	reading := api.nodes[opsNodeID]
	reading.CoreDumps = d
	api.nodes[opsNodeID] = reading
}

func coreDumpsCondition(t *testing.T, node *simplyblockv1alpha2.StorageNode) *metav1.Condition {
	t.Helper()
	return meta.FindStatusCondition(node.Status.Conditions, problems.CoreDumpsNotKept)
}

func TestANodeWhoseHostKeepsNoCoresHasTheProblem(t *testing.T) {
	api := aControlPlane()
	reportCoreDumps(api, coresPipedToApport())
	r, c := aSteadyNode(t, api)
	settle(t, r)

	cond := coreDumpsCondition(t, nodeRead(t, c))
	if cond == nil || cond.Status != metav1.ConditionTrue || cond.Reason != "PipedElsewhere" ||
		!strings.Contains(cond.Message, "apport") || !strings.Contains(cond.Message, "no core") {
		t.Fatalf("condition = %+v, want CoreDumpsNotKept True for PipedElsewhere, saying a crash leaves no core", cond)
	}
	opened := eventsNamed(phaseEvents(r), problems.CoreDumpsNotKept)
	if len(opened) != 1 {
		t.Fatalf("%d %s events, want 1", len(opened), problems.CoreDumpsNotKept)
	}
	expectEvent(t, opened[0], "Warning "+problems.CoreDumpsNotKept, "apport")

	settle(t, r)
	if got := eventsNamed(phaseEvents(r), problems.CoreDumpsNotKept); len(got) != 0 {
		t.Errorf("events %q on a pass that changed nothing", got)
	}
}

func TestANodeThatKeepsItsCoresHasNoProblem(t *testing.T) {
	api := aControlPlane()
	reportCoreDumps(api, coresKept())
	r, c := aSteadyNode(t, api)
	settle(t, r)
	if cond := coreDumpsCondition(t, nodeRead(t, c)); cond != nil {
		t.Errorf("condition = %+v on a node whose host keeps its cores", cond)
	}
}

func TestTheProblemResolvesOnceTheHostKeepsCores(t *testing.T) {
	api := aControlPlane()
	reportCoreDumps(api, coresPipedToApport())
	r, c := aSteadyNode(t, api)
	settle(t, r)
	phaseEvents(r)

	reportCoreDumps(api, coresKept())
	settle(t, r)
	cond := coreDumpsCondition(t, nodeRead(t, c))
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != problems.ReasonResolved ||
		!strings.Contains(cond.Message, "/var/simplyblock/cores") {
		t.Fatalf("condition = %+v, want Resolved, naming where the cores are now", cond)
	}
	resolved := eventsNamed(phaseEvents(r), problems.CoreDumpsNotKept+"Resolved")
	if len(resolved) != 1 {
		t.Fatalf("%d resolved events, want 1", len(resolved))
	}
}

func TestAControlPlaneThatSaysNothingOfCoresLeavesTheProblem(t *testing.T) {
	// An older control plane, or an agent that did not answer, is not a host
	// that now keeps its cores.
	api := aControlPlane()
	reportCoreDumps(api, coresPipedToApport())
	r, c := aSteadyNode(t, api)
	settle(t, r)

	reportCoreDumps(api, nil)
	settle(t, r)
	if cond := coreDumpsCondition(t, nodeRead(t, c)); cond == nil || cond.Status != metav1.ConditionTrue {
		t.Errorf("condition = %+v, want it still open", cond)
	}
}

func TestACodeThatIsNoConditionReasonIsReplaced(t *testing.T) {
	d := coresPipedToApport()
	d.Code = "piped elsewhere!"
	api := aControlPlane()
	reportCoreDumps(api, d)
	r, c := aSteadyNode(t, api)
	settle(t, r)
	if cond := coreDumpsCondition(t, nodeRead(t, c)); cond == nil || cond.Reason != "CoresNotKept" {
		t.Errorf("condition = %+v, want the reason CoresNotKept", cond)
	}
}

func TestTheProblemIsAWarningInTheClustersRollUp(t *testing.T) {
	if got := problems.SeverityOf(problems.CoreDumpsNotKept); got != problems.SeverityWarning {
		t.Errorf("severity = %s, want Warning", got)
	}
	open := problems.Open([]problems.Source{{Kind: "StorageNode", Name: "n", Conditions: []metav1.Condition{{
		Type: problems.CoreDumpsNotKept, Status: metav1.ConditionTrue, Reason: "PipedElsewhere"}}}})
	if len(open) != 1 {
		t.Errorf("open problems = %+v, want the node's", open)
	}
}

func TestTheControlPlanesCoreDumpsDecode(t *testing.T) {
	// The shape sbcli's StorageNodeDTO.core_dumps has, listed and streamed.
	raw := `{"core_dumps": {"capturable": false, "code": "PipedElsewhere", "reason": "piped to apport",
		"core_pattern": "|/usr/share/apport/apport -p%p", "kind": "pipe", "core_limit": "unlimited",
		"location": "", "checked_at": "2026-12-18T08:00:00Z"}}`
	var reading NodeReading
	if err := json.Unmarshal([]byte(raw), &reading); err != nil {
		t.Fatal(err)
	}
	var dto subscriptions.NodeDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]*subscriptions.CoreDumps{"listed": reading.CoreDumps,
		"streamed": readingFromDTO(dto).CoreDumps} {
		if d == nil || d.Capturable || d.Code != "PipedElsewhere" || d.Reason != "piped to apport" ||
			d.CorePattern != "|/usr/share/apport/apport -p%p" {
			t.Errorf("%s core_dumps decoded as %+v", name, d)
		}
	}
}

func TestACrashThatLeftNoCoreSaysWhy(t *testing.T) {
	end := aSegfault()
	end.Core = ""
	end.CoreAnalysis = &subscriptions.CoreAnalysis{State: "missing",
		Message: "core_pattern pipes cores to /usr/share/apport/apport"}
	r, c, _ := reportingNode(t, end)

	analysis := nodeRead(t, c).Status.LastTermination.CoreAnalysis
	if analysis == nil || analysis.State != simplyblockv1alpha2.CoreAnalysisMissing ||
		!strings.Contains(analysis.Message, "apport") {
		t.Fatalf("coreAnalysis = %+v, want Missing with the launcher's reason", analysis)
	}
	missing := eventsNamed(phaseEvents(r), SpdkCoreMissing)
	if len(missing) != 1 {
		t.Fatalf("%d %s events, want 1", len(missing), SpdkCoreMissing)
	}
	expectEvent(t, missing[0], "Warning "+SpdkCoreMissing, "spdk_8080-20261209T110000Z", "apport")
}
