package controlplane

import (
	"slices"
	"testing"
)

// The control plane narrows the storage MachineConfigPool's maxUnavailable when
// a cluster is activated: it reads the pool for the limit its workers
// inherited, then patches the value. Without both verbs the call is refused
// and the pool keeps its bring-up width for good.
func TestTheControlPlaneMayReadAndPatchMachineConfigPools(t *testing.T) {
	for _, verb := range []string{"get", "patch"} {
		granted := false
		for _, rule := range controlPlaneClusterRole().Rules {
			if slices.Contains(rule.APIGroups, "machineconfiguration.openshift.io") &&
				slices.Contains(rule.Resources, "machineconfigpools") &&
				slices.Contains(rule.Verbs, verb) {
				granted = true
			}
		}
		if !granted {
			t.Errorf("the control plane's role does not grant %q on machineconfigpools", verb)
		}
	}
}

// The grant stops at the pool: MachineConfigs and KubeletConfigs are written
// by the node-bootstrap Job under its own account.
func TestTheControlPlaneCannotCreateOrDeleteMachineConfigObjects(t *testing.T) {
	for _, rule := range controlPlaneClusterRole().Rules {
		if !slices.Contains(rule.APIGroups, "machineconfiguration.openshift.io") {
			continue
		}
		if len(rule.Resources) != 1 || rule.Resources[0] != "machineconfigpools" {
			t.Errorf("the machine-config rule covers %v, want machineconfigpools alone", rule.Resources)
		}
		for _, verb := range rule.Verbs {
			if verb != "get" && verb != "patch" {
				t.Errorf("the machine-config rule grants %q, want get and patch alone", verb)
			}
		}
	}
}
