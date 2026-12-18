package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/simplyblock/atlas/kube"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

func aMigrateWorker(name, address string, ready bool) *corev1.Node {
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Addresses:  []corev1.NodeAddress{{Type: corev1.NodeInternalIP, Address: address}},
			Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
		},
	}
}

func aMigration() *simplyblockv1alpha1.StorageNodeOps {
	ops := newTestStorageNodeOps(opsTestOpsName, opsTestNS, "sn-1", utils.NodeActionMigrate)
	ops.Spec.TargetWorkerNode = "worker-2"
	ops.Status.Phase = simplyblockv1alpha1.StorageNodeOpsPhaseRunning
	ops.Status.SubPhase = simplyblockv1alpha1.StorageNodeOpsSubPhaseRestarting
	return ops
}

func aSetOn(workers ...string) *simplyblockv1alpha1.StorageNodeSet {
	sns := newTestStorageNodeSet("sns", opsTestNS, opsTestCluster)
	sns.Spec.WorkerNodes = workers
	return sns
}

// A target whose name begins like a worker of the cluster, the one the node
// leaves included, cannot be told from it by the host name the control plane
// reports, so it is refused before anything is written to it.
func TestMigrateTargetSharingAHostnameIsRefused(t *testing.T) {
	target := aMigrateWorker("vm12.site-b", "10.0.0.9", true)
	check := checkMigrateTarget(aMigration(), aSetOn("vm13.site-a"), target,
		[]string{"vm12.site-a", "vm13.site-a"}, time.Now())
	if !strings.Contains(check.fatal, "vm12.site-a") {
		t.Fatalf("check = %+v, want a refusal naming vm12.site-a", check)
	}

	check = checkMigrateTarget(aMigration(), aSetOn("vm13.site-a"), target,
		[]string{"vm11.site-a", "vm13.site-a"}, time.Now())
	if check.fatal != "" || check.wait != "" {
		t.Fatalf("check = %+v, want the target accepted", check)
	}
}

// A target that is not Ready is waited on only while it is rebooting into the
// storage plane this migration put it in.
func TestMigrateTargetNotReady(t *testing.T) {
	labeled := func() *corev1.Node {
		node := aMigrateWorker("worker-2", "10.0.0.2", false)
		node.Labels = map[string]string{kube.LabelStorageNodeSet: "sns"}
		return node
	}
	started := func(ago time.Duration) *simplyblockv1alpha1.StorageNodeOps {
		ops := aMigration()
		ops.Status.StartedAt = &metav1.Time{Time: time.Now().Add(-ago)}
		return ops
	}
	workers := []string{"worker-1"}

	if check := checkMigrateTarget(started(time.Minute), aSetOn("worker-1"),
		aMigrateWorker("worker-2", "10.0.0.2", false), workers, time.Now()); check.fatal == "" {
		t.Errorf("not labeled: check = %+v, want a refusal", check)
	}
	if check := checkMigrateTarget(started(time.Minute), aSetOn("worker-1"),
		labeled(), workers, time.Now()); check.wait == "" || check.fatal != "" {
		t.Errorf("labeled by this migration: check = %+v, want a wait", check)
	}
	if check := checkMigrateTarget(started(time.Hour), aSetOn("worker-1"),
		labeled(), workers, time.Now()); check.fatal == "" {
		t.Errorf("not Ready past the budget: check = %+v, want a refusal", check)
	}
	if check := checkMigrateTarget(started(time.Minute), aSetOn("worker-1", "worker-2"),
		labeled(), workers, time.Now()); !strings.Contains(check.fatal, "already hosts") {
		t.Errorf("hosts a node of the cluster: check = %+v, want a refusal", check)
	}
}

// On OpenShift the target is ready for the restart only once it runs the
// machine configuration the cluster's storage workers run.
func TestMigrateTargetConfigured(t *testing.T) {
	configured := func(name, current, desired, state string) *corev1.Node {
		node := aMigrateWorker(name, "10.0.0.1", true)
		node.Annotations = map[string]string{
			machineConfigCurrent: current, machineConfigDesired: desired, machineConfigState: state,
		}
		return node
	}
	peer := configured("worker-1", "rendered-storage", "rendered-storage", "Done")
	r := newOpsReconciler(t, peer)
	sns := aSetOn("worker-1")

	for name, tc := range map[string]struct {
		target *corev1.Node
		want   bool
	}{
		"not on OpenShift":          {aMigrateWorker("worker-2", "10.0.0.2", true), true},
		"still on its old config":   {configured("worker-2", "rendered-worker", "rendered-worker", "Done"), false},
		"rolling the new config":    {configured("worker-2", "rendered-worker", "rendered-storage", "Working"), false},
		"on the storage config now": {configured("worker-2", "rendered-storage", "rendered-storage", "Done"), true},
	} {
		got, err := r.targetConfigured(context.Background(), sns, tc.target)
		if err != nil || got != tc.want {
			t.Errorf("%s: configured = %v, err = %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestOnWorker(t *testing.T) {
	worker := aMigrateWorker("vm02.simplyblock", "10.0.0.2", true)
	for name, tc := range map[string]struct {
		placement nodePlacement
		want      bool
	}{
		"its address":                   {nodePlacement{ManagementIP: "10.0.0.2"}, true},
		"its short name with a port":    {nodePlacement{ManagementIP: "172.16.0.2", Hostname: "vm02_5000"}, true},
		"another worker's address":      {nodePlacement{ManagementIP: "10.0.0.1", Hostname: "vm01"}, false},
		"another worker's name":         {nodePlacement{ManagementIP: "172.16.0.1", Hostname: "vm01.simplyblock"}, false},
		"neither address nor host name": {nodePlacement{}, false},
	} {
		if got := onWorker(tc.placement, worker); got != tc.want {
			t.Errorf("%s: onWorker = %v, want %v", name, got, tc.want)
		}
	}
}

// A node that came back online on the host it left is not promoted, and the
// operation fails instead of reporting a relocation that did not happen.
func TestMigrateNodeBackOnItsOldHostIsNotPromoted(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want simplyblockv1alpha1.StorageNodeOpsSubPhase
	}{
		"back on the worker it left": {
			`{"status":"online","mgmt_ip":"10.0.0.1","hostname":"worker-1_5000"}`, ""},
		"on the target": {
			`{"status":"online","mgmt_ip":"10.0.0.2","hostname":"worker-2_5000"}`,
			simplyblockv1alpha1.StorageNodeOpsSubPhasePromoting},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			sn := newTestStorageNode("sn-1", opsTestNS, "sns", "worker-1", opsTestNodeUUID)
			ops := aMigration()
			r := newOpsReconciler(t, sn, ops,
				aMigrateWorker("worker-1", "10.0.0.1", true), aMigrateWorker("worker-2", "10.0.0.2", true))

			if _, err := r.migrateAwaitOnline(context.Background(), ops, "worker-2", "cluster-uuid",
				opsTestNodeUUID, webapi.NewClient(srv.URL)); err != nil {
				t.Fatalf("migrateAwaitOnline: %v", err)
			}

			var updated simplyblockv1alpha1.StorageNodeOps
			if err := r.Get(context.Background(),
				types.NamespacedName{Name: opsTestOpsName, Namespace: opsTestNS}, &updated); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if updated.Status.Phase != simplyblockv1alpha1.StorageNodeOpsPhaseFailed {
					t.Errorf("phase = %q, want Failed", updated.Status.Phase)
				}
				if updated.Status.SubPhase == simplyblockv1alpha1.StorageNodeOpsSubPhasePromoting {
					t.Error("the node was sent on to Promoting")
				}
				return
			}
			if updated.Status.SubPhase != tc.want {
				t.Errorf("sub-phase = %q, want %q", updated.Status.SubPhase, tc.want)
			}
		})
	}
}
