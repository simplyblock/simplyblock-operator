// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	webapimock "github.com/simplyblock/simplyblock-operator/internal/webapi/mock"
)

func TestTaskReconcileAddsFinalizer(t *testing.T) {
	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "task-a",
			Namespace: "default",
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-a",
		},
	}

	r := newTaskStateTestReconciler(t, task)
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if !contains(current.Finalizers, utils.FinalizerTask) {
		t.Fatalf("expected task finalizer to be added")
	}
}

func TestTaskReconcileDeletionRemovesFinalizer(t *testing.T) {
	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-b",
			Namespace:  "default",
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-a",
		},
	}

	r := newTaskStateTestReconciler(t, task)
	if err := r.Delete(context.Background(), task); err != nil {
		t.Fatalf("failed to trigger deletion: %v", err)
	}
	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		if apierrors.IsNotFound(err) {
			return
		}
		t.Fatalf("failed to get task: %v", err)
	}
	if contains(current.Finalizers, utils.FinalizerTask) {
		t.Fatalf("expected task finalizer to be removed")
	}
}

func TestTaskReconcilePreventsStatusRegressionWhenClusterMissing(t *testing.T) {
	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-c",
			Namespace:  "default",
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-missing",
		},
		Status: simplyblockv1alpha1.TaskStatus{
			Tasks: []simplyblockv1alpha1.TaskEntry{
				{UUID: "task-1", TaskType: "rebuild", TaskStatus: "running"},
			},
		},
	}

	r := newTaskStateTestReconciler(t, task)
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected requeue when cluster UUID is unresolved")
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if len(current.Status.Tasks) != 1 || current.Status.Tasks[0].UUID != "task-1" {
		t.Fatalf("status regressed unexpectedly: %#v", current.Status.Tasks)
	}
}

func TestTaskReconcilePreventsStatusRegressionWhenSecretMissing(t *testing.T) {
	const clusterUUID = "cluster-uuid-missing-secret"

	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-d",
			Namespace:  "default",
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-a",
		},
		Status: simplyblockv1alpha1.TaskStatus{
			Tasks: []simplyblockv1alpha1.TaskEntry{
				{UUID: "task-2", TaskType: "migrate", TaskStatus: "running"},
			},
		},
	}

	r := newTaskStateTestReconciler(t,
		task,
		testCluster("default", "cluster-a", clusterUUID),
	)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected requeue when cluster secret is missing")
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if len(current.Status.Tasks) != 1 || current.Status.Tasks[0].UUID != "task-2" {
		t.Fatalf("status regressed unexpectedly: %#v", current.Status.Tasks)
	}
}

func TestTaskReconcileWorksInNonDefaultNamespace(t *testing.T) {
	const ns = "tenant-a"
	const clusterName = "cluster-z"
	const clusterUUID = "cluster-uuid-tenant-a"

	// Task endpoints are not present in current OpenAPI spec, so keep allowUnknown=true.
	mock := webapimock.NewSpecServerFromFile(t, "../../../shared/openapi.json", true)
	defer mock.Close()
	mock.Register(
		http.MethodGet,
		"/api/v2/clusters/"+clusterUUID+"/tasks",
		webapimock.RouteResponse{
			Status:  http.StatusOK,
			Body:    `[]`,
			Headers: map[string]string{"Content-Type": "application/json"},
		},
	)
	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", mock.URL())

	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-nondefault",
			Namespace:  ns,
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: clusterName,
		},
	}

	r := newTaskStateTestReconciler(t,
		task,
		testCluster(ns, clusterName, clusterUUID),
	)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	// API backend is not mocked here, so reconcile should reach API call and requeue.
	if res.RequeueAfter == 0 {
		t.Fatalf("expected requeue after task API polling failure in non-default namespace")
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if current.Namespace != ns {
		t.Fatalf("namespace changed unexpectedly: got %q want %q", current.Namespace, ns)
	}
	if current.Spec.ClusterName != clusterName {
		t.Fatalf("clusterName changed unexpectedly: got %q want %q", current.Spec.ClusterName, clusterName)
	}
	reqs := mock.Requests()
	if len(reqs) != 1 || reqs[0].Path != "/api/v2/clusters/"+clusterUUID+"/tasks" {
		t.Fatalf("expected task API call with cluster UUID %q, got %#v", clusterUUID, reqs)
	}
}

func TestTaskReconcileFiltersCompletedTasksViaMock(t *testing.T) {
	const clusterUUID = "cluster-uuid-filter"

	// Task endpoints are not present in the current OpenAPI spec; allow unknown for this controller path.
	mock := webapimock.NewSpecServerFromFile(t, "../../../shared/openapi.json", true)
	defer mock.Close()

	mock.Register(
		http.MethodGet,
		"/api/v2/clusters/"+clusterUUID+"/tasks",
		webapimock.RouteResponse{
			Status: http.StatusOK,
			Body: `[
				{"id":"t1","function_name":"rebalance","status":"running","function_result":"in progress","canceled":false,"retry":0},
				{"id":"t2","function_name":"cleanup","status":"done","function_result":"success","canceled":false,"retry":1},
				{"id":"t3","function_name":"remove","status":"running","function_result":"done","canceled":false,"retry":2}
			]`,
			Headers: map[string]string{"Content-Type": "application/json"},
		},
	)

	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", mock.URL())

	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-mock",
			Namespace:  "default",
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-a",
		},
	}

	r := newTaskStateTestReconciler(t,
		task,
		testCluster("default", "cluster-a", clusterUUID),
	)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected periodic requeue for task polling")
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if len(current.Status.Tasks) != 1 || current.Status.Tasks[0].UUID != "t1" {
		t.Fatalf("expected only active task to remain in status, got %#v", current.Status.Tasks)
	}
	reqs := mock.Requests()
	if len(reqs) != 1 || reqs[0].Path != "/api/v2/clusters/"+clusterUUID+"/tasks" {
		t.Fatalf("expected task API call with cluster UUID %q, got %#v", clusterUUID, reqs)
	}
}

func TestTaskReconcileNon2xxTaskAPIRequeuesAndPreservesStatus(t *testing.T) {
	const clusterUUID = "cluster-uuid-task-non2xx"

	// Task endpoints are not present in current OpenAPI spec; allow unknown for this controller path.
	mock := webapimock.NewSpecServerFromFile(t, "../../../shared/openapi.json", true)
	defer mock.Close()

	mock.Register(
		http.MethodGet,
		"/api/v2/clusters/"+clusterUUID+"/tasks",
		webapimock.RouteResponse{
			Status:  http.StatusBadGateway,
			Body:    `{"error":"upstream unavailable"}`,
			Headers: map[string]string{"Content-Type": "application/json"},
		},
	)

	t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", mock.URL())

	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "task-mock-non2xx",
			Namespace:  "default",
			Finalizers: []string{utils.FinalizerTask},
		},
		Spec: simplyblockv1alpha1.TaskSpec{
			ClusterName: "cluster-a",
		},
		Status: simplyblockv1alpha1.TaskStatus{
			Tasks: []simplyblockv1alpha1.TaskEntry{
				{UUID: "existing-task", TaskType: "rebalance", TaskStatus: "running"},
			},
		},
	}

	r := newTaskStateTestReconciler(t,
		task,
		testCluster("default", "cluster-a", clusterUUID),
	)

	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	if err != nil {
		t.Fatalf("reconcile returned error: %v", err)
	}
	if res.RequeueAfter == 0 {
		t.Fatalf("expected delayed requeue after non-2xx tasks API response, got %+v", res)
	}

	current := &simplyblockv1alpha1.Task{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(task), current); err != nil {
		t.Fatalf("failed to get task: %v", err)
	}
	if len(current.Status.Tasks) != 1 || current.Status.Tasks[0].UUID != "existing-task" {
		t.Fatalf("status regressed unexpectedly after non-2xx API response: %#v", current.Status.Tasks)
	}
}

func newTaskStateTestReconciler(t *testing.T, objects ...client.Object) *TaskReconciler {
	t.Helper()

	scheme := newTestScheme(t, simplyblockv1alpha1.AddToScheme, corev1.AddToScheme)
	cl := newTestClient(t, scheme, []client.Object{
		&simplyblockv1alpha1.Task{},
		&simplyblockv1alpha2.StorageCluster{},
		&simplyblockv1alpha2.StoragePool{},
	}, objects...)

	return &TaskReconciler{
		Client: cl,
		Scheme: scheme,
	}
}

// logged runs fn with a logger that records every line, debug included,
// because debug is the operator's default level.
func logged(fn func(ctx context.Context)) string {
	var out strings.Builder
	fn(logf.IntoContext(context.Background(), funcr.New(func(prefix, args string) {
		out.WriteString(prefix + " " + args + "\n")
	}, funcr.Options{Verbosity: 10})))
	return out.String()
}

// Regression: #184 — the task and failback reconcilers logged control plane
// responses whole, so any field in them reached the log stream.
func TestReconcilersKeepTheResponseBodyOutOfTheLog(t *testing.T) {
	refusal := `{"error":"upstream unavailable","secret":"s3cr3t"}`
	tests := map[string]struct {
		status int
		body   string
		want   string
		run    func(t *testing.T, ctx context.Context) error
	}{
		"task success":    {http.StatusOK, `[{"id":"t1","status":"running","function_params":"s3cr3t"}]`, "ClusterTask API call", reconcileTask},
		"task refusal":    {http.StatusBadGateway, refusal, "upstream unavailable", reconcileTask},
		"task unparsable": {http.StatusOK, `{"tasks":[{"function_params":"s3cr3t"}]}`, "keys [tasks]", reconcileTask},
		"failback":        {http.StatusBadGateway, refusal, "upstream unavailable", reconcileFailback},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(srv.Close)
			t.Setenv("SIMPLYBLOCK_WEBAPI_BASE_URL", srv.URL)
			out := logged(func(ctx context.Context) {
				if err := tc.run(t, ctx); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
			})

			if strings.Contains(out, "s3cr3t") || !strings.Contains(out, tc.want) {
				t.Errorf("want %q and no response body in the log:\n%s", tc.want, out)
			}
		})
	}
}

func reconcileTask(t *testing.T, ctx context.Context) error {
	task := &simplyblockv1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "task-log", Namespace: "default", Finalizers: []string{utils.FinalizerTask}},
		Spec:       simplyblockv1alpha1.TaskSpec{ClusterName: "cluster-a"},
	}
	r := newTaskStateTestReconciler(t, task, testCluster("default", "cluster-a", "cluster-uuid-log"))
	_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(task)})
	return err
}

func reconcileFailback(t *testing.T, ctx context.Context) error {
	ops := &simplyblockv1alpha1.ReplicationOps{
		ObjectMeta: metav1.ObjectMeta{Name: testReplOpsName, Namespace: "default", Finalizers: []string{finalizerReplicationOps}},
		Spec:       simplyblockv1alpha1.ReplicationOpsSpec{Action: "failback", Scope: utils.ReplicationOpsScopePolicy, Ref: "pol"},
	}
	r, _ := newOpsReplReconciler(t, readyPolicyForOps("pol"), slotForPolicy(), ops)
	_, err := r.Reconcile(ctx, opsRequest(testReplOpsName))
	return err
}
