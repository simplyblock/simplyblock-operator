// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The ControlPlane reconciler: the installation machine, the steady state it
// settles into, and the finalizer that refuses while clusters still exist.
//
// Nothing here blocks. A step that is not finished requeues, and the step it is
// on is in the status, so a controller restart resumes rather than restarts.
//
// Two paths leave Reconcile, and they are different in what the operator owns.
// A managed control plane is installed, watched, and re-applied on every pass,
// which is what puts back an object somebody deleted and corrects one somebody
// edited, and it is why no operation exists for checking the install. A remote
// one is resolved, probed, and reported, and the operator touches nothing behind
// its endpoint.
//
// design-controlplane.md §4 is the specification.

package controlplane

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/simplyblock/atlas/statemachine"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// FinalizerControlPlane is what holds a deletion while any StorageCluster in
	// the namespace still exists, and what gives the controller a pass to delete
	// the cluster-scoped objects the garbage collector will not.
	FinalizerControlPlane = utils.ControlPlaneFinalizer

	// steadyStateInterval is how often a settled control plane is probed. It is
	// also the resolution at which an outage is noticed, which is the reason it
	// is not longer.
	steadyStateInterval = 30 * time.Second

	// installAdvance is how long a pass that moved the machine forward waits.
	// The status write this pass made is itself a change the controller watches,
	// so this is the backstop for the event rather than the path the next step
	// normally arrives on.
	installAdvance = time.Second

	// installRetry is how long a held installation step waits before looking
	// again at something it cannot hurry.
	installRetry = 15 * time.Second
)

// ControlPlaneReconciler reconciles the singleton ControlPlane.
type ControlPlaneReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Prober performs the readiness and version reads. It is an interface so the
	// phase branches can be exercised without an HTTP server.
	Prober Prober

	// ImageMirrorRegistry is the registry every image this install deploys is
	// pulled from on an air-gapped cluster. Empty keeps the upstream registries.
	ImageMirrorRegistry string

	// NUMAPluginImage is the NUMA device plugin's image. Empty keeps the image
	// the embedded manifest names.
	NUMAPluginImage string

	// Now, when set, is the clock the tasks hold is measured against. Nil is
	// time.Now; a test sets it to move time without waiting.
	Now func() time.Time

	// OpenShift is whether the cluster is an OpenShift one. It decides the
	// SELinux type the NUMA device plugin runs with (numaplugin.go), and
	// whether a leftover anyuid SCC grant is removed (scc.go).
	OpenShift bool

	// CAChain is the issuer chain the operator was started with. The zero
	// value is the default chain.
	CAChain prerequisites.CAChain

	// announced holds what this process has already reported once: the
	// unbounded volumes and the nodes lacking a ready storage plugin.
	announced sync.Map
}

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplanes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplanes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=controlplanes/finalizers,verbs=update
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=storageclusters,verbs=get;list;watch
// The control plane's workloads are written in the ControlPlane's namespace,
// which admission holds to the operator's own, so the writes are a Role there
// (namespace=system, which Kustomize and the chart replace) and only the reads
// the informers need are cluster-wide (#204).
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments;statefulsets;daemonsets,verbs=create;update;patch;delete,namespace=system
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=serviceaccounts;configmaps;services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings;clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;patch;delete;escalate;bind
// +kubebuilder:rbac:groups=apps.foundationdb.org,resources=foundationdbclusters;foundationdbbackups,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=create
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;patch,resourceNames=foundationdbbackups.apps.foundationdb.org;foundationdbclusters.apps.foundationdb.org;foundationdbrestores.apps.foundationdb.org;certificaterequests.cert-manager.io;certificates.cert-manager.io;challenges.acme.cert-manager.io;clusterissuers.cert-manager.io;issuers.cert-manager.io;orders.acme.cert-manager.io;volumesnapshotclasses.snapshot.storage.k8s.io;volumesnapshotcontents.snapshot.storage.k8s.io;volumesnapshots.snapshot.storage.k8s.io;volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io;volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io;volumegroupsnapshots.groupsnapshot.storage.k8s.io;alertmanagerconfigs.monitoring.coreos.com;alertmanagers.monitoring.coreos.com;podmonitors.monitoring.coreos.com;probes.monitoring.coreos.com;prometheusagents.monitoring.coreos.com;prometheuses.monitoring.coreos.com;prometheusrules.monitoring.coreos.com;scrapeconfigs.monitoring.coreos.com;servicemonitors.monitoring.coreos.com;thanosrulers.monitoring.coreos.com
// +kubebuilder:rbac:groups=cert-manager.io,resources=clusterissuers,verbs=get;create;patch
// +kubebuilder:rbac:groups=monitoring.coreos.com,resources=prometheuses;alertmanagers;alertmanagerconfigs;servicemonitors;podmonitors;prometheusrules,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;patch;delete
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;create;patch
// +kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch;create;patch
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingwebhookconfigurations,verbs=get;create;patch

// The control plane's local storage driver (design-controlplane-storage.md
// §7.3) runs in the control plane's namespace, under the DaemonSet writes
// above. Its class is reserved by an admission policy, which is only applied:
// nothing reads it back or removes it. A volume whose node is gone loses its
// finalizer through a patch of the PV and is then deleted. AwaitingStorage
// reads the capacity the plugin publishes.
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;create;patch
// +kubebuilder:rbac:groups="",resources=persistentvolumes,verbs=get;list;watch;patch;delete
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csistoragecapacities,verbs=get;list;watch

// Reconcile advances the control plane by at most one step.
func (r *ControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var cp simplyblockv1alpha2.ControlPlane
	if err := r.Get(ctx, req.NamespacedName, &cp); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !cp.DeletionTimestamp.IsZero() {
		return r.finalize(ctx, &cp)
	}

	// The limit is one per Kubernetes cluster (§3.1), whatever the objects are
	// named and wherever they are. Each of a second one would apply the same fixed-name
	// cluster-scoped roles and bindings under the same managed-by label, so they
	// would overwrite each other's and either one's finalizer would delete what
	// the other needs.
	//
	// The check runs before the finalizer is taken, for the reason
	// SimplyblockDriver gives for the same ordering: a finalizer on the duplicate
	// would delete the holder's cluster-scoped objects when somebody removed the
	// duplicate, which is the opposite of what removing a duplicate should do.
	holder, err := r.deploymentHolder(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	// An empty holder means the list came back without the object this reconcile
	// just read, which is a stale cache rather than a second control plane.
	// Refusing on it would stall an install behind a message naming nobody, so
	// the object in hand is taken as the holder and the next pass corrects it.
	if holder.Name != "" && holder != client.ObjectKeyFromObject(&cp) {
		message := fmt.Sprintf(
			"a Kubernetes cluster holds one ControlPlane, and %s/%s holds it",
			holder.Namespace, holder.Name)
		r.emit(&cp, corev1.EventTypeWarning, DuplicateControlPlane, message)
		return ctrl.Result{RequeueAfter: steadyStateInterval}, r.report(ctx, &cp,
			simplyblockv1alpha2.ControlPlanePhaseInstalling, message)
	}

	if err := r.ensureFinalizer(ctx, &cp); err != nil {
		return ctrl.Result{}, err
	}

	// The task runner's budget is written before anything else a pass applies,
	// and by itself, so that the hold on the runner is released on time whatever
	// the rest of the pass runs into (taskshold.go). Everything below can return
	// early: the NUMA plugin, a missing prerequisite, and the host maintenance
	// that runs exactly while a worker is being drained.
	if isLocal(&cp) {
		if err := r.applyTasksBudget(ctx, &cp); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.applyNUMAPlugin(ctx, &cp); err != nil {
		return ctrl.Result{}, err
	}

	switch {
	case isManaged(&cp):
		return r.reconcileManaged(ctx, &cp)
	case isLocal(&cp):
		return r.reconcileLocal(ctx, &cp)
	default:
		// The API's CEL rule refuses this at admission, so reaching it means an
		// object written before the rule shipped or one a conversion produced.
		// It holds and says so rather than picking a mode on the user's behalf.
		return ctrl.Result{RequeueAfter: steadyStateInterval}, r.report(ctx, &cp,
			simplyblockv1alpha2.ControlPlanePhaseInstalling,
			"spec.source names neither a local nor a managed control plane, so there is "+
				"nothing to install and nowhere to probe")
	}
}

// reconcileManaged resolves the endpoint, probes it, and reports. The operator
// installs no control plane and owns no components here, so status.components stays empty
// and the probe is the only signal: the phase is Available or Unavailable, and
// Degraded is unreachable (§4.3).
func (r *ControlPlaneReconciler) reconcileManaged(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	access, err := resolveManaged(ctx, r.Client, cp)
	if err != nil {
		var credentials *credentialsError
		reason := EndpointUnreachable
		if errorsAs(err, &credentials) {
			reason = CredentialsError
		}
		r.emit(cp, corev1.EventTypeWarning, reason, err.Error())
		return ctrl.Result{RequeueAfter: steadyStateInterval}, r.report(ctx, cp,
			simplyblockv1alpha2.ControlPlanePhaseUnavailable, err.Error())
	}

	ok, message := r.probe(ctx, cp.Namespace, access)
	phase := simplyblockv1alpha2.ControlPlanePhaseAvailable
	if !ok {
		phase = simplyblockv1alpha2.ControlPlanePhaseUnavailable
	}

	r.announce(cp, phase, message)
	return ctrl.Result{RequeueAfter: steadyStateInterval}, r.publish(ctx, cp, statusUpdate{
		phase:    phase,
		message:  message,
		endpoint: access.endpoint,
		version:  r.version(ctx, access),
		probed:   true,
	})
}

// reconcileLocal runs the installation machine, and then the steady state it
// settles into.
func (r *ControlPlaneReconciler) reconcileLocal(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	// The add-ons the install depends on are detected before the first step.
	// Missing ones are installed where allowed, and the install holds until the
	// cluster serves them: creating an object of a kind the API server does not
	// know is an error on every attempt, not a wait.
	if held, message, err := r.ensurePrerequisites(ctx, cp); err != nil {
		return ctrl.Result{}, err
	} else if held {
		r.emit(cp, corev1.EventTypeWarning, PrerequisiteMissing, message)
		return ctrl.Result{RequeueAfter: installRetry}, r.report(ctx, cp,
			simplyblockv1alpha2.ControlPlanePhaseInstalling, message)
	}

	// A cordoned worker that runs FoundationDB pods gets a maintenance window,
	// and an uncordoned one has its window called off or its record removed
	// (controlplane_hostmaintenance.go). It runs before the install machine
	// because a Node event is what reaches it, and the install's own steps are
	// unaffected by it.
	if err := r.reconcileHostMaintenance(ctx, cp); err != nil {
		return ctrl.Result{}, err
	}

	if cp.Status.Phase != simplyblockv1alpha2.ControlPlanePhaseInstalling &&
		cp.Status.Phase != "" {
		return r.steadyState(ctx, cp)
	}
	return r.install(ctx, cp)
}

// install advances the installation machine by at most one step.
func (r *ControlPlaneReconciler) install(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	machine, err := statemachine.NewFromSnapshot(ctx, installGraph(),
		statemachine.FromKube[installStep](cp.Status.Step))
	if err != nil {
		// An unrecognized step is a downgrade, a hand-edited object, or a rename
		// that shipped without a conversion, and none of them resolve by
		// reconciling again. Restarting the install is the safe answer here and
		// not elsewhere in this group: every step is an apply, so re-entering
		// the first one re-applies to the same result.
		return r.enterStepAt(ctx, cp, installGraph().Initial)
	}
	defer machine.Close()

	// A machine is born already in its initial state, so that state's entry hook
	// never runs and no deadline is set for it. Setting one on the first pass is
	// what stops the first step being the one step that cannot time out.
	if cp.Status.Step.State == "" {
		return r.enterStepAt(ctx, cp, machine.CurrentState())
	}

	current := machine.CurrentState()

	// An install an older operator left at ApplyingFoundationDB, before its
	// database was applied and with no class chosen, goes back to choose one:
	// its claims do not exist yet, so the class can still be decided.
	if current == stepApplyingFoundationDB && storageClassOf(cp) == "" {
		exists, err := r.databaseExists(ctx, cp)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !exists {
			return r.enterStepAt(ctx, cp, stepApplyingStorage)
		}
	}

	// The step is not abandoned once it outlives its deadline. An install that
	// has outrun its budget is still the only path to a working control plane,
	// and there is nothing to roll back to: the deadline is a detection
	// mechanism rather than a recovery one, and what it produces is the event
	// and the message. The step keeps being performed, so the install continues
	// once whatever held it is fixed.
	overdue := ""
	if machine.TimeoutReached() {
		overdue = fmt.Sprintf("step %s outlived its deadline", current)
		r.emit(cp, corev1.EventTypeWarning, StepDeadlineExceeded, overdue)
	}

	done, held, err := r.performInstallStep(ctx, cp, current)
	var failure *installFailure
	if errorsAs(err, &failure) {
		// The install stops here. No requeue is scheduled because nothing a
		// timer finds will differ. The Job watch and the generation predicate
		// wake the reconcile when the Job is removed or the spec changes, which
		// are the two things the message asks for.
		r.emit(cp, corev1.EventTypeWarning, InstallationFailed, failure.message)
		return ctrl.Result{}, r.report(ctx, cp,
			simplyblockv1alpha2.ControlPlanePhaseInstalling, failure.message)
	}
	if err != nil {
		if overdue != "" {
			// The error goes to the log through the requeue. The status keeps
			// saying the step is overdue, which is what an operator acts on.
			return ctrl.Result{}, errors.Join(err, r.report(ctx, cp,
				simplyblockv1alpha2.ControlPlanePhaseInstalling, fmt.Sprintf("%s: %v", overdue, err)))
		}
		return ctrl.Result{}, err
	}
	if !done {
		r.emit(cp, corev1.EventTypeNormal, AwaitingDependency, held)
		if overdue != "" {
			held = fmt.Sprintf("%s: %s", overdue, held)
		}
		return ctrl.Result{RequeueAfter: installRetry}, r.report(ctx, cp,
			simplyblockv1alpha2.ControlPlanePhaseInstalling, held)
	}

	next, ok := nextStep(machine)
	if !ok {
		// AwaitingAPI is the last install step, and finishing it is what makes
		// the control plane Available. Steady state records the step Installed.
		return r.steadyState(ctx, cp)
	}
	if err := machine.TransitionTo(ctx, next); err != nil {
		return ctrl.Result{}, fmt.Errorf("enter step %s: %w", next, err)
	}
	r.recordStepDuration(cp, current)
	snapshot := statemachine.ToKube(machine.Snapshot())
	return ctrl.Result{RequeueAfter: installAdvance}, r.recordStep(ctx, cp, next, snapshot.Deadline)
}

// performInstallStep does what one step is for, and reports whether the step is
// finished. A step that is not finished returns what it is waiting on, which is
// read from the thing being waited for so that a stalled install names the
// dependency rather than the operator.
func (r *ControlPlaneReconciler) performInstallStep(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, current installStep,
) (done bool, held string, err error) {
	// The steps after the storage steps apply the plugin again too, so a
	// setting the database's claims fail on, such as an unreachable KMIP
	// endpoint, is corrected during the install. An unchanged apply changes
	// nothing on the server.
	if current != stepApplyingStorage && current != stepAwaitingStorage && usesLocalStorage(cp) {
		if err := r.applyStorageOrReport(ctx, cp); err != nil {
			return false, "", err
		}
	}
	switch current {
	case stepApplyingStorage:
		if err := r.recordChosenClass(ctx, cp); err != nil {
			return false, "", err
		}
		if !usesLocalStorage(cp) {
			return true, "", nil
		}
		if err := r.applyStorageOrReport(ctx, cp); err != nil {
			return false, "", err
		}
		return true, "", nil

	case stepAwaitingStorage:
		if !usesLocalStorage(cp) {
			return true, "", nil
		}
		// Applied again on every pass, so a plugin an earlier operator built
		// wrong is repaired by this one rather than awaited forever. An
		// unchanged apply changes nothing on the server.
		if err := r.applyStorageOrReport(ctx, cp); err != nil {
			return false, "", err
		}
		return r.awaitLocalStorage(ctx, cp)

	case stepApplyingFoundationDB:
		// Checked before the database exists and not after: a running database
		// that loses a domain is one to keep reconciling, not one to hold.
		if health, err := readFoundationDB(ctx, r.Client, cp.Namespace); err != nil {
			return false, "", err
		} else if !health.found {
			held, err := fdbFaultDomainShortfall(ctx, r.Client, cp)
			if err != nil || held != "" {
				return false, held, err
			}
		}
		spread, err := decideFDBSpread(ctx, r.Client, cp, coordinatorCount(foundationDBSpecOf(cp)))
		if err != nil {
			return false, "", err
		}
		return true, "", applyAll(ctx, r.Client, cp, r.Scheme, foundationDBObjects(cp, spread))

	case stepAwaitingFoundationDB:
		health, err := readFoundationDB(ctx, r.Client, cp.Namespace)
		if err != nil {
			return false, "", err
		}
		if waiting := health.waitingOn(); waiting != "" {
			return false, waiting, nil
		}
		return true, "", nil

	case stepBuildingIndices:
		return r.buildIndices(ctx, cp)

	case stepApplyingAPI:
		return true, "", r.applyManagementAPI(ctx, cp)

	case stepAwaitingAPI:
		access, err := localAccess(cp)
		if err != nil {
			return false, err.Error(), nil
		}
		ok, message := r.probe(ctx, cp.Namespace, access)
		if !ok {
			return false, fmt.Sprintf("the management API is not answering yet: %s", message), nil
		}
		return true, "", nil

	default:
		return false, "", fmt.Errorf("unknown installation step %q", current)
	}
}

// steadyState re-applies what the install created, probes readiness, and
// republishes the endpoint, the version, and the component counts.
//
// Re-applying is what keeps an object somebody deleted or edited from staying
// that way, and it is why no operation exists for checking the install (§6).
func (r *ControlPlaneReconciler) steadyState(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	// The database's size is decided before anything is applied, because the
	// apply is what hands a change to the FoundationDB operator and a held
	// change has to be applied at the count the database already runs.
	scale, err := r.decideFDBScale(ctx, cp)
	if err != nil {
		return ctrl.Result{}, err
	}
	// So is its fault domain: a label the workers do not support is refused,
	// and everything is rendered with the one the database runs.
	domain, err := decideFDBFaultDomain(ctx, r.Client, cp)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.applySized(ctx, withFaultDomainLabel(cp, domain.label), scale.apply); err != nil {
		return ctrl.Result{}, err
	}
	r.announceScale(cp, scale)
	r.announceFaultDomain(cp, domain)

	// An installed control plane is reached on the Service this install created,
	// so there is no token to present -- and, where it serves TLS, the CA this
	// deployment minted, which no system trust store holds.
	access, err := localAccess(cp)
	if err != nil {
		r.announce(cp, simplyblockv1alpha2.ControlPlanePhaseDegraded, err.Error())
		return ctrl.Result{RequeueAfter: steadyStateInterval}, nil
	}
	ok, message := r.probe(ctx, cp.Namespace, access)

	components, err := observe(ctx, r.Client, cp.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}
	var localStorage *simplyblockv1alpha2.ControlPlaneLocalStorageStatus
	if usesLocalStorage(cp) {
		report, err := r.observeLocalStorage(ctx, cp)
		if err != nil {
			return ctrl.Result{}, err
		}
		components = append(components, report.component)
		localStorage = &report.status
	}
	r.recordComponents(cp.Namespace, components)

	phase, reason := derivePhase(ok, message, components)
	r.announce(cp, phase, reason)

	peer, err := r.peerAPIReport(ctx, cp)
	if err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: steadyStateInterval}, r.publish(ctx, cp, statusUpdate{
		phase:        phase,
		message:      reason,
		endpoint:     access.endpoint,
		version:      r.version(ctx, access),
		components:   components,
		localStorage: localStorage,
		probed:       true,
		installed:    true,
		peerAPI:      peer,
		conditions:   append(scaleConditions(cp, scale), domain.conditions()...),
		// A control plane that names no label carries no word on one.
		staleConditions: domain.staleConditions(),
	})
}

// applyEverything writes every object of every step as the spec asks for it,
// which is the re-apply steady state performs. The order is the installation's,
// because the dependencies between the objects do not change once they exist.
func (r *ControlPlaneReconciler) applyEverything(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) error {
	return r.applySized(ctx, cp, coordinatorCount(foundationDBSpecOf(cp)))
}

// applySized is applyEverything with the database at the coordinator count the
// scale decision allows, which differs from the spec's while a change is held.
func (r *ControlPlaneReconciler) applySized(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, processes int64,
) error {
	// A holder that could not be labeled leaves the plugin's DaemonSet as it
	// is and nothing else: the pass goes on, and returns the failure at its end
	// so that it is retried.
	var unlabeled error
	if usesLocalStorage(cp) {
		if err := r.applyLocalStorage(ctx, cp); err != nil {
			r.emit(cp, corev1.EventTypeWarning, ControlPlaneStorageUnavailable, err.Error())
			if !errors.Is(err, errHolderNotLabeled) {
				return err
			}
			unlabeled = err
		}
	}
	// The spread is sized by the same count as the cluster: a held change
	// reaches neither the process counts nor the pod templates.
	spread, err := decideFDBSpread(ctx, r.Client, cp, processes)
	if err != nil {
		return err
	}
	if err := applyAll(ctx, r.Client, cp, r.Scheme, sizedFoundationDBObjects(cp, spread, processes)); err != nil {
		return err
	}
	api, err := r.applyManagementAPIObjects(ctx, cp)
	if err != nil {
		return err
	}
	if err := r.removePeerObjects(ctx, cp, api); err != nil {
		return err
	}
	if err := r.removeObjectStore(ctx, cp.Namespace); err != nil {
		return err
	}
	if !cp.Spec.Source.Local.MonitoringEnabled() {
		if err := r.removeFDBExporter(ctx, cp.Namespace); err != nil {
			return err
		}
	}
	if err := r.removeRetiredReceivers(ctx, cp); err != nil {
		return err
	}
	if err := r.removeAnyUIDSCCBinding(ctx, cp.Namespace); err != nil {
		return err
	}
	return unlabeled
}

// probe performs the readiness read and records what it cost.
func (r *ControlPlaneReconciler) probe(
	ctx context.Context, namespace string, access managedAccess,
) (bool, string) {
	prober := r.Prober
	if prober == nil {
		prober = &HTTPProber{Token: access.token, Client: access.client}
	}

	started := time.Now()
	ok, message := prober.Ready(ctx, access.endpoint)
	controlPlaneProbeDuration.WithLabelValues(namespace).Observe(time.Since(started).Seconds())

	if ok {
		controlPlaneReadyState.WithLabelValues(namespace).Set(1)
	} else {
		controlPlaneReadyState.WithLabelValues(namespace).Set(0)
		controlPlaneProbeFailures.WithLabelValues(namespace, probeFailureReason(message)).Inc()
	}
	return ok, message
}

// version reads what the management API reports. A read that fails publishes
// nothing rather than clearing what was published, because a version the
// operator could not confirm this pass is not a version that changed.
func (r *ControlPlaneReconciler) version(ctx context.Context, access managedAccess) string {
	prober := r.Prober
	if prober == nil {
		prober = &HTTPProber{Token: access.token, Client: access.client}
	}
	version, err := prober.Version(ctx, access.endpoint)
	if err != nil {
		return ""
	}
	return version
}

// statusUpdate is what one pass concluded, applied to the object as a whole so
// that the phase and the evidence behind it are never written apart.
type statusUpdate struct {
	phase      simplyblockv1alpha2.ControlPlanePhase
	message    string
	endpoint   string
	version    string
	components []simplyblockv1alpha2.ControlPlaneComponentStatus

	// localStorage is the local storage driver's report, set while the
	// control plane's class is the driver's and nil otherwise.
	localStorage *simplyblockv1alpha2.ControlPlaneLocalStorageStatus

	// probed says whether this pass ran the readiness probe, which is what makes
	// status.lastChecked mean what it says.
	probed bool

	// installed marks the installation complete, which a local control plane
	// in steady state is.
	installed bool

	// peerAPI is status.peerAPI, nil when the control plane publishes none.
	peerAPI *simplyblockv1alpha2.ControlPlanePeerAPIStatus

	// conditions are set on the status, each replacing the one of its type and
	// keeping its transition time where nothing but the time changed. A pass
	// that computed none leaves the conditions as they are.
	conditions []metav1.Condition
	// staleConditions are the condition types taken off the status.
	staleConditions []string
}

// publish writes the conclusion of one pass.
func (r *ControlPlaneReconciler) publish(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, update statusUpdate,
) error {
	return r.writeStatus(ctx, cp, func(status *simplyblockv1alpha2.ControlPlaneStatus) {
		status.Phase = update.phase
		status.Message = update.message
		status.Endpoint = update.endpoint
		status.Components = update.components
		status.PeerAPI = update.peerAPI
		status.LocalStorage = update.localStorage
		if update.version != "" {
			status.Version = update.version
		}
		if update.probed {
			now := metav1.Now()
			status.LastChecked = &now
		}
		if update.installed {
			status.Step = statemachine.KubeSnapshot{
				State: string(simplyblockv1alpha2.ControlPlaneStepInstalled),
			}
		}
		for _, condition := range update.conditions {
			condition.ObservedGeneration = cp.Generation
			meta.SetStatusCondition(&status.Conditions, condition)
		}
		for _, conditionType := range update.staleConditions {
			meta.RemoveStatusCondition(&status.Conditions, conditionType)
		}
	})
}

// report writes a phase and its reason and nothing else, which is what a pass
// that reached no conclusion about the endpoint or the components owes.
func (r *ControlPlaneReconciler) report(
	ctx context.Context,
	cp *simplyblockv1alpha2.ControlPlane,
	phase simplyblockv1alpha2.ControlPlanePhase,
	message string,
) error {
	return r.writeStatus(ctx, cp, func(status *simplyblockv1alpha2.ControlPlaneStatus) {
		status.Phase = phase
		status.Message = message
	})
}

// recordStep persists the step and its deadline before the side effect that step
// performs, which is the write-ahead record every multi-step operation in this
// group keeps.
func (r *ControlPlaneReconciler) recordStep(
	ctx context.Context,
	cp *simplyblockv1alpha2.ControlPlane,
	next installStep,
	stepDeadline *metav1.Time,
) error {
	return r.writeStatus(ctx, cp, func(status *simplyblockv1alpha2.ControlPlaneStatus) {
		status.Phase = simplyblockv1alpha2.ControlPlanePhaseInstalling
		status.Step = statemachine.KubeSnapshot{State: string(next), Deadline: stepDeadline}
	})
}

// enterStepAt sets a step's deadline from the graph's budget and persists it. It
// is what the first pass of an install does, and what a status carrying a step
// nothing recognizes is reset to.
func (r *ControlPlaneReconciler) enterStepAt(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane, step installStep,
) (ctrl.Result, error) {
	budget, ok := installStepBudgets[step]
	if !ok {
		budget = applyingFoundationDBDeadline
	}
	stepDeadline := metav1.NewTime(time.Now().Add(budget))
	return ctrl.Result{RequeueAfter: installAdvance}, r.recordStep(ctx, cp, step, &stepDeadline)
}

// nextStep is the step that follows the current one. The installation graph is a
// line, so the first edge is the only edge, and no edge means the step is
// terminal.
func nextStep(machine *statemachine.Machine[installStep]) (installStep, bool) {
	for next := range machine.AllowedTransitions() {
		return next, true
	}
	return machine.CurrentState(), false
}

// recordStepDuration measures how long a step took from the budget it was given
// and the deadline left on it. The deadline is already persisted, so the
// arithmetic costs the API no second timestamp.
func (r *ControlPlaneReconciler) recordStepDuration(
	cp *simplyblockv1alpha2.ControlPlane, step installStep,
) {
	budget, ok := installStepBudgets[step]
	if !ok || cp.Status.Step.Deadline == nil {
		return
	}
	remaining := time.Until(cp.Status.Step.Deadline.Time)
	spent := budget - remaining
	if spent < 0 {
		return
	}
	controlPlaneInstallStepDuration.
		WithLabelValues(cp.Namespace, string(step)).Observe(spent.Seconds())
}

// recordComponents publishes each component's two counts.
func (r *ControlPlaneReconciler) recordComponents(
	namespace string, components []simplyblockv1alpha2.ControlPlaneComponentStatus,
) {
	for _, component := range components {
		essential := "false"
		if component.Essential {
			essential = "true"
		}
		controlPlaneComponentReady.
			WithLabelValues(namespace, component.Name, essential).Set(float64(component.Ready))
		controlPlaneComponentDesired.
			WithLabelValues(namespace, component.Name, essential).Set(float64(component.Desired))
	}
}

// announce emits the phase's event, and only on a transition.
//
// What is worth an event is the arrival at a phase rather than the phase itself,
// which bounds one outage to one event rather than one per thirty-second probe.
func (r *ControlPlaneReconciler) announce(
	cp *simplyblockv1alpha2.ControlPlane,
	phase simplyblockv1alpha2.ControlPlanePhase,
	message string,
) {
	if phase == cp.Status.Phase {
		return
	}
	switch phase {
	case simplyblockv1alpha2.ControlPlanePhaseUnavailable:
		r.emit(cp, corev1.EventTypeWarning, ControlPlaneNotReady, message)
	case simplyblockv1alpha2.ControlPlanePhaseDegraded:
		r.emit(cp, corev1.EventTypeWarning, ControlPlaneDegraded, message)
	case simplyblockv1alpha2.ControlPlanePhaseAvailable:
		r.emit(cp, corev1.EventTypeNormal, ControlPlaneReady,
			"the control plane's readiness probe passed")
	}
}

// finalize refuses while any StorageCluster in the namespace still exists, then
// removes what the garbage collector will not.
//
// The refusal is the point: deleting a ControlPlane with a managed source
// deletes a database, and the clusters, their UUIDs, and their volumes live in
// it. It is a hold rather than a failure: removing the clusters resolves it, and
// nothing else can.
//
// The same hold applies to a remote control plane, because a namespace whose
// clusters have no control plane to reach is a namespace of objects nothing can
// reconcile.
func (r *ControlPlaneReconciler) finalize(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cp, FinalizerControlPlane) {
		return ctrl.Result{}, nil
	}

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &clusters, client.InNamespace(cp.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	if len(clusters.Items) > 0 {
		message := fmt.Sprintf(
			"%d StorageCluster objects still exist in %s, and their data lives behind this "+
				"control plane; remove them first",
			len(clusters.Items), cp.Namespace)
		r.emit(cp, corev1.EventTypeWarning, ClustersStillPresent, message)
		return ctrl.Result{RequeueAfter: steadyStateInterval}, r.report(ctx, cp, cp.Status.Phase, message)
	}

	// Deleting a control plane that never held the install must take nothing with
	// it. The check is repeated here rather than trusted from the reconcile that
	// added the finalizer, because an object may carry one from before this
	// ordering existed, and the cost of being wrong is the running deployment's
	// RBAC.
	holder, err := r.deploymentHolder(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	heldTheInstall := holder.Name == "" || holder == client.ObjectKeyFromObject(cp)

	// A remote control plane had nothing installed, so there is nothing
	// cluster-scoped to remove: deletion takes the object and touches neither
	// the endpoint nor its data.
	if isLocal(cp) && heldTheInstall {
		for _, obj := range append(foundationDBClusterScoped(), managementAPIClusterScoped()...) {
			if err := deleteIfMarked(ctx, r.Client, obj); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	base := cp.DeepCopy()
	controllerutil.RemoveFinalizer(cp, FinalizerControlPlane)
	return ctrl.Result{}, r.Patch(ctx, cp, client.MergeFrom(base))
}

func (r *ControlPlaneReconciler) ensureFinalizer(
	ctx context.Context, cp *simplyblockv1alpha2.ControlPlane,
) error {
	if controllerutil.ContainsFinalizer(cp, FinalizerControlPlane) {
		return nil
	}
	base := cp.DeepCopy()
	controllerutil.AddFinalizer(cp, FinalizerControlPlane)
	return r.Patch(ctx, cp, client.MergeFrom(base))
}

// deploymentHolder is the ControlPlane that owns the install: the one already
// carrying the finalizer, otherwise the oldest in the Kubernetes cluster
// (utils.ControlPlaneRanksBefore). Every reconciler
// picks the same one from the same list, so two of them never disagree about
// which object is the second.
func (r *ControlPlaneReconciler) deploymentHolder(ctx context.Context) (client.ObjectKey, error) {
	var list simplyblockv1alpha2.ControlPlaneList
	if err := r.List(ctx, &list); err != nil {
		return client.ObjectKey{}, err
	}

	var oldest *simplyblockv1alpha2.ControlPlane
	for i := range list.Items {
		item := &list.Items[i]
		if oldest == nil || utils.ControlPlaneRanksBefore(item, oldest) {
			oldest = item
		}
	}
	if oldest == nil {
		return client.ObjectKey{}, nil
	}
	return client.ObjectKey{Namespace: oldest.Namespace, Name: oldest.Name}, nil
}

// writeStatus applies a mutation to the live status, retrying a conflict. The
// observed generation is stamped here rather than by each caller, so that no
// path can write a phase without saying which spec it was computed from.
func (r *ControlPlaneReconciler) writeStatus(
	ctx context.Context,
	cp *simplyblockv1alpha2.ControlPlane,
	mutate func(*simplyblockv1alpha2.ControlPlaneStatus),
) error {
	key := client.ObjectKeyFromObject(cp)
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current simplyblockv1alpha2.ControlPlane
		if err := r.Get(ctx, key, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		mutate(&current.Status)
		current.Status.ObservedGeneration = current.Generation
		if err := r.Status().Update(ctx, &current); err != nil {
			return err
		}
		cp.Status = current.Status
		return nil
	})
}

// emit records what the reconcile decided, so that a refusal to act is visible
// to somebody reading the object rather than only in a log.
func (r *ControlPlaneReconciler) emit(
	object client.Object, eventType, reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	// The action is the reason, as every other recorder call in this operator
	// passes it. It is a required field, and the phase is empty on the first
	// event an object ever emits.
	r.Recorder.Eventf(object, nil, eventType, reason, reason, "%s", message)
}

// errorsAs is errors.As, wrapped so this file does not import the standard
// errors package alongside the Kubernetes one under a renamed identifier.
func errorsAs[T error](err error, target *T) bool {
	for err != nil {
		if typed, ok := err.(T); ok {
			*target = typed
			return true
		}
		unwrapped, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = unwrapped.Unwrap()
	}
	return false
}

// SetupWithManager registers the reconciler.
//
// The workloads are watched as well as the ControlPlane itself: a component's
// ready count changing is what moves the phase between Available and Degraded,
// and the watch is what keeps that within the event rather than the
// steady-state interval. The index Job is watched for the same reason, so that
// its completion advances the installation rather than the retry interval doing
// it.
//
// The ControlPlane's own watch is filtered to generation changes. Every probe
// stamps status.lastChecked, and an unfiltered watch turns that write into
// another reconcile, which probes and stamps again.
func (r *ControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager) error {
	SetImageMirrorRegistry(r.ImageMirrorRegistry)
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.ControlPlane{},
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&appsv1.DaemonSet{}).
		Owns(&batchv1.Job{}).
		// A Node's cordon, uncordon, or deletion reaches the control plane whose
		// FoundationDB pods it carries (controlplane_hostmaintenance.go).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.nodeRequests)).
		// A holder label put on or taken off a Node by someone else is set
		// right by the control planes on the local storage driver, and a volume
		// of the driver coming or going changes which nodes carry the label
		// (install_storage.go).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.holderNodeRequests),
			builder.WithPredicates(holderLabelChanged())).
		Watches(&corev1.PersistentVolume{}, handler.EnqueueRequestsFromMapFunc(r.volumeRequests),
			builder.WithPredicates(volumeComesOrGoes())).
		// A storage node entering or leaving its add raises or releases the hold
		// on the task runner (taskshold.go).
		Watches(&simplyblockv1alpha2.StorageNode{}, handler.EnqueueRequestsFromMapFunc(r.storageNodeRequests),
			builder.WithPredicates(nodeAddStepChanged())).
		Named("controlplane").
		Complete(r)
}
