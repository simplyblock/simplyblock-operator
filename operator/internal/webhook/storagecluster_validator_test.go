// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the StorageCluster admission guard's namespace rule.
//
// Every cluster records workload names of its own (design-superclusters.md
// §6.1), and a supercluster's members share the Services the supercluster
// builds (§6.2), so any number of clusters of any role share a namespace.

package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	simplyblockv1alpha1 "github.com/simplyblock/simplyblock-operator/api/v1alpha1"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

func newClusterScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		clientgoscheme.AddToScheme,
		simplyblockv1alpha1.AddToScheme,
		simplyblockv1alpha2.AddToScheme,
	} {
		if err := add(s); err != nil {
			t.Fatalf("build the test scheme: %v", err)
		}
	}
	return s
}

func clusterAt(namespace, name string) *simplyblockv1alpha2.StorageCluster {
	return &simplyblockv1alpha2.StorageCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
	}
}

func clusterRequest(
	t *testing.T, op admissionv1.Operation, cluster *simplyblockv1alpha2.StorageCluster,
) admission.Request {
	t.Helper()
	encoded, err := json.Marshal(cluster)
	if err != nil {
		t.Fatalf("encode the cluster: %v", err)
	}
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: op,
		Namespace: cluster.Namespace,
		Name:      cluster.Name,
		Object:    runtime.RawExtension{Raw: encoded},
	}}
}

func TestTheFirstClusterOfANamespaceIsAdmitted(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client:  fake.NewClientBuilder().WithScheme(scheme).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, clusterAt("cluster1", "first")))

	if !response.Allowed {
		t.Fatalf("the only cluster of a namespace was refused: %s",
			response.Result.Message)
	}
}

func TestASecondClusterInOneNamespaceIsAdmitted(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(clusterAt("cluster1", "already-there")).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, clusterAt("cluster1", "second")))

	if !response.Allowed {
		t.Fatalf("a second cluster in one namespace was refused: %s", response.Result.Message)
	}
}

func memberOf(namespace, name, supercluster string) *simplyblockv1alpha2.StorageCluster {
	member := clusterAt(namespace, name)
	member.Spec.SuperclusterRef = supercluster
	return member
}

func superclusterNamed(namespace, name string) *simplyblockv1alpha2.StorageCluster {
	supercluster := clusterAt(namespace, name)
	supercluster.Spec.Supercluster = &simplyblockv1alpha2.SuperclusterSpec{}
	return supercluster
}

func TestAMemberBesideAnotherClusterIsAdmitted(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			clusterAt("cluster1", "already-there"), superclusterNamed("cluster1", "prod"),
			memberOf("cluster1", "prod-dense", "prod"),
		).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, memberOf("cluster1", "prod-fast", "prod")))

	if !response.Allowed {
		t.Fatalf("a member was refused beside other clusters: %s", response.Result.Message)
	}
}

func TestAStandaloneClusterBesideAMemberIsAdmitted(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
			superclusterNamed("cluster1", "prod"), memberOf("cluster1", "prod-fast", "prod"),
		).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, clusterAt("cluster1", "standalone")))

	if !response.Allowed {
		t.Fatalf("a standalone cluster was refused beside a member: %s", response.Result.Message)
	}
}

func TestAClusterIsAdmittedBesideOneInAnotherNamespace(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(clusterAt("cluster1", "elsewhere")).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, clusterAt("cluster2", "mine")))

	if !response.Allowed {
		t.Fatalf("a cluster was refused for one in another namespace: %s",
			response.Result.Message)
	}
}

// An update carries the cluster that is already there, so counting namespace
// members without excluding the object under review refuses every edit a
// deployed cluster ever receives.
func TestUpdatingTheOnlyClusterIsAdmitted(t *testing.T) {
	scheme := newClusterScheme(t)
	existing := clusterAt("cluster1", "only")
	validator := &StorageClusterValidator{
		Client:  fake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Update, existing))

	if !response.Allowed {
		t.Fatalf("an update to the only cluster of a namespace was refused: %s",
			response.Result.Message)
	}
}

// minHugePagesSize is immutable, so a value that is not a size has to be refused
// when the cluster is created: afterwards it can only be deleted.
func TestACreateWithAHugePagesSizeThatIsNotASizeIsRefused(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client:  fake.NewClientBuilder().WithScheme(scheme).Build(),
		Decoder: admission.NewDecoder(scheme),
	}

	for _, size := range []string{"16", "16G", "16Gi"} {
		cluster := clusterAt("cluster1", "first")
		cluster.Spec.MinHugePagesSize = size
		response := validator.Handle(context.Background(),
			clusterRequest(t, admissionv1.Create, cluster))
		if !response.Allowed {
			t.Errorf("minHugePagesSize %q was refused: %s", size, response.Result.Message)
		}
	}

	cluster := clusterAt("cluster1", "first")
	cluster.Spec.MinHugePagesSize = notASize
	response := validator.Handle(context.Background(),
		clusterRequest(t, admissionv1.Create, cluster))
	if response.Allowed {
		t.Fatal("a cluster whose minHugePagesSize is not a size was admitted")
	}
	if !strings.Contains(response.Result.Message, `spec.minHugePagesSize is "16 gigs"`) {
		t.Errorf("the refusal does not name the field and its value: %s", response.Result.Message)
	}
}

// notASize is a minHugePagesSize somebody might write and nothing reads as one.
const notASize = "16 gigs"

// The field cannot change once it is set, and a cluster created without it can
// still be given one. That update is the value's one chance too, so it is
// checked like a create. A value the cluster already carries is not: refusing
// it would refuse every other edit of a cluster admitted before the check.
func TestAnUpdateThatFirstStatesAHugePagesSizeIsChecked(t *testing.T) {
	scheme := newClusterScheme(t)
	validator := &StorageClusterValidator{
		Client:  fake.NewClientBuilder().WithScheme(scheme).Build(),
		Decoder: admission.NewDecoder(scheme),
	}
	update := func(was, stated string) admission.Response {
		old, cluster := clusterAt("cluster1", "first"), clusterAt("cluster1", "first")
		old.Spec.MinHugePagesSize, cluster.Spec.MinHugePagesSize = was, stated
		encoded, err := json.Marshal(old)
		if err != nil {
			t.Fatalf("encode the old cluster: %v", err)
		}
		request := clusterRequest(t, admissionv1.Update, cluster)
		request.OldObject = runtime.RawExtension{Raw: encoded}
		return validator.Handle(context.Background(), request)
	}

	if response := update("", notASize); response.Allowed {
		t.Error("an update that first states a value that is not a size was admitted")
	} else if !strings.Contains(response.Result.Message, "spec.minHugePagesSize") {
		t.Errorf("the refusal does not name the field: %s", response.Result.Message)
	}
	if response := update("", "32Gi"); !response.Allowed {
		t.Errorf("an update that first states 32Gi was refused: %s", response.Result.Message)
	}
	if response := update(notASize, notASize); !response.Allowed {
		t.Errorf("an edit of a cluster that already carries the value was refused: %s",
			response.Result.Message)
	}
}
