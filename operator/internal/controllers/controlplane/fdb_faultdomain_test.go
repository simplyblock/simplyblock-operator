// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the database's fault domain when the control plane names a
// failure-domain label.
//
// Regression: the 2026-12-29 openshift-baremetal stress run (6 workers in 3
// zones, failure_domains=3). The database's fault domain was the worker, so two
// of three storage, log and coordinator processes sat in zone fd-c on two
// different workers. Rebooting both workers of fd-c made the database
// unavailable for as long as the zone was down, and every sbctl call failed
// with FDBError 1031.

package controlplane

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// zonedControlPlane is localControlPlane whose database spreads by zone.
func zonedControlPlane() *simplyblockv1alpha2.ControlPlane {
	cp := localControlPlane()
	cp.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{
		FaultDomainLabel: corev1.LabelTopologyZone,
	}
	return cp
}

// zonedWorkers is the run's fleet: two workers in each of the given zones.
func zonedWorkers(zones ...string) []client.Object {
	out := make([]client.Object, 0, 2*len(zones))
	n := 0
	for _, zone := range zones {
		for range 2 {
			n++
			out = append(out, worker("worker-"+string(rune('0'+n)),
				map[string]string{corev1.LabelTopologyZone: zone}))
		}
	}
	return out
}

// spreadConstraint is the one topology spread constraint of a class template.
func spreadConstraint(t *testing.T, cluster *unstructured.Unstructured, class string) map[string]any {
	t.Helper()
	constraints, found, err := unstructured.NestedSlice(cluster.Object,
		"spec", "processes", class, "podTemplate", "spec", "topologySpreadConstraints")
	if err != nil || !found || len(constraints) != 1 {
		t.Fatalf("process class %s carries %d topology spread constraints (found %v, err %v), want 1",
			class, len(constraints), found, err)
	}
	return constraints[0].(map[string]any)
}

// containerEnv is the environment of a template's foundationdb container.
func containerEnv(t *testing.T, cluster *unstructured.Unstructured, class string) map[string]string {
	t.Helper()
	containers, _, _ := unstructured.NestedSlice(cluster.Object,
		"spec", "processes", class, "podTemplate", "spec", "containers")
	out := map[string]string{}
	for _, c := range containers {
		container := c.(map[string]any)
		if container["name"] != "foundationdb" {
			continue
		}
		env, _ := container["env"].([]any)
		for _, e := range env {
			entry := e.(map[string]any)
			value, _ := entry["value"].(string)
			out[entry["name"].(string)] = value
		}
	}
	return out
}

// The database's zone is the failure domain, read by each process from the
// label of the Node it runs on: FoundationDB then keeps its copies, and the
// FoundationDB operator its coordinators, in different domains.
func TestAFailureDomainLabelIsTheDatabaseFaultDomain(t *testing.T) {
	cluster := foundationDBCluster(zonedControlPlane(), fdbSpread{})

	fault, _, _ := unstructured.NestedStringMap(cluster.Object, "spec", "faultDomain")
	if fault["key"] != corev1.LabelTopologyZone {
		t.Errorf("faultDomain.key = %q, want %s", fault["key"], corev1.LabelTopologyZone)
	}
	if fault["valueFrom"] != "$NODE_LABEL_TOPOLOGY_KUBERNETES_IO_ZONE" {
		t.Errorf("faultDomain.valueFrom = %q, want the Node label's variable", fault["valueFrom"])
	}
	// A class template replaces the general one, so each says it.
	for _, class := range []string{"general", "log", "storage"} {
		if got := containerEnv(t, cluster, class)["ENABLE_NODE_WATCH"]; got != "true" {
			t.Errorf("process class %s has ENABLE_NODE_WATCH=%q, want true: without it the monitor "+
				"reads no Node label and the zone is empty", class, got)
		}
	}
}

// The variable is the monitor's: the key upper-cased with "/" and "." as "_".
func TestTheNodeLabelVariableIsTheMonitorsName(t *testing.T) {
	for label, want := range map[string]string{
		"topology.kubernetes.io/zone": "$NODE_LABEL_TOPOLOGY_KUBERNETES_IO_ZONE",
		"example.com/rack":            "$NODE_LABEL_EXAMPLE_COM_RACK",
		"rack":                        "$NODE_LABEL_RACK",
	} {
		if got := nodeLabelVariable(label); got != want {
			t.Errorf("nodeLabelVariable(%q) = %q, want %q", label, got, want)
		}
	}
}

// Reading a Node needs a cluster-wide grant, which the pods get only when the
// database is told to read one.
func TestOnlyAZonedDatabaseMayReadNodes(t *testing.T) {
	grants := func(cp *simplyblockv1alpha2.ControlPlane) (role, binding bool) {
		for _, obj := range foundationDBObjects(cp, fdbSpread{}) {
			switch o := obj.(type) {
			case *rbacv1.ClusterRole:
				if o.Name == fdbPodClusterRole {
					role = true
					if len(o.Rules) != 1 || o.Rules[0].Resources[0] != "nodes" {
						t.Errorf("ClusterRole %s grants %v, want nodes only", o.Name, o.Rules)
					}
				}
			case *rbacv1.ClusterRoleBinding:
				if o.Name == fdbPodClusterBinding {
					binding = true
					if o.Subjects[0].Name != fdbPodServiceAccount || o.Subjects[0].Namespace != testNamespace {
						t.Errorf("ClusterRoleBinding %s names %v, want the database pods' account", o.Name, o.Subjects)
					}
				}
			}
		}
		return role, binding
	}
	if role, binding := grants(zonedControlPlane()); !role || !binding {
		t.Errorf("zoned database: ClusterRole %v, binding %v, want both", role, binding)
	}
	if role, binding := grants(localControlPlane()); role || binding {
		t.Errorf("database by worker: ClusterRole %v, binding %v, want neither", role, binding)
	}
	// The finalizer removes them whether or not this spec still names a label.
	found := false
	for _, obj := range foundationDBClusterScoped() {
		if obj.GetName() == fdbPodClusterRole {
			found = true
		}
	}
	if !found {
		t.Errorf("the cluster-scoped set leaves out %s, so deleting the control plane would leak it", fdbPodClusterRole)
	}
}

// A control plane that names no label renders what it rendered before: a
// changed pod template would have the FoundationDB operator replace every pod.
func TestNoFailureDomainLabelLeavesTheTemplatesAsTheyWere(t *testing.T) {
	cluster := foundationDBCluster(localControlPlane(), fdbSpread{log: true, storage: true})

	fault, _, _ := unstructured.NestedMap(cluster.Object, "spec", "faultDomain")
	if len(fault) != 1 || fault["key"] != corev1.LabelHostname {
		t.Errorf("faultDomain = %v, want only key %s", fault, corev1.LabelHostname)
	}
	for _, class := range []string{"general", "log", "storage"} {
		if _, set := containerEnv(t, cluster, class)["ENABLE_NODE_WATCH"]; set {
			t.Errorf("process class %s watches its Node without a label to read", class)
		}
		if _, found, _ := unstructured.NestedSlice(cluster.Object,
			"spec", "processes", class, "podTemplate", "spec", "topologySpreadConstraints"); found {
			t.Errorf("process class %s carries a topology spread constraint without a label", class)
		}
	}
}

// The run's fleet: 6 workers in 3 zones. No zone may hold two of a class, and
// no worker either.
func TestADomainPerProcessKeepsEachClassOnePerDomain(t *testing.T) {
	cp := zonedControlPlane()
	spread := decide(t, cp, zonedWorkers("fd-a", "fd-b", "fd-c")...)
	if !spread.logDomain || !spread.storageDomain || !spread.log || !spread.storage {
		t.Fatalf("spread = %+v, want both classes required by worker and by domain", spread)
	}

	cluster := foundationDBCluster(cp, spread)
	for _, class := range []string{"log", "storage"} {
		c := spreadConstraint(t, cluster, class)
		if c["topologyKey"] != corev1.LabelTopologyZone || c["maxSkew"] != int64(1) ||
			c["whenUnsatisfiable"] != "DoNotSchedule" {
			t.Errorf("process class %s spreads by %v, want maxSkew 1 over the zone, DoNotSchedule", class, c)
		}
		labels, _, _ := unstructured.NestedStringMap(c, "labelSelector", "matchLabels")
		if labels[fdbProcessClassLabel] != class || labels[fdbClusterNameLabel] != ComponentFDBCluster {
			t.Errorf("process class %s selects %v, want its class within %s", class, labels, ComponentFDBCluster)
		}
		if !isRequired(t, cluster, class) {
			t.Errorf("process class %s lost its rule over workers", class)
		}
	}
}

// Fewer domains than processes, or a worker with no domain, cannot hold one
// process per domain: the spread is asked for and not required, so every pod
// is placed.
func TestTooFewDomainsOrAnUnlabeledWorkerOnlyPreferTheSpread(t *testing.T) {
	for name, nodes := range map[string][]client.Object{
		"two domains":      zonedWorkers("fd-a", "fd-b"),
		"unlabeled worker": append(zonedWorkers("fd-a", "fd-b", "fd-c"), worker("worker-x", nil)),
	} {
		t.Run(name, func(t *testing.T) {
			cp := zonedControlPlane()
			spread := decide(t, cp, nodes...)
			if spread.logDomain || spread.storageDomain {
				t.Fatalf("spread = %+v, want neither class required by domain", spread)
			}
			c := spreadConstraint(t, foundationDBCluster(cp, spread), "storage")
			if c["whenUnsatisfiable"] != "ScheduleAnyway" {
				t.Errorf("whenUnsatisfiable = %v, want ScheduleAnyway", c["whenUnsatisfiable"])
			}
		})
	}
}

// The run's placement: storage on worker-5 and worker-6 (both fd-c) and one in
// fd-b. A storage pod is recreated on the worker its volume is on, so requiring
// the spread would leave it Pending: that class keeps the preference, and the
// class that is spread gets the rule.
func TestAClassStackedInOneDomainKeepsThePreference(t *testing.T) {
	cp := zonedControlPlane()
	objects := append(zonedWorkers("fd-a", "fd-b", "fd-c"),
		fdbPod("storage-1", "storage", "worker-5"),
		fdbPod("storage-2", "storage", "worker-6"),
		fdbPod("storage-3", "storage", "worker-3"),
		fdbPod("log-1", "log", "worker-1"),
		fdbPod("log-2", "log", "worker-4"),
		fdbPod("log-3", "log", "worker-6"),
	)
	spread := decide(t, cp, objects...)
	if spread.storageDomain {
		t.Errorf("storage is required by domain while two of its pods share fd-c")
	}
	if !spread.logDomain {
		t.Errorf("log is not required by domain although it has one pod per domain")
	}
}

// A class that is required stays required: flipping it would change the pod
// template, and the FoundationDB operator replaces pods whose template changed.
func TestARequiredDomainSpreadStaysRequired(t *testing.T) {
	cp := zonedControlPlane()
	live := foundationDBCluster(cp, fdbSpread{log: true, storage: true, logDomain: true, storageDomain: true})

	// One zone's workers are gone from the fleet: two domains for three processes.
	objects := append(zonedWorkers("fd-a", "fd-b"), live)
	spread := decide(t, cp, objects...)
	if !spread.logDomain || !spread.storageDomain {
		t.Fatalf("spread = %+v, want both classes still required by domain", spread)
	}
}

// Two domains for three coordinators is not refused. The FoundationDB operator
// elects one coordinator per zone, so the domain cannot be the zone there: the
// worker stays the zone, and the pods are spread over the two domains as far
// as they go.
func TestFewerDomainsThanCoordinatorsStillDeploys(t *testing.T) {
	cp := zonedControlPlane()
	c := newClient(t, zonedWorkers("fd-a", "fd-b")...)

	if held, err := fdbFaultDomainShortfall(t.Context(), c, cp); err != nil || held != "" {
		t.Fatalf("held %q, err %v, want the install to go on with two domains", held, err)
	}
	spread, err := decideFDBSpread(t.Context(), c, cp, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !spread.zoneByWorker || spread.logDomain || spread.storageDomain {
		t.Fatalf("spread = %+v, want the worker as the zone and the domain spread preferred", spread)
	}

	cluster := foundationDBCluster(cp, spread)
	fault, _, _ := unstructured.NestedMap(cluster.Object, "spec", "faultDomain")
	if len(fault) != 1 || fault["key"] != corev1.LabelHostname {
		t.Errorf("faultDomain = %v, want only key %s", fault, corev1.LabelHostname)
	}
	for _, class := range []string{"log", "storage"} {
		constraint := spreadConstraint(t, cluster, class)
		if constraint["topologyKey"] != corev1.LabelTopologyZone || constraint["whenUnsatisfiable"] != "ScheduleAnyway" {
			t.Errorf("process class %s spreads by %v, want a preference over the zone", class, constraint)
		}
		if _, set := containerEnv(t, cluster, class)["ENABLE_NODE_WATCH"]; set {
			t.Errorf("process class %s watches its Node although the worker is the zone", class)
		}
	}
	for _, obj := range foundationDBObjects(cp, spread) {
		if obj.GetName() == fdbPodClusterRole {
			t.Errorf("the pods may read Nodes although the worker is the zone")
		}
	}

	decision, err := decideFDBFaultDomain(t.Context(), c, cp)
	if err != nil {
		t.Fatal(err)
	}
	if decision.label != corev1.LabelTopologyZone {
		t.Errorf("label = %q, want the label kept for the spread", decision.label)
	}
	if cond := decision.condition; cond.Status != metav1.ConditionFalse ||
		cond.Reason != simplyblockv1alpha2.ControlPlaneReasonFaultDomainTooFewDomains ||
		!contains(cond.Message, "2 failure domains") {
		t.Errorf("condition = %+v, want False, TooFewFailureDomains, naming the two domains", cond)
	}
}

// With a third domain the label becomes the zone, and stays it when a domain
// goes away again: neither way is the database restarted for a domain lost.
func TestADomainPerCoordinatorMakesTheLabelTheZone(t *testing.T) {
	cp := zonedControlPlane()
	byWorker := foundationDBCluster(cp, fdbSpread{zoneByWorker: true})

	spread := decide(t, cp, append(zonedWorkers("fd-a", "fd-b", "fd-c"), byWorker)...)
	if spread.zoneByWorker || !spread.logDomain || !spread.storageDomain {
		t.Fatalf("spread = %+v, want the label as the zone with three domains", spread)
	}

	zoned := foundationDBCluster(cp, spread)
	spread = decide(t, cp, append(zonedWorkers("fd-a", "fd-b"), zoned)...)
	if spread.zoneByWorker {
		t.Errorf("a database with the label as its zone went back to the worker when a domain went away")
	}
}

// A window on one worker of a domain maintains the domain, which is the zone
// FoundationDB knows the worker by, and takes roles off that worker's
// processes only: the domain's other worker stays up.
func TestAWindowOnAZonedDatabaseHoldsTheDomainAndTheWorkersOwnProcesses(t *testing.T) {
	zoned := func(name, zone string) *corev1.Node {
		node := aNode(name, name+".lab.internal")
		node.Labels[corev1.LabelTopologyZone] = zone
		return node
	}
	window := aWindowFor(drainedWorker)
	// The zone is read from the cluster as it runs, not from the spec.
	cluster := anFDBCluster(
		group("log-1", "log", "fd-c"), group("storage-1", "storage", "fd-c"), group("log-2", "log", "fd-b"),
	)
	_ = unstructured.SetNestedField(cluster.Object, corev1.LabelTopologyZone, "spec", "faultDomain", "key")
	world := []client.Object{
		zonedControlPlane(),
		zoned(drainedWorker, "fd-c"), zoned(otherWorker, "fd-c"), zoned("vm13", "fd-b"),
		anFDBPod("log-1", drainedWorker), anFDBPod("storage-1", otherWorker), anFDBPod("log-2", "vm13"),
		cluster, window,
	}
	h := newWindowHarness(t, newClient(t, world...), window)
	h.pass() // start
	h.pass() // Holding

	hm := h.current().Status.HostMaintenance
	if hm == nil || hm.Zone != "fd-c" {
		t.Fatalf("status.hostMaintenance = %+v, want the zone fd-c", hm)
	}
	if len(hm.ProcessGroups) != 1 || hm.ProcessGroups[0] != "log-1" {
		t.Errorf("processGroups = %v, want only log-1: storage-1 is on the domain's other worker", hm.ProcessGroups)
	}
}

// Two windows on two workers of one domain share its maintenance zone: the
// first to end leaves it set for the second.
func TestAZoneAnotherWindowHoldsIsNotCleared(t *testing.T) {
	until := metav1.Now()
	other := func(zone string, step opsStep, set bool) simplyblockv1alpha2.ControlPlaneOps {
		w := aWindowFor(otherWorker)
		w.Status.HostMaintenance = &simplyblockv1alpha2.HostMaintenanceStatus{Zone: zone}
		if set {
			w.Status.HostMaintenance.MaintenanceUntil = &until
		}
		w.Status.Step.State = string(step)
		return *w
	}
	for name, tc := range map[string]struct {
		other simplyblockv1alpha2.ControlPlaneOps
		held  bool
	}{
		"same zone, still away":      {other("fd-c", stepAwaitingHost, true), true},
		"same zone, leaving as well": {other("fd-c", stepLeavingMaintenance, true), false},
		"same zone, never set it":    {other("fd-c", stepHolding, false), false},
		"another zone":               {other("fd-b", stepAwaitingHost, true), false},
	} {
		got := zoneHolder([]simplyblockv1alpha2.ControlPlaneOps{tc.other}, "fd-c")
		if (got != "") != tc.held {
			t.Errorf("%s: holder = %q, want held %v", name, got, tc.held)
		}
	}
}

// The label is the user's choice and the workers have to carry it. On a
// running database a label they do not carry is refused: the database keeps
// the fault domain it runs, and the status names the workers without it.
func TestALabelTheWorkersLackIsRefusedOnARunningDatabase(t *testing.T) {
	cp := zonedControlPlane()
	live := foundationDBCluster(localControlPlane(), fdbSpread{})
	objects := append(zonedWorkers("fd-a", "fd-b", "fd-c"), worker("worker-x", nil), live)

	decision, err := decideFDBFaultDomain(t.Context(), newClient(t, objects...), cp)
	if err != nil {
		t.Fatalf("decideFDBFaultDomain: %v", err)
	}
	if decision.label != "" {
		t.Errorf("label = %q, want the worker kept as the fault domain", decision.label)
	}
	c := decision.condition
	if c == nil || c.Status != metav1.ConditionFalse ||
		c.Reason != simplyblockv1alpha2.ControlPlaneReasonFaultDomainRefused {
		t.Fatalf("condition = %+v, want FaultDomainApplied False, refused", c)
	}
	if !contains(c.Message, "worker-x") || !contains(c.Message, corev1.LabelTopologyZone) {
		t.Errorf("message = %q, want it to name the worker and the label it lacks", c.Message)
	}
	// What is rendered is what the database runs.
	rendered := foundationDBCluster(withFaultDomainLabel(cp, decision.label), fdbSpread{})
	fault, _, _ := unstructured.NestedStringMap(rendered.Object, "spec", "faultDomain")
	if fault["key"] != corev1.LabelHostname {
		t.Errorf("faultDomain.key = %q, want %s while the label is refused", fault["key"], corev1.LabelHostname)
	}
}

// Labeled workers in enough domains: the label is applied.
func TestALabelEveryWorkerCarriesIsApplied(t *testing.T) {
	cp := zonedControlPlane()
	live := foundationDBCluster(localControlPlane(), fdbSpread{})
	objects := append(zonedWorkers("fd-a", "fd-b", "fd-c"), live)

	decision, err := decideFDBFaultDomain(t.Context(), newClient(t, objects...), cp)
	if err != nil {
		t.Fatalf("decideFDBFaultDomain: %v", err)
	}
	if decision.label != corev1.LabelTopologyZone || decision.condition.Status != metav1.ConditionTrue {
		t.Errorf("decision = %q %+v, want the label applied", decision.label, decision.condition)
	}
}

// A database that already runs by the label keeps it when an unlabeled worker
// joins: going back would restart every process. The status says so, and no
// process is placed on that worker.
func TestALabelInUseIsKeptWhenAWorkerWithoutItJoins(t *testing.T) {
	cp := zonedControlPlane()
	live := foundationDBCluster(cp, fdbSpread{})
	objects := append(zonedWorkers("fd-a", "fd-b", "fd-c"), worker("worker-x", nil), live)

	decision, err := decideFDBFaultDomain(t.Context(), newClient(t, objects...), cp)
	if err != nil {
		t.Fatalf("decideFDBFaultDomain: %v", err)
	}
	if decision.label != corev1.LabelTopologyZone {
		t.Errorf("label = %q, want the label in use kept", decision.label)
	}
	if c := decision.condition; c.Status != metav1.ConditionFalse ||
		c.Reason != simplyblockv1alpha2.ControlPlaneReasonFaultDomainUnsupported {
		t.Errorf("condition = %+v, want False, unsupported", c)
	}
	for _, class := range []string{"general", "log", "storage"} {
		expressions, found, _ := unstructured.NestedSlice(live.Object, "spec", "processes", class,
			"podTemplate", "spec", "affinity", "nodeAffinity",
			"requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
		if !found || len(expressions) != 1 {
			t.Fatalf("process class %s may run on a worker without the label", class)
		}
		match := expressions[0].(map[string]any)["matchExpressions"].([]any)[0].(map[string]any)
		if match["key"] != corev1.LabelTopologyZone || match["operator"] != "Exists" {
			t.Errorf("process class %s requires %v, want the label to exist", class, match)
		}
	}
}

// No label asked for: nothing is decided and nothing is written to status.
func TestNoLabelWritesNoFaultDomainCondition(t *testing.T) {
	decision, err := decideFDBFaultDomain(t.Context(), newClient(t, workers(3)...), localControlPlane())
	if err != nil || decision.label != "" || decision.condition != nil {
		t.Errorf("decision = %+v, err %v, want nothing", decision, err)
	}
	// A label that was set and then removed leaves no condition behind. Seen
	// live 2026-12-30: FaultDomainApplied stayed False after the field was unset.
	stale := decision.staleConditions()
	if len(stale) != 1 || stale[0] != simplyblockv1alpha2.ControlPlaneConditionFaultDomainApplied {
		t.Errorf("staleConditions = %v, want FaultDomainApplied removed", stale)
	}
	zoned, err := decideFDBFaultDomain(t.Context(),
		newClient(t, zonedWorkers("fd-a", "fd-b", "fd-c")...), zonedControlPlane())
	if err != nil || len(zoned.staleConditions()) != 0 {
		t.Errorf("a label in the spec removes %v, err %v, want nothing removed", zoned.staleConditions(), err)
	}
}

// A refusal is not final: every pass decides again, so labeling the worker is
// all it takes. The install's held step and steady state both run on a timer.
func TestARefusedLabelIsAppliedOnceTheWorkerIsLabeled(t *testing.T) {
	cp := zonedControlPlane()
	late := worker("worker-x", nil)
	c := newClient(t, append(zonedWorkers("fd-a", "fd-b", "fd-c"), late)...)

	if held, err := fdbFaultDomainShortfall(t.Context(), c, cp); err != nil || held == "" {
		t.Fatalf("held %q, err %v, want the install held on worker-x", held, err)
	}
	decision, err := decideFDBFaultDomain(t.Context(), c, cp)
	if err != nil || decision.label != "" {
		t.Fatalf("label %q, err %v, want the label refused", decision.label, err)
	}

	late.Labels = map[string]string{corev1.LabelTopologyZone: "fd-a"}
	if err := c.Update(t.Context(), late); err != nil {
		t.Fatal(err)
	}

	if held, err := fdbFaultDomainShortfall(t.Context(), c, cp); err != nil || held != "" {
		t.Errorf("held %q, err %v, want the install to go on", held, err)
	}
	decision, err = decideFDBFaultDomain(t.Context(), c, cp)
	if err != nil || decision.label != corev1.LabelTopologyZone ||
		decision.condition.Status != metav1.ConditionTrue {
		t.Errorf("decision = %q %+v, err %v, want the label applied", decision.label, decision.condition, err)
	}
}
