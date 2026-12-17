// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Workers runs a reconciler's own SetupWithManager under a manager whose
// controller-wide MaxConcurrentReconciles default is raised, and reports how
// many workers each controller it registered was built with. It is how a test
// shows that a controller which must run one reconcile at a time keeps one
// worker whatever the operator's --max-concurrent-reconciles says. Lives here
// because the reconcilers that need it are spread over several packages.

package testsupport

import (
	"net/http"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// recordingManager keeps what is added to it instead of running it.
type recordingManager struct {
	manager.Manager
	added []manager.Runnable
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return nil
}

// Workers calls setup with a manager carrying defaults as its controller-wide
// options, and returns the number of workers of every controller setup
// built, by controller name. Nothing is started and no API server is reached:
// the REST mapper is a static one over scheme.
//
// The count is read from the built controller's exported Name and
// MaxConcurrentReconciles fields, because controller-runtime publishes it in
// controller_runtime_max_concurrent_reconciles only once a controller starts.
// An upgrade that renames either field fails here.
func Workers(
	t *testing.T, scheme *runtime.Scheme, defaults config.Controller, setup func(ctrl.Manager) error,
) map[string]int {
	t.Helper()
	// Every test builds its controllers afresh under the same names.
	defaults.SkipNameValidation = ptr.To(true)
	mapper := meta.NewDefaultRESTMapper(nil)
	for gvk := range scheme.AllKnownTypes() {
		mapper.Add(gvk, meta.RESTScopeNamespace)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		MapperProvider: func(*rest.Config, *http.Client) (meta.RESTMapper, error) {
			return mapper, nil
		},
		Controller: defaults,
	})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	rec := &recordingManager{Manager: mgr}
	if err := setup(rec); err != nil {
		t.Fatalf("set up the controller: %v", err)
	}

	workers := map[string]int{}
	for _, r := range rec.added {
		v := reflect.ValueOf(r)
		if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
			continue
		}
		name := v.Elem().FieldByName("Name")
		count := v.Elem().FieldByName("MaxConcurrentReconciles")
		if !name.IsValid() || !count.IsValid() {
			continue
		}
		workers[name.String()] = int(count.Int())
	}
	if len(workers) == 0 {
		t.Fatalf("setup built no controller")
	}
	return workers
}
