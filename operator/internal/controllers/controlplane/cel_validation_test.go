// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Validation of the CEL rules compiled into the ControlPlane CRD schema, run
// against a real apiserver. It lives here rather than under internal/webhook
// because there is no webhook involved: the rules are enforced by the apiserver
// itself, and envtest is the only place in the tree that starts one.
//
// The rule that one member and only one is set is worth an apiserver test rather
// than a unit test, for two reasons. It is the whole of what makes the two modes
// siblings rather than a convention, so a reconciler asking `isLocal` has to be
// able to assume it. And it is declared on ControlPlaneSource rather than on the
// field that carries it, a placement chosen to work around a generator flake: a
// rule that silently stopped reaching the schema would look exactly like a rule
// that works.
//
// The third case below is the one that earns its keep. The design says the block
// is immutable and its members are not, and the first spelling of that here was
// +k8s:immutable on the field, which freezes the image with the block and makes
// the Upgrade action impossible to complete.

package controlplane

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/ptr"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// Exactly one member of spec.source has to be set. Both is a control plane the
// operator would install and probe somewhere else at the same time, and neither
// is an object nothing downstream can classify.
func TestControlPlaneCELRequiresExactlyOneSource(t *testing.T) {
	apiClient := apiServer(t)

	localSource := &simplyblockv1alpha2.LocalControlPlane{Image: testImage}
	managedSource := &simplyblockv1alpha2.ManagedControlPlane{
		Endpoint:             "https://sb-control.example.com:5000",
		CredentialsSecretRef: &corev1.LocalObjectReference{Name: "cp-token"},
	}

	for _, tc := range []struct {
		name       string
		source     simplyblockv1alpha2.ControlPlaneSource
		wantDenied bool
	}{
		{
			name:   "managed alone is what a fresh deployment writes",
			source: simplyblockv1alpha2.ControlPlaneSource{Local: localSource},
		},
		{
			name:   "managed alone is a control plane that already exists",
			source: simplyblockv1alpha2.ControlPlaneSource{Managed: managedSource},
		},
		{
			name:       "both would install one control plane and probe another",
			source:     simplyblockv1alpha2.ControlPlaneSource{Local: localSource, Managed: managedSource},
			wantDenied: true,
		},
		{
			name:       "neither is an object nothing downstream can classify",
			source:     simplyblockv1alpha2.ControlPlaneSource{},
			wantDenied: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)

			cp := &simplyblockv1alpha2.ControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: namespace},
				Spec:       simplyblockv1alpha2.ControlPlaneSpec{Source: tc.source},
			}

			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatal("the object was admitted, and exactly one of local or managed " +
					"has to be set")
			case tc.wantDenied:
				if !strings.Contains(err.Error(), "set exactly one of local or managed") {
					t.Errorf("denied with %q, want the rule's own message", err)
				}
			case err != nil:
				t.Fatalf("a legal source was denied: %v", err)
			}
		})
	}
}

// spec.source is immutable. Switching a live deployment between an installed
// control plane and an existing one is not a reconfiguration: the clusters,
// their UUIDs, and their volumes live in the FoundationDB behind the old one.
func TestControlPlaneCELRefusesToChangeTheSource(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	cp := &simplyblockv1alpha2.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneSpec{
			Source: simplyblockv1alpha2.ControlPlaneSource{
				Local: &simplyblockv1alpha2.LocalControlPlane{Image: testImage},
			},
		},
	}
	if err := apiClient.Create(ctx, cp); err != nil {
		t.Fatalf("create the control plane: %v", err)
	}

	cp.Spec.Source = simplyblockv1alpha2.ControlPlaneSource{
		Managed: &simplyblockv1alpha2.ManagedControlPlane{
			Endpoint:             "https://sb-control.example.com:5000",
			CredentialsSecretRef: &corev1.LocalObjectReference{Name: "cp-token"},
		},
	}
	err := apiClient.Update(ctx, cp)
	if err == nil {
		t.Fatal("the source was changed from local to managed, and the data behind the " +
			"old one does not move with it")
	}
	if !strings.Contains(err.Error(), "immutable") {
		t.Errorf("denied with %q, want the immutability rule", err)
	}
}

// Changing the image within a managed source is an ordinary edit, and it is what
// an Upgrade operation performs. The immutability rule covers the block rather
// than its members, so this has to stay admitted.
func TestControlPlaneCELAdmitsAnImageChangeWithinTheSameSource(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	cp := &simplyblockv1alpha2.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneSpec{
			Source: simplyblockv1alpha2.ControlPlaneSource{
				Local: &simplyblockv1alpha2.LocalControlPlane{Image: testImage},
			},
		},
	}
	if err := apiClient.Create(ctx, cp); err != nil {
		t.Fatalf("create the control plane: %v", err)
	}

	cp.Spec.Source.Local.Image = "quay.io/simplyblock-io/simplyblock:26.3.0"
	if err := apiClient.Update(ctx, cp); err != nil {
		t.Fatalf("an image change was denied, and it is what an Upgrade performs: %v", err)
	}
}

// Enabling monitoring without naming the Secret that holds its password is
// refused at admission. The control plane fails the first cluster's creation on
// that combination, which is far from the edit that caused it.
func TestControlPlaneCELRequiresASecretForMonitoring(t *testing.T) {
	apiClient := apiServer(t)

	for _, tc := range []struct {
		name          string
		observability *simplyblockv1alpha2.ControlPlaneObservability
		wantDenied    bool
		wantReason    string
	}{
		{
			name: "monitoring with its secret",
			observability: &simplyblockv1alpha2.ControlPlaneObservability{
				EnableMonitoring: true,
				SecretRef:        &corev1.LocalObjectReference{Name: "simplyblock-grafana-secrets"},
			},
		},
		{
			name:          "monitoring off needs no secret",
			observability: &simplyblockv1alpha2.ControlPlaneObservability{},
		},
		{
			name:          "monitoring without its secret",
			observability: &simplyblockv1alpha2.ControlPlaneObservability{EnableMonitoring: true},
			wantDenied:    true,
		},
		{
			name: "monitoring with a secret that names nothing",
			observability: &simplyblockv1alpha2.ControlPlaneObservability{
				EnableMonitoring: true,
				SecretRef:        &corev1.LocalObjectReference{},
			},
			wantDenied: true,
			wantReason: "secretRef.name must not be empty",
		},
		{
			name: "a secret that names nothing is refused with monitoring off too",
			observability: &simplyblockv1alpha2.ControlPlaneObservability{
				SecretRef: &corev1.LocalObjectReference{Name: ""},
			},
			wantDenied: true,
			wantReason: "secretRef.name must not be empty",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			namespace := freshNamespace(t, apiClient)

			cp := &simplyblockv1alpha2.ControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: namespace},
				Spec: simplyblockv1alpha2.ControlPlaneSpec{
					Source: simplyblockv1alpha2.ControlPlaneSource{
						Local: &simplyblockv1alpha2.LocalControlPlane{
							Image:         testImage,
							Observability: tc.observability,
						},
					},
				},
			}

			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantDenied && err == nil:
				t.Fatal("monitoring was enabled with no secret, and the control plane " +
					"refuses that when the first cluster is created")
			case tc.wantDenied:
				reason := tc.wantReason
				if reason == "" {
					reason = "enableMonitoring requires secretRef"
				}
				if !strings.Contains(err.Error(), reason) {
					t.Errorf("denied with %q, want %q", err, reason)
				}
			case err != nil:
				t.Fatalf("a legal block was denied: %v", err)
			}
		})
	}
}

// freshNamespace gives one test case a namespace of its own, so that the
// singleton name can be reused across cases against one shared apiserver.
func freshNamespace(t *testing.T, apiClient client.Client) string {
	t.Helper()
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "cp-cel-"},
	}
	if err := apiClient.Create(context.Background(), ns); err != nil {
		t.Fatalf("create a namespace: %v", err)
	}
	return ns.Name
}

// The operation's parameters are frozen once it is admitted, so the status stays
// an audit of the request that ran. They are consumed several steps apart:
// Preflight reads the image and Applying writes it, so an edit in between
// produces an operation that checked one thing and did another.
func TestControlPlaneOpsCELFreezesTheParametersAfterAdmission(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	ops := &simplyblockv1alpha2.ControlPlaneOps{
		ObjectMeta: metav1.ObjectMeta{Name: "an-upgrade", Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneOpsSpec{
			ControlPlaneRef: SingletonName,
			Action:          simplyblockv1alpha2.ControlPlaneOpsActionUpgrade,
			Upgrade: &simplyblockv1alpha2.UpgradeSpec{
				Image: "quay.io/simplyblock-io/simplyblock:26.3.0",
			},
		},
	}
	if err := apiClient.Create(ctx, ops); err != nil {
		t.Fatalf("create the operation: %v", err)
	}

	t.Run("the image cannot be swapped", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.Upgrade.Image = "quay.io/simplyblock-io/simplyblock:26.9.9"
		if err := apiClient.Update(ctx, edited); err == nil {
			t.Error("the image was changed after admission, so Preflight checked one " +
				"version and Applying would write another")
		}
	})

	t.Run("the block cannot be cleared", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.Upgrade = nil
		if err := apiClient.Update(ctx, edited); err == nil {
			t.Error("spec.upgrade was cleared after admission, which is what Applying " +
				"would then dereference")
		}
	})

	t.Run("abort stays settable", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.Abort = true
		if err := apiClient.Update(ctx, edited); err != nil {
			t.Errorf("spec.abort could not be set, and it is the one field meant to be "+
				"changed after the operation started: %v", err)
		}
	})
}

// A restart's scope is frozen for the same reason: the drain is decided from the
// component list, so widening it after Draining skips a drain the wider list
// would have required.
func TestControlPlaneOpsCELFreezesTheRestartScope(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	ops := &simplyblockv1alpha2.ControlPlaneOps{
		ObjectMeta: metav1.ObjectMeta{Name: "a-restart", Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneOpsSpec{
			ControlPlaneRef: SingletonName,
			Action:          simplyblockv1alpha2.ControlPlaneOpsActionRestart,
			Restart: &simplyblockv1alpha2.RestartSpec{
				Components: []string{ComponentTasks},
			},
		},
	}
	if err := apiClient.Create(ctx, ops); err != nil {
		t.Fatalf("create the operation: %v", err)
	}

	ops.Spec.Restart.Components = []string{ComponentTasks, ComponentWebAPI}
	if err := apiClient.Update(ctx, ops); err == nil {
		t.Error("an essential component was added to the scope after admission, which " +
			"would restart the management API without the drain that scope requires")
	}
}

// newLiveControlPlane creates the singleton with the given tls block.
func newLiveControlPlane(t *testing.T, tls simplyblockv1alpha2.ControlPlaneTLS) (client.Client, *simplyblockv1alpha2.ControlPlane) {
	t.Helper()
	apiClient := apiServer(t)
	cp := &simplyblockv1alpha2.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: freshNamespace(t, apiClient)},
		Spec: simplyblockv1alpha2.ControlPlaneSpec{
			Source: simplyblockv1alpha2.ControlPlaneSource{
				Local: &simplyblockv1alpha2.LocalControlPlane{Image: testImage, TLS: tls},
			},
		},
	}
	if err := apiClient.Create(context.Background(), cp); err != nil {
		t.Fatalf("create the control plane: %v", err)
	}
	return apiClient, cp
}

// spec.source.local.tls.enableTLS is immutable: the database and every storage
// node are built with it, so changing it is recreating the control plane.
func TestControlPlaneCELRefusesToChangeTLS(t *testing.T) {
	apiClient, cp := newLiveControlPlane(t, simplyblockv1alpha2.ControlPlaneTLS{})

	cp.Spec.Source.Local.TLS.EnableTLS = ptr.To(false)
	err := apiClient.Update(context.Background(), cp)
	if err == nil {
		t.Fatal("TLS was turned off on a live control plane")
	}
	if !strings.Contains(err.Error(), "tls.enableTLS is immutable") {
		t.Errorf("denied with %q, want the enableTLS immutability rule", err)
	}
}

// spec.source.local.tls.enableMutualTLS is immutable for the same reason: the
// FoundationDB peers and every caller agree on client certificates at install.
func TestControlPlaneCELRefusesToChangeMutualTLS(t *testing.T) {
	apiClient, cp := newLiveControlPlane(t, simplyblockv1alpha2.ControlPlaneTLS{})

	cp.Spec.Source.Local.TLS.EnableMutualTLS = ptr.To(false)
	err := apiClient.Update(context.Background(), cp)
	if err == nil {
		t.Fatal("mutual TLS was turned off on a live control plane")
	}
	if !strings.Contains(err.Error(), "tls.enableMutualTLS is immutable") {
		t.Errorf("denied with %q, want the enableMutualTLS immutability rule", err)
	}
}

// Restating the block as it already is admits, which is what a Helm upgrade does.
func TestControlPlaneCELAdmitsTheSameTLSAgain(t *testing.T) {
	apiClient, cp := newLiveControlPlane(t, simplyblockv1alpha2.ControlPlaneTLS{
		EnableTLS: ptr.To(true), EnableMutualTLS: ptr.To(false),
	})

	cp.Spec.Source.Local.Replicas = ptr.To(int32(2))
	if err := apiClient.Update(context.Background(), cp); err != nil {
		t.Fatalf("an edit that leaves tls alone was denied: %v", err)
	}
}

// The management API's minimum TLS version is the one TLS decision a live
// control plane may change: a client that lacks TLS 1.3 can appear after the
// install.
func TestControlPlaneCELAdmitsChangingTheMinimumTLSVersion(t *testing.T) {
	apiClient, cp := newLiveControlPlane(t, simplyblockv1alpha2.ControlPlaneTLS{})

	cp.Spec.Source.Local.TLS.MinVersion = simplyblockv1alpha2.ControlPlaneTLS12
	if err := apiClient.Update(context.Background(), cp); err != nil {
		t.Fatalf("lowering the management API's minimum TLS version was denied: %v", err)
	}
}

// A HostMaintenance window names the worker it is for, and it names it at
// admission: Holding labels that worker's pods and Releasing unlabels them, so
// an operation admitted without a worker, or re-pointed at another one, would
// hold one host and release a different one.
//
// U-63 and U-64 in test-plan-fdb-host-maintenance.md.
func TestControlPlaneOpsCELRequiresTheWorkerForHostMaintenance(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	ops := &simplyblockv1alpha2.ControlPlaneOps{
		ObjectMeta: metav1.ObjectMeta{Name: "a-window-without-a-worker", Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneOpsSpec{
			ControlPlaneRef: SingletonName,
			Action:          simplyblockv1alpha2.ControlPlaneOpsActionHostMaintenance,
		},
	}
	err := apiClient.Create(ctx, ops)
	if err == nil {
		t.Fatal("a HostMaintenance window was admitted without spec.hostMaintenance, " +
			"so Holding has no worker whose pods to label")
	}
	if !strings.Contains(err.Error(), "spec.hostMaintenance") {
		t.Errorf("the refusal does not name the missing block: %v", err)
	}
}

func TestControlPlaneOpsCELFreezesTheWorker(t *testing.T) {
	ctx := context.Background()
	apiClient := apiServer(t)
	namespace := freshNamespace(t, apiClient)

	ops := &simplyblockv1alpha2.ControlPlaneOps{
		ObjectMeta: metav1.ObjectMeta{Name: "a-window", Namespace: namespace},
		Spec: simplyblockv1alpha2.ControlPlaneOpsSpec{
			ControlPlaneRef: SingletonName,
			Action:          simplyblockv1alpha2.ControlPlaneOpsActionHostMaintenance,
			HostMaintenance: &simplyblockv1alpha2.HostMaintenanceSpec{
				WorkerNode: "worker-1.example.internal",
			},
		},
	}
	if err := apiClient.Create(ctx, ops); err != nil {
		t.Fatalf("create the window: %v", err)
	}

	t.Run("the worker cannot be swapped", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.HostMaintenance.WorkerNode = "worker-2.example.internal"
		if err := apiClient.Update(ctx, edited); err == nil {
			t.Error("the worker was changed after admission, so Holding labeled one host's " +
				"pods and Releasing would unlabel another's")
		}
	})

	t.Run("the block cannot be cleared", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.HostMaintenance = nil
		if err := apiClient.Update(ctx, edited); err == nil {
			t.Error("spec.hostMaintenance was cleared after admission, which is what every " +
				"later step would then dereference")
		}
	})

	t.Run("abort stays settable", func(t *testing.T) {
		edited := ops.DeepCopy()
		edited.Spec.Abort = true
		if err := apiClient.Update(ctx, edited); err != nil {
			t.Errorf("spec.abort could not be set on a window: %v", err)
		}
	})
}

// A receiver names exactly one channel. None is a receiver that delivers
// nowhere while looking configured, and two is a receiver whose AlertmanagerConfig
// would carry an integration nobody can tell was meant.
func TestControlPlaneCELChecksAlertReceivers(t *testing.T) {
	apiClient := apiServer(t)
	slack := &simplyblockv1alpha2.SlackAlertReceiver{
		WebhookURL: simplyblockv1alpha2.AlertSecretKeyRef{Name: "slack-webhook", Key: "url"},
	}
	teams := &simplyblockv1alpha2.MSTeamsAlertReceiver{
		WebhookURL: simplyblockv1alpha2.AlertSecretKeyRef{Name: "teams-webhook", Key: "url"},
	}

	for _, tc := range []struct {
		name       string
		receiver   simplyblockv1alpha2.AlertReceiver
		wantReason string
	}{
		{name: "one channel", receiver: simplyblockv1alpha2.AlertReceiver{Name: "oncall", Slack: slack}},
		{
			name:     "named severities",
			receiver: simplyblockv1alpha2.AlertReceiver{Name: "oncall", Severities: []string{"critical"}, MSTeams: teams},
		},
		{
			name:       "no channel",
			receiver:   simplyblockv1alpha2.AlertReceiver{Name: "oncall"},
			wantReason: "exactly one of slack, msteams, email, pagerduty and webhook",
		},
		{
			name:       "two channels",
			receiver:   simplyblockv1alpha2.AlertReceiver{Name: "oncall", Slack: slack, MSTeams: teams},
			wantReason: "exactly one of slack, msteams, email, pagerduty and webhook",
		},
		{
			name:       "a severity no rule fires with",
			receiver:   simplyblockv1alpha2.AlertReceiver{Name: "oncall", Severities: []string{"page"}, Slack: slack},
			wantReason: "severities[0]",
		},
		{
			name:       "a name that cannot name an object",
			receiver:   simplyblockv1alpha2.AlertReceiver{Name: "On Call", Slack: slack},
			wantReason: "name",
		},
		{
			name: "a webhook Secret with no key",
			receiver: simplyblockv1alpha2.AlertReceiver{Name: "oncall", Slack: &simplyblockv1alpha2.SlackAlertReceiver{
				WebhookURL: simplyblockv1alpha2.AlertSecretKeyRef{Name: "slack-webhook"},
			}},
			wantReason: "webhookURL.key",
		},
		{
			name: "a smarthost without a port",
			receiver: simplyblockv1alpha2.AlertReceiver{Name: "mail", Email: &simplyblockv1alpha2.EmailAlertReceiver{
				To: "a@example.com", From: "b@example.com", Smarthost: "smtp.example.com",
			}},
			wantReason: "smarthost",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cp := &simplyblockv1alpha2.ControlPlane{
				ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: freshNamespace(t, apiClient)},
				Spec: simplyblockv1alpha2.ControlPlaneSpec{Source: simplyblockv1alpha2.ControlPlaneSource{
					Local: &simplyblockv1alpha2.LocalControlPlane{
						Image: testImage,
						Alerting: &simplyblockv1alpha2.ControlPlaneAlerting{
							Receivers: []simplyblockv1alpha2.AlertReceiver{tc.receiver},
						},
					},
				}},
			}
			err := apiClient.Create(context.Background(), cp)
			switch {
			case tc.wantReason == "" && err != nil:
				t.Fatalf("a legal receiver was denied: %v", err)
			case tc.wantReason != "" && err == nil:
				t.Fatal("the receiver was admitted")
			case tc.wantReason != "" && !strings.Contains(err.Error(), tc.wantReason):
				t.Errorf("denied with %q, want %q", err, tc.wantReason)
			}
		})
	}
}

func TestControlPlaneCELRefusesTwoReceiversOfOneName(t *testing.T) {
	apiClient := apiServer(t)
	slack := &simplyblockv1alpha2.SlackAlertReceiver{
		WebhookURL: simplyblockv1alpha2.AlertSecretKeyRef{Name: "slack-webhook", Key: "url"},
	}
	cp := &simplyblockv1alpha2.ControlPlane{
		ObjectMeta: metav1.ObjectMeta{Name: SingletonName, Namespace: freshNamespace(t, apiClient)},
		Spec: simplyblockv1alpha2.ControlPlaneSpec{Source: simplyblockv1alpha2.ControlPlaneSource{
			Local: &simplyblockv1alpha2.LocalControlPlane{
				Image: testImage,
				Alerting: &simplyblockv1alpha2.ControlPlaneAlerting{Receivers: []simplyblockv1alpha2.AlertReceiver{
					{Name: "oncall", Slack: slack}, {Name: "oncall", Slack: slack},
				}},
			},
		}},
	}
	if err := apiClient.Create(context.Background(), cp); err == nil {
		t.Error("two receivers named oncall were admitted, and they would write one AlertmanagerConfig")
	}
}
