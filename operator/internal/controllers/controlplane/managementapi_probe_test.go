// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controlplane

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/utils/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func webAPIProbeOf(t *testing.T, tls simplyblockv1alpha2.ControlPlaneTLS) *corev1.Probe {
	t.Helper()
	probe := webAPIDeployment(aLocalControlPlane(tls)).Spec.Template.Spec.Containers[0].ReadinessProbe
	if probe == nil {
		t.Fatal("the management API has no readiness probe, so the Service routes to pods that do not listen yet")
	}
	return probe
}

func webAPILivenessProbeOf(t *testing.T, tls simplyblockv1alpha2.ControlPlaneTLS) *corev1.Probe {
	t.Helper()
	probe := webAPIDeployment(aLocalControlPlane(tls)).Spec.Template.Spec.Containers[0].LivenessProbe
	if probe == nil {
		t.Fatal("the management API has no liveness probe, so a hung process is never restarted")
	}
	return probe
}

// Regression: the readiness probe asked the v1 API's combined listen-and-reach
// endpoint. v2 splits that into /_meta/health (the process answers) and
// /_meta/ready (it can reach the database), and the probes below pin each to
// its own.
//
// Under mutual TLS the kubelet has no certificate to present, so the probe runs
// in the container and presents the pod's own.
func TestWebAPIReadinessUnderMutualTLSPresentsThePodCertificate(t *testing.T) {
	probe := webAPIProbeOf(t, simplyblockv1alpha2.ControlPlaneTLS{})

	if probe.Exec == nil {
		t.Fatalf("the probe is %+v; the kubelet cannot pass a client certificate", probe.ProbeHandler)
	}
	command := strings.Join(probe.Exec.Command, " ")
	for _, want := range []string{
		"--fail",
		"--cert " + tlsMountPath + "/tls.crt",
		"--key " + tlsMountPath + "/tls.key",
		"https://127.0.0.1:5000" + webAPIReadyPath,
	} {
		if !strings.Contains(command, want) {
			t.Errorf("probe command %q lacks %q", command, want)
		}
	}
	if !slices.Contains(probe.Exec.Command, "--max-time") {
		t.Errorf("probe command %q has no time limit of its own", command)
	}
}

// TLS without client certificates and plaintext leave the probe to the kubelet,
// on the scheme the API serves.
func TestWebAPIReadinessWithoutMutualTLSIsAnHTTPGet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tls    simplyblockv1alpha2.ControlPlaneTLS
		scheme corev1.URIScheme
	}{
		{"tls", simplyblockv1alpha2.ControlPlaneTLS{EnableMutualTLS: ptr.To(false)}, corev1.URISchemeHTTPS},
		{"plaintext", simplyblockv1alpha2.ControlPlaneTLS{EnableTLS: ptr.To(false)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := webAPIProbeOf(t, tc.tls)
			get := probe.HTTPGet
			if get == nil {
				t.Fatalf("the probe is %+v, not an HTTP GET", probe.ProbeHandler)
			}
			if get.Path != webAPIReadyPath || get.Port.IntValue() != webAPIPort || get.Scheme != tc.scheme {
				t.Errorf("the probe asks %s %s:%d, want %s %s:%d",
					get.Scheme, get.Path, get.Port.IntValue(), tc.scheme, webAPIReadyPath, webAPIPort)
			}
		})
	}
}

// The liveness probe asks only whether the process answers, so a FoundationDB
// outage that the readiness probe is right to take the pod out of the Service
// for must not also restart it. It is the same transport switch as readiness,
// aimed at the endpoint that does not touch the database.
func TestWebAPILivenessUnderMutualTLSPresentsThePodCertificate(t *testing.T) {
	probe := webAPILivenessProbeOf(t, simplyblockv1alpha2.ControlPlaneTLS{})

	if probe.Exec == nil {
		t.Fatalf("the probe is %+v; the kubelet cannot pass a client certificate", probe.ProbeHandler)
	}
	command := strings.Join(probe.Exec.Command, " ")
	if !strings.Contains(command, "https://127.0.0.1:5000"+webAPIHealthPath) {
		t.Errorf("probe command %q does not ask %s", command, webAPIHealthPath)
	}
}

func TestWebAPILivenessWithoutMutualTLSIsAnHTTPGet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tls    simplyblockv1alpha2.ControlPlaneTLS
		scheme corev1.URIScheme
	}{
		{"tls", simplyblockv1alpha2.ControlPlaneTLS{EnableMutualTLS: ptr.To(false)}, corev1.URISchemeHTTPS},
		{"plaintext", simplyblockv1alpha2.ControlPlaneTLS{EnableTLS: ptr.To(false)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := webAPILivenessProbeOf(t, tc.tls)
			get := probe.HTTPGet
			if get == nil {
				t.Fatalf("the probe is %+v, not an HTTP GET", probe.ProbeHandler)
			}
			if get.Path != webAPIHealthPath || get.Port.IntValue() != webAPIPort || get.Scheme != tc.scheme {
				t.Errorf("the probe asks %s %s:%d, want %s %s:%d",
					get.Scheme, get.Path, get.Port.IntValue(), tc.scheme, webAPIHealthPath, webAPIPort)
			}
		})
	}
}

// A FoundationDB stall of up to half a minute must not take every replica out
// of the Service at once.
func TestWebAPIReadinessToleratesABriefDatabaseStall(t *testing.T) {
	probe := webAPIProbeOf(t, simplyblockv1alpha2.ControlPlaneTLS{})
	if stall := probe.FailureThreshold * probe.PeriodSeconds; stall < 30 {
		t.Errorf("a database stall of %ds takes every replica out of the Service", stall)
	}
	if probe.TimeoutSeconds >= probe.PeriodSeconds {
		t.Errorf("the probe timeout (%ds) is not shorter than its period (%ds)", probe.TimeoutSeconds, probe.PeriodSeconds)
	}
}

// A stopping pod keeps serving until its endpoint is gone everywhere, and has
// time left afterward to finish.
func TestWebAPIKeepsServingWhileItIsRemovedFromTheService(t *testing.T) {
	spec := webAPIDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec
	hook := spec.Containers[0].Lifecycle
	if hook == nil || hook.PreStop == nil || hook.PreStop.Exec == nil {
		t.Fatal("the management API stops the moment it is told to, before the Service has dropped it")
	}
	if got := strings.Join(hook.PreStop.Exec.Command, " "); got != "sleep 10" {
		t.Errorf("preStop runs %q, want sleep 10", got)
	}
	if spec.TerminationGracePeriodSeconds == nil || *spec.TerminationGracePeriodSeconds <= 10 {
		t.Errorf("the grace period %v leaves no time after the preStop sleep", spec.TerminationGracePeriodSeconds)
	}
}

// A drain takes one management API pod at a time.
func TestWebAPIDisruptionBudgetAllowsOnePodAtATime(t *testing.T) {
	cp := aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})
	var budget *policyv1.PodDisruptionBudget
	for _, obj := range managementAPIObjects(cp) {
		if b, ok := obj.(*policyv1.PodDisruptionBudget); ok && b.Name == ComponentWebAPI {
			budget = b
		}
	}
	if budget == nil {
		t.Fatal("the management API has no PodDisruptionBudget")
	}
	if budget.Spec.MaxUnavailable == nil || budget.Spec.MaxUnavailable.IntValue() != 1 {
		t.Errorf("the budget allows %v unavailable, want 1", budget.Spec.MaxUnavailable)
	}
	if got := budget.Spec.Selector.MatchLabels[appLabel]; got != ComponentWebAPI {
		t.Errorf("the budget selects %q", got)
	}
}

// Regression: 2026-12-01-restart-orphaned-by-roll. The management API runs a
// storage node's shutdown and restart on a thread of its own and waits for it
// when it stops, for as long as it is told to and the kubelet lets it. Twenty
// seconds after the preStop sleep ended a restart that takes three quarters of
// a minute, and left the node in_restart with nothing working on it.
func TestAStoppingManagementAPIPodHasTimeToFinishANodeRestart(t *testing.T) {
	spec := webAPIDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec

	var told string
	for _, e := range spec.Containers[0].Env {
		if e.Name == "SB_OPERATION_WAIT_SECONDS" {
			told = e.Value
		}
	}
	wait, err := strconv.Atoi(told)
	if err != nil {
		t.Fatalf("the management API is told to wait %q for its operations, want a number of seconds", told)
	}
	if wait < 240 {
		t.Errorf("the management API waits %d s for its operations; a node's restart can take minutes", wait)
	}
	if spec.TerminationGracePeriodSeconds == nil {
		t.Fatal("the pod states no grace period, so the kubelet ends the wait after thirty seconds")
	}
	// The preStop sleep comes off the grace period first, and the server needs
	// a moment of its own on either side of the wait. The sleep is read off
	// the pod as the wait is, so a sleep that grows without the grace period
	// is seen here.
	hook := spec.Containers[0].Lifecycle
	if hook == nil || hook.PreStop == nil || hook.PreStop.Exec == nil {
		t.Fatal("the management API has no preStop hook to read the sleep from")
	}
	command := hook.PreStop.Exec.Command
	if len(command) != 2 || command[0] != "sleep" {
		t.Fatalf("preStop runs %q, want a sleep of a number of seconds", strings.Join(command, " "))
	}
	sleep, err := strconv.Atoi(command[1])
	if err != nil {
		t.Fatalf("preStop sleeps %q, want a number of seconds", command[1])
	}
	if left := int(*spec.TerminationGracePeriodSeconds) - sleep - wait; left < 10 {
		t.Errorf("a grace period of %d s leaves %d s beside the %d s preStop sleep and the %d s wait; "+
			"the kubelet ends the wait before the management API does",
			*spec.TerminationGracePeriodSeconds, left, sleep, wait)
	}
}

// The server closes its open connections for a bounded time before it waits
// for its operations, and that time comes off the grace period too. It is
// handed to the management API, as the wait is, so the pod's grace period is
// sized from the numbers the API runs with and not from its defaults.
func TestAStoppingManagementAPIPodIsToldItsConnectionDrain(t *testing.T) {
	spec := webAPIDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec

	seconds := map[string]int{}
	for _, e := range spec.Containers[0].Env {
		if e.Name == "SB_OPERATION_WAIT_SECONDS" || e.Name == "SB_CONNECTION_DRAIN_SECONDS" {
			value, err := strconv.Atoi(e.Value)
			if err != nil {
				t.Fatalf("%s is %q, want a number of seconds", e.Name, e.Value)
			}
			seconds[e.Name] = value
		}
	}
	drain, told := seconds["SB_CONNECTION_DRAIN_SECONDS"]
	if !told {
		t.Fatal("the management API is not told how long to close its connections for")
	}
	sleep, err := strconv.Atoi(spec.Containers[0].Lifecycle.PreStop.Exec.Command[1])
	if err != nil {
		t.Fatal(err)
	}
	used := sleep + drain + seconds["SB_OPERATION_WAIT_SECONDS"]
	if left := int(*spec.TerminationGracePeriodSeconds) - used; left < 5 {
		t.Errorf("the sleep, the connection drain, and the wait take %d s of a grace period of %d s, "+
			"which leaves the process %d s to exit", used, *spec.TerminationGracePeriodSeconds, left)
	}
}

// A roll of the management API takes a replica's whole grace period per
// replica where its pods cannot share a host and there is no host to spare:
// the replacement waits for the pod it replaces, and that pod is finishing the
// operations it started. The grace period went from thirty seconds to five
// minutes, and the steps that wait for a roll have to have been sized for it.
// Restarting is not one of them: it writes the restart stamps and ends.
func TestTheStepsThatWaitForARollOfTheAPICoverItsGracePeriod(t *testing.T) {
	spec := webAPIDeployment(aLocalControlPlane(simplyblockv1alpha2.ControlPlaneTLS{})).Spec.Template.Spec
	if spec.TerminationGracePeriodSeconds == nil {
		t.Fatal("the pod states no grace period")
	}
	grace := time.Duration(*spec.TerminationGracePeriodSeconds) * time.Second
	if perReplica := webAPIRollBudget(1); perReplica < grace+time.Minute {
		t.Errorf("a roll is budgeted %s per replica; the pod's grace period alone is %s", perReplica, grace)
	}

	// What a control plane runs when it states no number of replicas.
	worst := webAPIRollBudget(apiReplicas(nil))
	for step, budget := range map[string]time.Duration{
		"Awaiting": awaitingOpsDeadline, "Verifying": verifyingDeadline,
	} {
		if budget < worst {
			t.Errorf("%s gives a roll %s; the default replicas can take %s to be replaced", step, budget, worst)
		}
	}
}
