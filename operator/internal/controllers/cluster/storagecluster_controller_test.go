// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the StorageCluster reconciler: the creation machine, the three
// routes into adoption, the steady-state reading, and deletion.
//
// Creating a backend cluster is not idempotent, so the property worth most
// here is that one object produces one cluster whatever order the passes
// arrive in. The claim that makes that true is an optimistic-lock patch, and a
// fake client honors resourceVersion, so the 409 path is provable without a
// real apiserver.
//
// The other property with teeth is deletion: a control plane that refuses the
// delete must leave the finalizer in place, because removing it orphans a
// cluster with data on it and nothing in Kubernetes will ever name it again.

package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	atlascp "github.com/simplyblock/atlas/controlplane"
	"github.com/simplyblock/atlas/ptr"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

func newClusterReconciler(
	t *testing.T, api *fakeControlPlane, rec *recorder, objects ...client.Object,
) *StorageClusterReconciler {
	t.Helper()
	if api != nil {
		api.t = t
	}
	return &StorageClusterReconciler{
		Client:    newClient(t, objects...),
		Scheme:    testScheme(t),
		Recorder:  rec,
		API:       api,
		Namespace: testNamespace,
	}
}

// reconcileCluster runs n passes and returns the cluster as it stands
// afterward. The creation machine advances one step per pass, so a test that
// wants a created cluster says how many that took.
func reconcileCluster(
	t *testing.T, r *StorageClusterReconciler, n int,
) *simplyblockv1alpha2.StorageCluster {
	t.Helper()
	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testClusterName}
	for i := 0; i < n; i++ {
		if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatalf("Reconcile pass %d: %v", i+1, err)
		}
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, key, &cluster); err != nil {
		t.Fatalf("read the cluster back: %v", err)
	}
	return &cluster
}

// newUncreatedCluster is a cluster object with no backend cluster behind it,
// which is where the creation machine starts.
func newUncreatedCluster(
	mutate ...func(*simplyblockv1alpha2.StorageCluster),
) *simplyblockv1alpha2.StorageCluster {
	c := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Status = simplyblockv1alpha2.StorageClusterStatus{}
	})
	for _, m := range mutate {
		m(c)
	}
	return c
}

// ---------------------------------------------------------------------------
// Creation
// ---------------------------------------------------------------------------

func TestACreatedClusterReachesSteadyState(t *testing.T) {
	api := &fakeControlPlane{
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			reading := activeCluster()
			reading.Secret = testClusterSecret
			return reading, nil
		},
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	r := newClusterReconciler(t, api, &recorder{}, newUncreatedCluster())

	cluster := reconcileCluster(t, r, 6)
	if cluster.Status.UUID != testClusterUUID {
		t.Fatalf("status.uuid = %q, want the cluster the control plane made", cluster.Status.UUID)
	}
	if cluster.Status.Phase != simplyblockv1alpha2.StorageClusterPhaseOnline {
		t.Errorf("phase = %q, want Online", cluster.Status.Phase)
	}
	if cluster.Status.ErasureCodingScheme != "2x1" {
		t.Errorf("erasureCodingScheme = %q, want 2x1", cluster.Status.ErasureCodingScheme)
	}
	if !cluster.Status.Configured {
		t.Error("status.configured is false on a created cluster")
	}
	if api.createCalls != 1 {
		t.Errorf("the control plane was asked to create %d clusters, want 1", api.createCalls)
	}

	// The CSI driver's aggregate entry is what lets it reach the cluster at
	// all, so a created cluster that is not in it is a cluster no volume can
	// be provisioned from.
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: testNamespace, Name: csiCredentialsSecret}
	if err := r.Get(context.Background(), key, &secret); err != nil {
		t.Fatalf("the CSI credentials secret was not written: %v", err)
	}
	if len(secret.Data["secret.json"]) == 0 {
		t.Error("the CSI credentials secret carries no entry")
	}
}

// The CSI driver dials ClusterEndpoint directly rather than through this
// reconciler, so a control plane a ControlPlane.spec.source.managed points at
// elsewhere needs that entry to carry the endpoint this reconciler actually
// resolved, not a hardcoded address that only resolves inside its own
// cluster.
func TestCSICredentialsCarryTheControlPlanesResolvedEndpoint(t *testing.T) {
	const hubEndpoint = "http://simplyblock-webappapi.hub.example:31500"
	api := &fakeControlPlane{
		endpoint: hubEndpoint,
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			reading := activeCluster()
			reading.Secret = testClusterSecret
			return reading, nil
		},
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	r := newClusterReconciler(t, api, &recorder{}, newUncreatedCluster())
	reconcileCluster(t, r, 6)

	var secret corev1.Secret
	key := types.NamespacedName{Namespace: testNamespace, Name: csiCredentialsSecret}
	if err := r.Get(context.Background(), key, &secret); err != nil {
		t.Fatalf("read the CSI credentials secret: %v", err)
	}
	var creds CSICredentials
	if err := json.Unmarshal(secret.Data["secret.json"], &creds); err != nil {
		t.Fatalf("unmarshal secret.json: %v", err)
	}
	if len(creds.Clusters) != 1 {
		t.Fatalf("clusters = %d entries, want 1", len(creds.Clusters))
	}
	if got := creds.Clusters[0].ClusterEndpoint; got != hubEndpoint {
		t.Errorf("clusterEndpoint = %q, want the resolved endpoint %q", got, hubEndpoint)
	}
}

// spec.deviceClass is the CRD's spelling of what sbcli's cluster-create wire
// format calls `device_mode`, so the two must map onto each other rather than
// the field simply passing through unmapped.
func TestCreationParamsMapDeviceClassToTheWireDeviceMode(t *testing.T) {
	tests := []struct {
		name    string
		class   simplyblockv1alpha2.StorageClusterDeviceClass
		wantAPI string
	}{
		{"defaulted NVMe", "", "nvme"},
		{"explicit NVMe", simplyblockv1alpha2.StorageClusterDeviceClassNVMe, "nvme"},
		{"LogicalBlock", simplyblockv1alpha2.StorageClusterDeviceClassLogicalBlock, "lblk"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotParams atlascp.CreateClusterParams
			api := &fakeControlPlane{
				create: func(params atlascp.CreateClusterParams) (atlascp.Cluster, error) {
					gotParams = params
					reading := activeCluster()
					reading.Secret = testClusterSecret
					return reading, nil
				},
				cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
			}
			cluster := newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.DeviceClass = tt.class
			})
			r := newClusterReconciler(t, api, &recorder{}, cluster)

			reconcileCluster(t, r, 6)

			if gotParams.DeviceMode != tt.wantAPI {
				t.Errorf("device_mode = %q, want %q", gotParams.DeviceMode, tt.wantAPI)
			}
		})
	}
}

// The claim is the mutex. It is an optimistic-lock patch, so a second
// reconciler holding a stale copy of the object is refused and backs off
// rather than posting a second cluster.
func TestAStaleReconcilerCannotClaimTheCreationTwice(t *testing.T) {
	api := &fakeControlPlane{
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			// A creation response carries the secret the control plane just
			// minted for the cluster. Only the list response omits it.
			reading := activeCluster()
			reading.Secret = testClusterSecret
			return reading, nil
		},
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	r := newClusterReconciler(t, api, &recorder{}, newUncreatedCluster())
	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testClusterName}

	// A reconciler that read the object before anybody claimed it.
	var stale simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, key, &stale); err != nil {
		t.Fatalf("read the cluster: %v", err)
	}

	// Somebody else claims it.
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// The stale reconciler's claim is refused as a back-off rather than as an
	// error: a 409 means somebody else owns the creation, and that is an
	// outcome rather than a failure.
	result, err := r.claim(ctx, &stale)
	if err != nil {
		t.Fatalf("a refused claim returned an error: %v", err)
	}
	if result.RequeueAfter == 0 {
		t.Error("a refused claim did not back off")
	}
	if api.createCalls != 0 {
		t.Errorf("a refused claim posted %d clusters", api.createCalls)
	}
}

// A control plane that is not ready holds the machine at CheckingControlPlane
// and says so, rather than posting into a backend that cannot accept it.
func TestAControlPlaneThatIsNotReadyHoldsTheCreation(t *testing.T) {
	api := &fakeControlPlane{ready: func() error { return errors.New("fdb is not up") }}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newUncreatedCluster())

	cluster := reconcileCluster(t, r, 4)
	if got := cluster.Status.Step.State; got != string(
		simplyblockv1alpha2.StorageClusterStepCheckingControlPlane) {
		t.Errorf("step = %q, want the machine holding at CheckingControlPlane", got)
	}
	if api.createCalls != 0 {
		t.Errorf("a cluster was posted into a control plane that is not ready")
	}
	if !rec.has(FDBNotReady) {
		t.Error("a control plane that is not ready emitted no FDBNotReady")
	}
}

// The first route into adoption: the Secret that migrates a Helm deployment.
// Nothing is posted, and the cluster the Secret names is taken over.
func TestAnUpgradeSecretAdoptsRatherThanCreating(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(id string) (atlascp.Cluster, error) {
			if id != testClusterUUID {
				t.Errorf("the upgrade secret's cluster was not read, %q was", id)
			}
			return activeCluster(), nil
		},
	}
	upgrade := &corev1.Secret{
		ObjectMeta: objectMeta("simplyblock-" + testClusterName + "-upgrade"),
		Data: map[string][]byte{
			"uuid":   []byte(testClusterUUID),
			"secret": []byte(testClusterSecret),
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newUncreatedCluster(), upgrade)

	cluster := reconcileCluster(t, r, 6)
	if cluster.Status.UUID != testClusterUUID {
		t.Fatalf("status.uuid = %q, want the adopted cluster (step %q, message %q)",
			cluster.Status.UUID, cluster.Status.Step.State, cluster.Status.Message)
	}
	if api.createCalls != 0 {
		t.Errorf("an adoption posted %d clusters", api.createCalls)
	}
	if !rec.has(ClusterAdopted) {
		t.Error("an adoption emitted no ClusterAdopted, so it is indistinguishable from a creation")
	}
}

// An adopted cluster's control plane may be a ControlPlane.spec.source.managed
// one, on a different Kubernetes cluster, where a Kubernetes TokenReview of
// this operator's own service-account token can never succeed. The read that
// confirms the adoption must authenticate as the cluster itself instead,
// using the secret the upgrade Secret names.
func TestAnUpgradeSecretAuthenticatesTheAdoptionReadAsTheAdoptedCluster(t *testing.T) {
	// Every Cluster() call across the run is checked, not just the last: a
	// later, correctly authenticated steady-state read would otherwise
	// overwrite a single captured value and hide a regression in the
	// adoption read specifically.
	var calls []struct {
		token string
		ok    bool
	}
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) {
			return activeCluster(), nil
		},
		clusterCtx: func(ctx context.Context) {
			token, ok := webapi.BearerTokenFromContext(ctx)
			calls = append(calls, struct {
				token string
				ok    bool
			}{token, ok})
		},
	}
	upgrade := &corev1.Secret{
		ObjectMeta: objectMeta("simplyblock-" + testClusterName + "-upgrade"),
		Data: map[string][]byte{
			"uuid":   []byte(testClusterUUID),
			"secret": []byte(testClusterSecret),
		},
	}
	r := newClusterReconciler(t, api, &recorder{}, newUncreatedCluster(), upgrade)
	reconcileCluster(t, r, 6)

	if len(calls) == 0 {
		t.Fatal("the control plane was never asked for the cluster")
	}
	for i, call := range calls {
		if !call.ok {
			t.Errorf("call %d: carried no bearer-token override", i)
			continue
		}
		if call.token != testClusterSecret {
			t.Errorf("call %d: bearer token = %q, want the cluster's own secret %q",
				i, call.token, testClusterSecret)
		}
	}
}

// Once a cluster is created and its secret is on record, every later
// steady-state read of it must keep authenticating as that cluster -- the
// same reasoning as the adoption read above, just for the read that runs on
// every reconcile after.
func TestStorageClusterSyncAuthenticatesAsTheClusterOnceItsSecretIsKnown(t *testing.T) {
	var calls []struct {
		token string
		ok    bool
	}
	api := &fakeControlPlane{
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			reading := activeCluster()
			reading.Secret = testClusterSecret
			return reading, nil
		},
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		clusterCtx: func(ctx context.Context) {
			token, ok := webapi.BearerTokenFromContext(ctx)
			calls = append(calls, struct {
				token string
				ok    bool
			}{token, ok})
		},
	}
	r := newClusterReconciler(t, api, &recorder{}, newUncreatedCluster())
	// The creation machine takes 6 passes to reach steady state
	// (TestACreatedClusterReachesSteadyState); one more pass is the first
	// steady-state sync, which is the read this test is about.
	reconcileCluster(t, r, 7)

	if len(calls) == 0 {
		t.Fatal("the control plane was never asked for the cluster")
	}
	for i, call := range calls {
		if !call.ok {
			t.Errorf("call %d: carried no bearer-token override", i)
			continue
		}
		if call.token != testClusterSecret {
			t.Errorf("call %d: bearer token = %q, want the cluster's own recorded secret %q",
				i, call.token, testClusterSecret)
		}
	}
}

// The second route: a POST that failed against a cluster which already exists.
// That covers two reconciles that both passed the claim on different
// resourceVersions, and a response lost after the backend committed.
func TestAFailedPostAdoptsAClusterThatAlreadyExists(t *testing.T) {
	api := &fakeControlPlane{
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			return atlascp.Cluster{}, &ControlPlaneError{
				Status: http.StatusConflict, Body: "a cluster of that name exists",
			}
		},
		byName: func(string) (atlascp.Cluster, bool, error) {
			return atlascp.Cluster{
				ID: testClusterUUID, Secret: testClusterSecret,
				Name: testClusterName, Status: utils.ClusterStatusActive,
				NDCS: 2, NPCS: 1,
			}, true, nil
		},
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newUncreatedCluster())

	cluster := reconcileCluster(t, r, 8)
	if cluster.Status.UUID != testClusterUUID {
		t.Fatalf("status.uuid = %q, want the existing cluster adopted (step %q, message %q)",
			cluster.Status.UUID, cluster.Status.Step.State, cluster.Status.Message)
	}
	if !rec.has(ClusterAdopted) {
		t.Error("an adoption emitted no ClusterAdopted")
	}
}

// U-640: flex geometry is fixed at create on both sides, so a backend cluster
// whose flex geometry the spec does not state is refused by both routes into
// adoption. Adopting it would leave an object that misstates the cluster's
// lvstore layout, which the immutability rule then keeps anyone from fixing.
// Nothing is recorded for a refused cluster, so deleting the object leaves the
// backend cluster alone.
func TestAdoptionRefusesAClusterWhoseFlexGeometryDiffers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stated  *bool
		backend bool
		byName  bool
		refused bool
	}{
		{name: "flex cluster, spec leaves it out, upgrade Secret", backend: true, refused: true},
		{name: "flex cluster, spec leaves it out, failed POST", backend: true, byName: true, refused: true},
		{name: "plain cluster, spec asks for flex", stated: ptr.To(true), backend: false, refused: true},
		{name: "flex cluster, spec asks for flex", stated: ptr.To(true), backend: true, refused: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := activeCluster()
			backend.Secret, backend.Name = testClusterSecret, testClusterName
			backend.FlexGeometry = tc.backend
			api := &fakeControlPlane{
				cluster: func(string) (atlascp.Cluster, error) { return backend, nil },
			}
			objects := []client.Object{newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.FlexGeometry = tc.stated
			})}
			if tc.byName {
				api.create = func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
					return atlascp.Cluster{}, &ControlPlaneError{
						Status: http.StatusConflict, Body: "a cluster of that name exists",
					}
				}
				api.byName = func(string) (atlascp.Cluster, bool, error) { return backend, true, nil }
			} else {
				objects = append(objects, upgradeSecret())
			}
			rec := &recorder{}
			r := newClusterReconciler(t, api, rec, objects...)

			cluster := reconcileCluster(t, r, 8)
			if !tc.refused {
				if cluster.Status.UUID != testClusterUUID {
					t.Fatalf("status.uuid = %q, want the matching cluster adopted (message %q)",
						cluster.Status.UUID, cluster.Status.Message)
				}
				if rec.has(FlexGeometryMismatch) {
					t.Error("a matching cluster raised FlexGeometryMismatch")
				}
				return
			}
			if cluster.Status.UUID != "" {
				t.Errorf("status.uuid = %q: a cluster whose flex geometry differs was adopted", cluster.Status.UUID)
			}
			if !rec.has(FlexGeometryMismatch) {
				t.Error("the refusal emitted no FlexGeometryMismatch")
			}
			var recorded corev1.Secret
			err := r.Get(context.Background(),
				types.NamespacedName{Namespace: testNamespace, Name: "simplyblock-cluster-" + testClusterName}, &recorded)
			if err == nil {
				t.Error("the refused cluster was recorded in the cluster Secret, so deleting the object would delete it")
			}
		})
	}
}

// A refusal with nothing behind it is reported with the control plane's own
// status and body, so the cause is in `kubectl describe` rather than in the
// operator's log.
func TestARefusedCreationCarriesTheControlPlanesAnswer(t *testing.T) {
	api := &fakeControlPlane{
		create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
			return atlascp.Cluster{}, &ControlPlaneError{
				Status: http.StatusBadRequest, Body: "distr_ndcs must be positive",
			}
		},
	}
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, newUncreatedCluster())

	cluster := reconcileCluster(t, r, 5)
	if cluster.Status.UUID != "" {
		t.Errorf("status.uuid = %q, want nothing recorded for a refused creation",
			cluster.Status.UUID)
	}
	if !rec.has(ClusterCreationFailed) {
		t.Error("a refused creation emitted no ClusterCreationFailed")
	}
}

// A backup store whose Secret is missing is a configuration error the user can
// fix, and the creation waits at ResolvingConfig rather than posting a cluster
// with no credentials.
func TestAMissingBackupSecretHoldsTheCreation(t *testing.T) {
	api := &fakeControlPlane{}
	withBackup := newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.Backup = &simplyblockv1alpha2.BackupStoreSpec{
			Endpoint:             "https://s3.example.com",
			Bucket:               "simplyblock-backups",
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "missing"},
		}
	})
	rec := &recorder{}
	r := newClusterReconciler(t, api, rec, withBackup)

	cluster := reconcileCluster(t, r, 5)
	if api.createCalls != 0 {
		t.Errorf("a cluster was posted with unresolved backup credentials")
	}
	if got := cluster.Status.Step.State; got != string(
		simplyblockv1alpha2.StorageClusterStepResolvingConfig) {
		t.Errorf("step = %q, want the machine holding at ResolvingConfig", got)
	}
	if !rec.has(BackupCredentialsError) {
		t.Error("an unresolvable backup secret emitted no BackupCredentialsError")
	}
}

// ---------------------------------------------------------------------------
// Steady state
// ---------------------------------------------------------------------------

// The mapping this file used to assert here lives in phase_test.go, which covers
// every status rather than six of them. Two tables for one function drift.

// status.tasks is a window on the present: only running and pending tasks are
// in it, newest first, and never more than twenty.
func TestTheTaskWindowHoldsOnlyWhatIsRunning(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		tasks: func(string) ([]subscriptions.TaskDTO, error) {
			tasks := []subscriptions.TaskDTO{
				{ID: "running-1", Type: "balancing_on_restart", Status: "running"},
				{ID: "done-1", Type: "lvol_migration", Status: "done"},
				{ID: "canceled-1", Type: "device_restart", Status: "running", Canceled: true},
			}
			// More than the cap, so the window is exercised rather than just
			// the filter. Suspended is not finished: it is a task waiting.
			for i := 0; i < 25; i++ {
				tasks = append(tasks, subscriptions.TaskDTO{
					ID: fmt.Sprintf("pending-%02d", i), Type: "lvol_migration", Status: "suspended",
				})
			}
			return tasks, nil
		},
	}
	r := newClusterReconciler(t, api, &recorder{}, newTestCluster())

	cluster := reconcileCluster(t, r, 1)
	if len(cluster.Status.Tasks) != maxTasks {
		t.Fatalf("status.tasks holds %d entries, want the cap of %d",
			len(cluster.Status.Tasks), maxTasks)
	}
	for _, task := range cluster.Status.Tasks {
		if task.ID == "done-1" || task.ID == "canceled-1" {
			t.Errorf("a finished task is still in the window: %s", task.ID)
		}
	}
	// The order is the control plane's own, because its TaskDTO carries no
	// date. What the cap keeps is therefore the head of what it reported.
	if cluster.Status.Tasks[0].ID != "running-1" {
		t.Errorf("the window reordered the control plane's list: %q is at the head",
			cluster.Status.Tasks[0].ID)
	}
}

// A task that leaves the list finished between two readings, and the event is
// what remains of it. The list is a window and the events are the history.
func TestATaskLeavingTheWindowEmitsAnEvent(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		tasks:   func(string) ([]subscriptions.TaskDTO, error) { return nil, nil },
	}
	rec := &recorder{}
	withTask := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Status.Tasks = []simplyblockv1alpha2.ClusterTask{
			{ID: "task-1", Type: "rebalance", Status: "running"},
		}
	})
	r := newClusterReconciler(t, api, rec, withTask)

	cluster := reconcileCluster(t, r, 1)
	if len(cluster.Status.Tasks) != 0 {
		t.Errorf("status.tasks still holds %d entries", len(cluster.Status.Tasks))
	}
	if !rec.has(TaskCompleted) {
		t.Error("a task that left the window emitted no TaskCompleted")
	}
}

// A control plane that cannot be asked leaves the recorded list alone, because
// an empty list means "nothing is running" and a failed read does not say
// that.
func TestAFailedTaskReadLeavesTheWindowAlone(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
		tasks: func(string) ([]subscriptions.TaskDTO, error) {
			return nil, errors.New("connection refused")
		},
	}
	withTask := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Status.Tasks = []simplyblockv1alpha2.ClusterTask{
			{ID: "task-1", Type: "rebalance", Status: "running"},
		}
	})
	r := newClusterReconciler(t, api, &recorder{}, withTask)

	cluster := reconcileCluster(t, r, 1)
	if len(cluster.Status.Tasks) != 1 {
		t.Errorf("status.tasks holds %d entries, want the last reading kept",
			len(cluster.Status.Tasks))
	}
}

// The published worker cap is the one the spec states, beside the fault
// tolerance and not clamped to it. The cap counts workers and the fault
// tolerance counts failure domains where a domain is the unit, so the smaller
// of the two said "1" for a cluster whose gate lets four workers of one
// failure domain go.
func TestTheStatedWorkerCapIsPublishedBesideTheFaultTolerance(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	asked := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Spec.MaxConcurrentWorkerRestarts = ptr.To(int32(4))
	})
	r := newClusterReconciler(t, api, &recorder{}, asked)

	cluster := reconcileCluster(t, r, 1)
	if got := cluster.Status.MaxConcurrentWorkerRestarts; got == nil || *got != 4 {
		t.Errorf("status.maxConcurrentWorkerRestarts = %v, want the stated cap of 4", got)
	}
	if got := cluster.Status.MaxFaultTolerance; got == nil || *got != 1 {
		t.Errorf("status.maxFaultTolerance = %v, want the cluster's 1", got)
	}
}

// A cluster that states no cap publishes none. It published one, and one
// worker at a time is not what such a cluster does.
func TestAClusterThatStatesNoWorkerCapPublishesNone(t *testing.T) {
	api := &fakeControlPlane{
		cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
	}
	r := newClusterReconciler(t, api, &recorder{}, newTestCluster())

	cluster := reconcileCluster(t, r, 1)
	if got := cluster.Status.MaxConcurrentWorkerRestarts; got != nil {
		t.Errorf("status.maxConcurrentWorkerRestarts = %d, want none for a cluster "+
			"that states no cap", *got)
	}
}

// ---------------------------------------------------------------------------
// Deletion
// ---------------------------------------------------------------------------

// A control plane that refuses the delete blocks the object rather than
// orphaning the cluster behind it.
func TestARefusedDeleteKeepsTheFinalizer(t *testing.T) {
	api := &fakeControlPlane{
		deleteCall: func(string) error { return errors.New("the control plane refused") },
		// The cluster is still there, so the refusal is a refusal.
		clusters: func() ([]atlascp.Cluster, error) {
			return []atlascp.Cluster{{ID: testClusterUUID}}, nil
		},
	}
	now := metav1.Now()
	deleting := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.DeletionTimestamp = &now
	})
	r := newClusterReconciler(t, api, &recorder{}, deleting)

	cluster := reconcileCluster(t, r, 1)
	if len(cluster.Finalizers) == 0 {
		t.Fatal("the finalizer was removed while the backend cluster still exists")
	}
	if api.deleteCalls != 1 {
		t.Errorf("the control plane was asked to delete %d times, want 1", api.deleteCalls)
	}
}

// A delete that cannot be answered, by a control plane that cannot list its
// clusters either, keeps the finalizer: nothing says the cluster is gone.
func TestAnUnreachableControlPlaneKeepsTheFinalizer(t *testing.T) {
	api := &fakeControlPlane{
		deleteCall: func(string) error { return errors.New("the control plane is unreachable") },
		clusters:   func() ([]atlascp.Cluster, error) { return nil, errors.New("unreachable") },
	}
	now := metav1.Now()
	deleting := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.DeletionTimestamp = &now
	})
	r := newClusterReconciler(t, api, &recorder{}, deleting)

	if cluster := reconcileCluster(t, r, 1); len(cluster.Finalizers) == 0 {
		t.Fatal("the finalizer was removed while nothing said the backend cluster is gone")
	}
}

// A delete refused after the cluster is gone releases the object. The forced
// delete can finish after the client gave up, and the retry, sent as the
// cluster whose secret went with it, is answered 401: the control plane's own
// list, read as the operator, is what says the cluster is gone.
func TestADeleteRefusedForAClusterAlreadyGoneReleasesTheObject(t *testing.T) {
	api := &fakeControlPlane{
		deleteCall: func(string) error { return errors.New(`the control plane answered 401: {"detail":"Invalid token"}`) },
		clusters:   func() ([]atlascp.Cluster, error) { return []atlascp.Cluster{{ID: "another-cluster"}}, nil },
	}
	now := metav1.Now()
	deleting := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.DeletionTimestamp = &now
	})
	r := newClusterReconciler(t, api, &recorder{}, deleting)

	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testClusterName}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, key, &cluster); err == nil && len(cluster.Finalizers) > 0 {
		t.Errorf("finalizers = %v, want them released for a cluster already gone", cluster.Finalizers)
	}
}

// Both finalizer spellings are removed. The rename is the one change in this
// migration that wedges rather than degrades: removing only the new key would
// leave every object an older operator created in Terminating forever.
func TestDeletionRemovesBothFinalizerSpellings(t *testing.T) {
	api := &fakeControlPlane{}
	now := metav1.Now()
	deleting := newTestCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.DeletionTimestamp = &now
		c.Finalizers = []string{LegacyFinalizer, Finalizer}
	})
	r := newClusterReconciler(t, api, &recorder{}, deleting)

	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testClusterName}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// A fake client deletes the object once the last finalizer goes, so its
	// absence is what "both were removed" looks like from here.
	var cluster simplyblockv1alpha2.StorageCluster
	if err := r.Get(ctx, key, &cluster); err == nil && len(cluster.Finalizers) > 0 {
		t.Errorf("finalizers = %v, want both spellings removed", cluster.Finalizers)
	}
	if api.deleteCalls != 1 {
		t.Errorf("the control plane was asked to delete %d times, want 1", api.deleteCalls)
	}
}

// A cluster that was never created has nothing to delete, and the finalizer is
// removed without the control plane being asked anything.
func TestDeletingAnUncreatedClusterAsksTheControlPlaneNothing(t *testing.T) {
	api := &fakeControlPlane{}
	now := metav1.Now()
	deleting := newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.DeletionTimestamp = &now
	})
	r := newClusterReconciler(t, api, &recorder{}, deleting)

	ctx := context.Background()
	key := types.NamespacedName{Namespace: testNamespace, Name: testClusterName}
	if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if api.deleteCalls != 0 {
		t.Errorf("a cluster that was never created was deleted %d times", api.deleteCalls)
	}
}

// ---------------------------------------------------------------------------
// Roles within a supercluster
// ---------------------------------------------------------------------------

// I-02: every ordinary cluster reports what it is within a supercluster, a
// member as PlacementGroup and any other as Standalone.
func TestAnOrdinaryClusterReportsItsRole(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*simplyblockv1alpha2.StorageCluster)
		want   simplyblockv1alpha2.StorageClusterRole
	}{
		{name: "standalone", mutate: func(*simplyblockv1alpha2.StorageCluster) {},
			want: simplyblockv1alpha2.StorageClusterRoleStandalone},
		{name: "member", mutate: func(c *simplyblockv1alpha2.StorageCluster) { c.Spec.SuperclusterRef = "prod" },
			want: simplyblockv1alpha2.StorageClusterRolePlacementGroup},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &fakeControlPlane{
				cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
			}
			r := newClusterReconciler(t, api, &recorder{}, newTestCluster(tc.mutate))

			cluster := reconcileCluster(t, r, 1)
			if cluster.Status.Role != tc.want {
				t.Errorf("status.role = %q, want %q", cluster.Status.Role, tc.want)
			}
		})
	}
}

// A supercluster has no backend cluster, so the reconciler that creates and
// reads backend clusters leaves it to its own reconciler: no finalizer, no
// creation claim, and no call to the control plane. The fake answers no call,
// so reaching it fails the test as well.
func TestTheClusterReconcilerLeavesASuperclusterAlone(t *testing.T) {
	supercluster := newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
		c.Finalizers = nil
		c.Spec = simplyblockv1alpha2.StorageClusterSpec{
			Supercluster: &simplyblockv1alpha2.SuperclusterSpec{},
		}
	})
	r := newClusterReconciler(t, &fakeControlPlane{
		ready: func() error {
			t.Fatal("the control plane was asked whether it is ready to create a supercluster")
			return nil
		},
	}, &recorder{}, supercluster)

	cluster := reconcileCluster(t, r, 3)
	if len(cluster.Finalizers) != 0 {
		t.Errorf("finalizers = %v, want none on a supercluster", cluster.Finalizers)
	}
	if cluster.Status.Step.State != "" || cluster.Status.Phase != "" {
		t.Errorf("the creation machine ran on a supercluster: step %q, phase %q",
			cluster.Status.Step.State, cluster.Status.Phase)
	}
}

// leakyRefusalBody is a refusal that carries the control plane's message beside
// a stack trace, the way the storage-node API answers.
const leakyRefusalBody = `{"error":"Preconditions are not met","detail":"distr_ndcs must be positive",` +
	`"stacktrace":"Traceback (most recent call last): File \"/app/simplyblock_core/db.py\""}`

// Regression: simplyblock-operator#1014 review. A refused creation put the
// whole response body into the ClusterCreationFailed event and status.message,
// for both the atlas client's StatusError and the operator's ControlPlaneError,
// so a stack trace reached anyone who can read the StorageCluster.
func TestARefusedCreationCarriesOnlyTheControlPlanesMessage(t *testing.T) {
	for name, refusal := range map[string]error{
		"the atlas client": &atlascp.StatusError{
			Op: "create cluster", StatusCode: http.StatusBadRequest, Body: leakyRefusalBody,
		},
		"the operator's own client": &ControlPlaneError{
			Status: http.StatusBadRequest, Body: leakyRefusalBody,
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := &fakeControlPlane{
				create: func(atlascp.CreateClusterParams) (atlascp.Cluster, error) {
					return atlascp.Cluster{}, refusal
				},
			}
			rec := &recorder{}
			r := newClusterReconciler(t, api, rec, newUncreatedCluster())

			cluster := reconcileCluster(t, r, 5)
			for what, text := range map[string]string{
				"event":          rec.noteFor(ClusterCreationFailed),
				"status.message": cluster.Status.Message,
			} {
				if !strings.Contains(text, "distr_ndcs must be positive") {
					t.Errorf("%s = %q, want the control plane's message", what, text)
				}
				if strings.Contains(text, "Traceback") || strings.Contains(text, `"detail"`) {
					t.Errorf("%s = %q, want the message without the body around it", what, text)
				}
			}
		})
	}
}

// A cluster declared a single-node seed asks the control plane for one on the
// create, and never beside the single-node flag the control plane refuses it
// with. A cluster that says nothing, or says no, asks for nothing.
func TestASeedClusterIsCreatedAsASeed(t *testing.T) {
	for _, tc := range []struct {
		name string
		seed *bool
		want bool
	}{
		{"unstated", nil, false},
		{"off", ptr.To(false), false},
		{"seed", ptr.To(true), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotParams atlascp.CreateClusterParams
			api := &fakeControlPlane{
				create: func(params atlascp.CreateClusterParams) (atlascp.Cluster, error) {
					gotParams = params
					reading := activeCluster()
					reading.Secret = testClusterSecret
					return reading, nil
				},
				cluster: func(string) (atlascp.Cluster, error) { return activeCluster(), nil },
			}
			cluster := newUncreatedCluster(func(c *simplyblockv1alpha2.StorageCluster) {
				c.Spec.SingleNodeSeed = tc.seed
			})
			r := newClusterReconciler(t, api, &recorder{}, cluster)

			reconcileCluster(t, r, 6)

			if gotParams.SingleNodeSeed != tc.want {
				t.Errorf("single_node_seed = %v, want %v", gotParams.SingleNodeSeed, tc.want)
			}
			if gotParams.SingleNode {
				t.Error("is_single_node was asked for beside the seed")
			}
		})
	}
}

func upgradeSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: objectMeta("simplyblock-" + testClusterName + "-upgrade"),
		Data: map[string][]byte{
			"uuid":   []byte(testClusterUUID),
			"secret": []byte(testClusterSecret),
		},
	}
}
