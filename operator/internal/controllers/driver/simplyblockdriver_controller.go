// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The reconciler that turns a SimplyblockDriver into a running CSI driver.
//
// It applies the deployment's eighteen objects, keeps the two ownership
// mechanisms of ownership.go on them, and removes the cluster-scoped half
// through a finalizer, since nothing collects those on its behalf.
//
// Specified by operator/docs/designs/crd-redesign/design-simplyblockdriver.md
// §4.

package driver

import (
	"context"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/simplyblock/atlas/lvol"
	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/mdsstate"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

const (
	// driverFinalizer is what gives the controller a pass to delete the
	// cluster-scoped objects with, since the garbage collector will not.
	driverFinalizer = "storage.simplyblock.io/simplyblockdriver-finalizer"

	// driverResyncInterval is how often a healthy deployment is re-examined.
	// The plugins are watched, so this is a backstop against a missed event
	// rather than the way progress is made.
	driverResyncInterval = 2 * time.Minute

	// fieldOwner is the field manager this controller applies under. Adoption
	// takes ownership from Helm's manager under this name, so it has to be
	// stable across releases.
	fieldOwner = client.FieldOwner("simplyblock-operator")
)

// Event reasons.
const (
	reasonDuplicateDriver   = "DuplicateDriver"
	reasonDriverReady       = "DriverReady"
	reasonDriverDegraded    = "DriverDegraded"
	reasonDriverUnavailable = "DriverUnavailable"
	reasonNoMatchingWorkers = "NoMatchingWorkers"
	reasonDriverAdopted     = "DriverAdopted"
	reasonAdoptionRefused   = "AdoptionRefused"
	reasonNoImage           = "NoImage"
	reasonSnapshotsEnabled  = "SnapshotsEnabled"
	// reasonSnapshotClassRemoved records the class pruned when snapshots
	// are turned off.
	reasonSnapshotClassRemoved = "SnapshotClassRemoved"
	// The same reasons the export reconciler records for the same update.
	reasonMDSUpdated          = "MDSUpdated"
	reasonMDSResourcesInvalid = "MDSResourcesInvalid"
	reasonSnapshotsMissing    = "SnapshotSupportMissing"
)

// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=simplyblockdrivers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=simplyblockdrivers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=simplyblockdrivers/finalizers,verbs=update
// The driver's workloads are written in the SimplyblockDriver's namespace,
// which admission holds to the operator's own (#204).
// +kubebuilder:rbac:groups=apps,resources=daemonsets;statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=daemonsets;statefulsets,verbs=create;update;patch;delete,namespace=system
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=create;update;patch;delete,namespace=system
// The metadata server's coordinator reads the exports of a storage cluster to
// name its volumes and the pods of the StatefulSet to tell whether a standby is
// ready. It writes only the StatefulSet's replicas, annotations, and finalizer,
// which the statefulsets rule above already allows (update and patch).
// +kubebuilder:rbac:groups=storage.simplyblock.io,resources=nfsexports,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=serviceaccounts;configmaps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;clusterrolebindings,verbs=get;list;watch;create;update;patch;delete;escalate;bind
// rbac-justified: rbac.go's csiAddonsRole/csiAddonsRoleBinding are a
// namespaced Role, not a ClusterRole (CSIAddonsNode is namespaced) -- this
// mirrors the ClusterRole marker above for the same reason: the manager
// creates RBAC on behalf of the sidecars it deploys, and escalate/bind is
// what Kubernetes' escalation prevention requires to do that, capped by the
// manager's own role, which is why the resources this grants are named
// individually below rather than left open-ended.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=roles;rolebindings,verbs=get;list;watch;create;update;patch;delete;escalate;bind
// +kubebuilder:rbac:groups=storage.k8s.io,resources=csidrivers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshotclasses,verbs=get;list;watch;create;update;patch;delete
// rbac-justified: the csi-addons sidecar (rbac.go's csiAddonsRole) needs to
// publish and update its own CSIAddonsNode and hold its own leader-election
// Lease, and the manager creates that namespaced Role on the sidecar's
// behalf -- RBAC escalation prevention requires the manager to already hold
// what it grants, capped by holding only these same resources itself.
// +kubebuilder:rbac:groups=csiaddons.openshift.io,resources=csiaddonsnodes,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=csiaddons.openshift.io,resources=csiaddonsnodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;delete
// The SnapshotMetadataService that tells backup tools where the
// snapshot-metadata sidecar is (snapshotmetadata.go). The Service and the
// serving Certificate are covered by the other controllers' rules on the same
// manager role.
// +kubebuilder:rbac:groups=cbt.storage.k8s.io,resources=snapshotmetadataservices,verbs=get;list;watch;create;update;patch;delete

// SimplyblockDriverReconciler applies the CSI driver deployment.
type SimplyblockDriverReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder events.EventRecorder

	// Snapshots answers whether the cluster serves the snapshot API, which
	// decides both whether a VolumeSnapshotClass is applied and what
	// status.snapshotSupport records (§4.1).
	Snapshots SnapshotAPI

	// MDSState runs the metadata server's state volume, allowed hosts, and
	// scale for each storage cluster. Nil leaves them to nobody, which is the
	// state of an operator that has no control-plane client wired for it.
	MDSState *mdsstate.Coordinator

	// OnHosts receives each pass's allowed-hosts result, which the takeover
	// reads to hold a promotion for a volume whose hosts are not all allowed.
	OnHosts func(mdsstate.HostResult)
}

func (r *SimplyblockDriverReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var d simplyblockv1alpha2.SimplyblockDriver
	if err := r.Get(ctx, req.NamespacedName, &d); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if !d.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.finalize(ctx, &d)
	}

	// The singleton's controller half, and it runs before the finalizer is
	// taken. The webhook denies a second object at admission, and this is what
	// holds when the webhook was not serving.
	//
	// The order matters more than it looks. Cluster-scoped names are derived
	// from the object's name alone and carry no namespace, so a second driver
	// of the same name in another namespace derives the holder's twelve
	// cluster-scoped objects exactly. A finalizer on that object would delete
	// the running deployment's RBAC and registration when somebody removed the
	// duplicate, which is the opposite of what removing a duplicate should do.
	holder, err := r.deploymentHolder(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	// An empty holder means the list came back without the object this reconcile
	// just read, which is a stale cache rather than a second driver. Refusing on
	// it would stall an install behind a message naming nobody, so the object in
	// hand is taken as the holder and the next pass corrects it if it was wrong.
	if holder.Name != "" && (holder.Namespace != d.Namespace || holder.Name != d.Name) {
		message := fmt.Sprintf(
			"a Kubernetes cluster holds one SimplyblockDriver, and %s/%s holds it",
			holder.Namespace, holder.Name)
		r.event(&d, corev1.EventTypeWarning, reasonDuplicateDriver, message)
		return ctrl.Result{}, r.setStatus(ctx, &d, simplyblockv1alpha2.SimplyblockDriverPhaseInstalling, message)
	}

	if !controllerutil.ContainsFinalizer(&d, driverFinalizer) {
		controllerutil.AddFinalizer(&d, driverFinalizer)
		if err := r.Update(ctx, &d); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Remote clusters do not depend on the plugins, so they are written before
	// anything that can hold the deployment back.
	if err := r.reconcileRemoteClusters(ctx, &d); err != nil {
		return ctrl.Result{}, err
	}

	// Adoption refuses on the one thing the spec cannot change. The counts are
	// still published, because the plugins are running and what is blocked is
	// the handover rather than the driver.
	// Unset TLS fields follow the control plane in this namespace. The result
	// is compared and applied, never written back, so the stored spec keeps following it.
	effective, err := r.withInheritedTLS(ctx, &d)
	if err != nil {
		return ctrl.Result{}, err
	}
	refusal, refused, err := r.adoptionRefusal(ctx, effective)
	if err != nil {
		return ctrl.Result{}, err
	}
	if refused {
		r.event(&d, corev1.EventTypeWarning, reasonAdoptionRefused, refusal)
		h, err := r.observe(ctx, &d)
		if err != nil {
			return ctrl.Result{}, err
		}
		h.phase = simplyblockv1alpha2.SimplyblockDriverPhaseInstalling
		h.message = refusal
		return ctrl.Result{RequeueAfter: driverResyncInterval}, r.setHealth(ctx, &d, h)
	}

	// TODO(simplyblockdriver): publish status.version and compare it against the
	// control plane's, which is design-simplyblockdriver.md §5 and the reason
	// the kind exists. Two things are missing and neither is in this repository:
	//
	//   - GET /_meta/version on the management API, so that
	//     ControlPlane.status.version has anything to publish. Design
	//     §5.3 records it, and until it lands half a comparison reports no skew
	//     where it cannot tell.
	//   - https://install.simplyblock.io/releases.yaml, which is where a driver
	//     release declares the control planes it works against (§5.1). The
	//     comparison is a lookup in that document rather than a rule over
	//     version numbers, because the components ship on their own cadences.
	//
	// What is implementable before either arrives is the fetch, the cache, and
	// the pattern matching, which is worth nothing on its own: with no
	// control-plane version to test against, every deployment reports no skew.
	// So this waits on the endpoint rather than shipping a comparison that
	// always says the same thing.
	//
	// The test plan's U-20 to U-25 and U-45 to U-53 are the rows this owes.
	// An image that cannot be resolved is a deployment nothing can apply, and
	// it is a configuration rather than a transient failure, so it is reported
	// on the object rather than retried against the backoff.
	if _, err := driverImage(&d); err != nil {
		r.event(&d, corev1.EventTypeWarning, reasonNoImage, err.Error())
		return ctrl.Result{RequeueAfter: driverResyncInterval},
			r.setStatus(ctx, &d, simplyblockv1alpha2.SimplyblockDriverPhaseInstalling, err.Error())
	}

	met, changed, err := r.apply(ctx, effective)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.pruneCSIAddons(ctx, effective); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.pruneSnapshotClass(ctx, effective); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.reconcileSnapshotMetadata(ctx, effective); err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		logger.V(1).Info("applied the driver deployment", "driver", names(&d).csiDriver, "adopted", met)
	}

	mdsRetry, err := r.refreshMDS(ctx, &d)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.ensureMDSProxy(ctx, &d); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.recordOrigin(ctx, &d, met); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.recordSnapshotSupport(ctx, &d); err != nil {
		return ctrl.Result{}, err
	}

	h, err := r.observe(ctx, &d)
	if err != nil {
		return ctrl.Result{}, err
	}

	// The event marks the arrival rather than the state, so a deployment that
	// stays Degraded says so once instead of on every resync.
	if h.phase != d.Status.Phase {
		if eventType, reason, ok := eventFor(h); ok {
			r.event(&d, eventType, reason, h.message)
		}
	}

	if err := r.setHealth(ctx, &d, h); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{RequeueAfter: soonest(driverResyncInterval, mdsRetry)}, nil
}

// soonest is the shorter of the resync interval and a retry, where zero means
// no retry was asked for.
func soonest(resync, wait time.Duration) time.Duration {
	if wait > 0 && wait < resync {
		return wait
	}
	return resync
}

// refreshMDS brings every metadata server StatefulSet of this driver to the
// pod template this release builds. A driver change or an operator upgrade
// then restarts the guests at once, rather than at the next export reconcile,
// which on a cluster nothing is provisioning on is the next workload's first
// volume. It never creates one: that is the export's. Resources the runner
// would refuse leave the running guest as it is, and say why.
//
// It then runs the coordinator for each StatefulSet, and returns the shortest
// retry any of them asked for.
func (r *SimplyblockDriverReconciler) refreshMDS(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) (time.Duration, error) {
	if d.Spec.PNFS.MDS == nil {
		return 0, nil
	}
	var list appsv1.StatefulSetList
	if err := r.List(ctx, &list, client.InNamespace(d.Namespace), client.HasLabels{MDSClusterLabel}); err != nil {
		return 0, fmt.Errorf("listing the metadata server StatefulSets: %w", err)
	}
	if len(list.Items) == 0 {
		return 0, nil
	}
	data, err := EnsureMDSDataNetwork(ctx, r.Client, d)
	var fallback *MDSDataNetworkFallback
	switch {
	case stderrors.As(err, &fallback):
		r.event(d, corev1.EventTypeWarning, fallback.Reason, fallback.Message)
	case err != nil:
		return 0, err
	}
	var wait time.Duration
	for i := range list.Items {
		sts := &list.Items[i]
		if !sts.DeletionTimestamp.IsZero() {
			if err := r.finalizeMDS(ctx, sts); err != nil {
				r.event(d, corev1.EventTypeWarning, mdsstate.ReasonStateUnavailable,
					fmt.Sprintf("cannot delete the state volume of %s: %v", sts.Name, err))
				wait = shorter(wait, mdsRetryInterval)
			}
			continue
		}
		if problem := MDSResourcesProblem(d.Spec.PNFS.MDS); problem != "" {
			r.event(d, corev1.EventTypeWarning, reasonMDSResourcesInvalid,
				fmt.Sprintf("cannot update the metadata server StatefulSet %s: %s", sts.Name, problem))
			return wait, nil
		}
		updated, err := UpdateMDS(ctx, r.Client, d, sts, data)
		if err != nil {
			return wait, err
		}
		if updated {
			r.event(d, corev1.EventTypeNormal, reasonMDSUpdated,
				fmt.Sprintf("updated the metadata server StatefulSet %s to this release's pod template, "+
					"which restarts its guest", sts.Name))
		}
		again, err := r.coordinateMDS(ctx, d, sts)
		if err != nil {
			return wait, err
		}
		wait = shorter(wait, again)
	}
	return wait, nil
}

// mdsRetryInterval is how long a refused state volume deletion waits.
const mdsRetryInterval = 30 * time.Second

// shorter is the smaller of two retries, where zero means none.
func shorter(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// finalizeMDS releases a deleted StatefulSet's state volume.
func (r *SimplyblockDriverReconciler) finalizeMDS(ctx context.Context, sts *appsv1.StatefulSet) error {
	if r.MDSState == nil {
		return nil
	}
	return r.MDSState.Finalize(ctx, sts, sts.Labels[MDSClusterLabel])
}

// coordinateMDS runs the state volume, allowed hosts, and scale for one
// StatefulSet, with the storage cluster's exports and the StatefulSet's pods.
func (r *SimplyblockDriverReconciler) coordinateMDS(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver, sts *appsv1.StatefulSet,
) (time.Duration, error) {
	if r.MDSState == nil {
		return 0, nil
	}
	clusterID := sts.Labels[MDSClusterLabel]
	exports, err := r.clusterExports(ctx, clusterID)
	if err != nil {
		return 0, err
	}
	coordinator := *r.MDSState
	coordinator.Events = func(eventType, reason, message string) { r.event(d, eventType, reason, message) }
	res, err := coordinator.Reconcile(ctx, mdsstate.Input{
		StatefulSet: sts, ClusterID: clusterID, Standbys: MDSStandbys(d.Spec.PNFS.MDS),
		Exports: exports,
	})
	if r.OnHosts != nil {
		r.OnHosts(res.Hosts)
	}
	return res.RequeueAfter, err
}

// clusterExports are the volume handles of the storage cluster's exports, the
// oldest export first, since the first one's pool holds the state volume.
func (r *SimplyblockDriverReconciler) clusterExports(ctx context.Context, clusterID string) ([]lvol.VolumeHandle, error) {
	var list simplyblockv1alpha2.NFSExportList
	if err := r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("listing the NFS exports: %w", err)
	}
	items := slices.DeleteFunc(slices.Clone(list.Items), func(e simplyblockv1alpha2.NFSExport) bool {
		h, ok := lvol.ParseHandle(lvol.VolumeHandle(e.Spec.VolumeRef))
		return !ok || h.ClusterID != clusterID || !e.DeletionTimestamp.IsZero()
	})
	slices.SortFunc(items, func(a, b simplyblockv1alpha2.NFSExport) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Namespace+"/"+a.Name, b.Namespace+"/"+b.Name)
	})
	out := make([]lvol.VolumeHandle, 0, len(items))
	for _, e := range items {
		out = append(out, lvol.VolumeHandle(e.Spec.VolumeRef))
	}
	return out, nil
}

// observe reads the two workloads and the registration back, which is what §4.2
// derives the phase from. A workload that is not there yet is not an error: the
// apply above created it and the cache has not caught up.
func (r *SimplyblockDriverReconciler) observe(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) (health, error) {
	n := names(d)

	var node appsv1.DaemonSet
	nodePtr := &node
	if err := r.Get(ctx, client.ObjectKey{Namespace: d.Namespace, Name: n.nodeDaemonSet}, &node); err != nil {
		if !errors.IsNotFound(err) {
			return health{}, err
		}
		nodePtr = nil
	}

	var controller appsv1.StatefulSet
	controllerPtr := &controller
	if err := r.Get(ctx,
		client.ObjectKey{Namespace: d.Namespace, Name: n.controllerStatefulSet}, &controller); err != nil {
		if !errors.IsNotFound(err) {
			return health{}, err
		}
		controllerPtr = nil
	}

	var registration storagev1.CSIDriver
	registered := true
	if err := r.Get(ctx, client.ObjectKey{Name: n.csiDriver}, &registration); err != nil {
		if !errors.IsNotFound(err) {
			return health{}, err
		}
		registered = false
	}

	return derive(nodePtr, controllerPtr, registered), nil
}

// event records what the reconcile decided, so that a refusal to act is
// visible to somebody reading the object rather than only in a log.
func (r *SimplyblockDriverReconciler) event(
	d *simplyblockv1alpha2.SimplyblockDriver, eventType, reason, message string,
) {
	if r.Recorder == nil {
		return
	}
	// The action is the reason, as every other recorder call in this operator
	// passes it. It is a required field, and the phase would be empty on the
	// first event an object ever emits.
	r.Recorder.Eventf(d, nil, eventType, reason, reason, "%s", message)
}

// desired is every object this deployment owns, in the order it is applied:
// the accounts and configuration first, then the RBAC that names the accounts,
// then the workloads that mount the configuration, and the registration last.
func (r *SimplyblockDriverReconciler) desired(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver, image string,
) ([]client.Object, error) {
	objects := make([]client.Object, 0, 18)

	for _, sa := range serviceAccounts(d) {
		objects = append(objects, sa)
	}
	for _, cm := range configMaps(d) {
		objects = append(objects, cm)
	}
	for _, cr := range clusterRoles(d) {
		objects = append(objects, cr)
	}
	for _, crb := range clusterRoleBindings(d) {
		objects = append(objects, crb)
	}
	objects = append(objects, leaderElectionRole(d), leaderElectionRoleBinding(d))
	if csiAddonsEnabled(d) {
		objects = append(objects, csiAddonsRole(d), csiAddonsRoleBinding(d), csiAddonsAuthDelegatorBinding(d))
	}
	if snapshotMetadataEnabled(d) {
		objects = append(objects, snapshotMetadataSet(d)...)
	}
	objects = append(objects, clientCertificates(d)...)
	groupVersion, err := r.groupSnapshotAPIVersion(ctx)
	if err != nil {
		return nil, err
	}
	controller := withGroupSnapshotAPI(controllerStatefulSet(d, image), d, groupVersion)
	objects = append(objects, nodeDaemonSet(d, image), controller, controllerPodDisruptionBudget(d), csiDriver(d))

	// The class is this deployment's and is applied wherever the kinds exist,
	// but only where they exist: a cluster serving no snapshot API has no kind
	// for the object, so including it unconditionally fails the apply of the
	// whole set on that one object rather than skipping it (§4.1).
	if snapshotsEnabled(d) {
		served, err := r.snapshotAPIServed(ctx)
		if err != nil {
			return nil, err
		}
		if served {
			objects = append(objects, volumeSnapshotClass(d))
		}
	}
	return objects, nil
}

// TODO(simplyblockdriver): verify the handover before stripping the release's
// claim, which is design §4.3's step 6 and design-api-upgrade.md §12.4's, where
// it calls the verification steps load bearing rather than ceremony. Nothing
// here reads back that the controller reference or the managed-by label
// actually landed, so an
// apply that silently lost ownership is followed by a patch that removes Helm's,
// leaving the object owned by nobody.

// apply writes every object of the set and reports whether any of them was
// already there, and whether the pass changed anything in the cluster. The
// apply is a server-side apply under a stable field manager, which is what lets
// the same call create an object that is absent and take the fields of one a
// Helm release left behind.
func (r *SimplyblockDriverReconciler) apply(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) (metExisting, changed bool, err error) {
	image, err := driverImage(d)
	if err != nil {
		return false, false, err
	}
	objects, err := r.desired(ctx, d, image)
	if err != nil {
		return false, false, err
	}
	for _, obj := range objects {
		fromHelm, existed, before, err := r.inspectExisting(ctx, obj)
		if err != nil {
			return false, false, err
		}
		metExisting = metExisting || existed

		// Before anything else takes it over, make the object one Helm will not
		// prune. Helm reads the annotation off the live object, so writing it in
		// the same apply is enough.
		if fromHelm {
			keepThroughHelm(obj)
		}

		if err := setOwnership(d, obj, r.Scheme); err != nil {
			return false, false, fmt.Errorf("set ownership on %T %s: %w", obj, obj.GetName(), err)
		}
		cfg, err := r.applyConfiguration(obj)
		if err != nil {
			return false, false, fmt.Errorf("encode %T %s for apply: %w", obj, obj.GetName(), err)
		}
		if err := r.Apply(ctx, cfg, fieldOwner, client.ForceOwnership); err != nil {
			return false, false, fmt.Errorf("apply %T %s: %w", obj, obj.GetName(), err)
		}
		// A server-side apply that changes nothing leaves the resourceVersion
		// where it was, so a new one in the response is a write.
		changed = changed || !existed || appliedResourceVersion(cfg) != before

		// Only once the apply has landed, so that an object is never left
		// carrying neither the release's claim nor this controller's.
		if fromHelm {
			patch := client.RawPatch(types.MergePatchType, helmMetadataRemovalPatch())
			if err := r.Patch(ctx, obj, patch); err != nil {
				return false, false, fmt.Errorf("remove Helm metadata from %T %s: %w", obj, obj.GetName(), err)
			}
			changed = true
		}
	}
	return metExisting, changed, nil
}

// appliedResourceVersion is the resourceVersion the apiserver answered an apply
// with, which the client decodes back into the configuration it sent. It is
// empty for a configuration that does not carry one.
func appliedResourceVersion(cfg runtime.ApplyConfiguration) string {
	if o, ok := cfg.(interface{ GetResourceVersion() string }); ok {
		return o.GetResourceVersion()
	}
	return ""
}

// inspectExisting reads back what is already in the cluster under an object's
// name, without disturbing the object about to be applied. resourceVersion is
// the live object's, against which apply tells whether it wrote anything.
func (r *SimplyblockDriverReconciler) inspectExisting(
	ctx context.Context, obj client.Object,
) (fromHelm, existed bool, resourceVersion string, err error) {
	current, ok := obj.DeepCopyObject().(client.Object)
	if !ok {
		return false, false, "", fmt.Errorf("%T is not a client.Object", obj)
	}
	if err := r.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
		if errors.IsNotFound(err) {
			return false, false, "", nil
		}
		return false, false, "", fmt.Errorf("read %T %s: %w", obj, obj.GetName(), err)
	}
	return carriesHelmMetadata(current), true, current.GetResourceVersion(), nil
}

// TODO(simplyblockdriver): decide who seeds a SimplyblockDriver's spec from a
// running deployment, which is design §4.3's "The spec is seeded from what is
// running" table. Nothing does it: the chart no longer renders the object, and
// there is no installer in this repository, so on an upgraded cluster somebody
// writes it by hand. Omitting driverName then defaults it, and the refusal
// below catches that rather than orphaning volumes, but catching it is not the
// same as translating it. design-api-upgrade.md §13.1 covers only the values
// renaming, so the table is unowned in both documents.

// adoptionRefusal reports the first thing about a running deployment that this
// spec does not describe: a configuration no field can express, a TLS mode
// spec.tls does not match, or a driver name that disagrees with the immutable
// spec.driverName. Each is refused rather than reconciled over, because each is
// a live property that an apply built from the spec as it stands would silently
// change.
//
// csi-link is deliberately not among them. It is always on, so adopting a
// deployment that lacks it adds it -- a change, but an intended one: the link
// is part of what the operator deploys, not an option it offers.
func (r *SimplyblockDriverReconciler) adoptionRefusal(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) (message string, refused bool, err error) {
	var node appsv1.DaemonSet
	key := client.ObjectKey{Namespace: d.Namespace, Name: names(d).nodeDaemonSet}
	if err := r.Get(ctx, key, &node); err != nil {
		if errors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, err
	}

	if what, unsupported := unsupportedConfiguration(&node); unsupported {
		return fmt.Sprintf(
			"the running node plugin is configured with %s, which this kind has no field for; "+
				"adopting it would reconcile that configuration away, so the handover stops here "+
				"rather than turning it off",
			what), true, nil
	}

	if message, mismatched := tlsAdoptionMismatch(d, &node); mismatched {
		return message, true, nil
	}

	running, found := runningDriverName(&node)
	if !found || running == names(d).csiDriver {
		return "", false, nil
	}
	return fmt.Sprintf(
		"the running node plugin registers the driver as %q and spec.driverName is %q; "+
			"spec.driverName is immutable, so this deployment cannot be adopted under it, "+
			"and every PersistentVolume already provisioned records the running name",
		running, names(d).csiDriver), true, nil
}

// recordOrigin writes where the deployment came from, once. It is not revised
// afterward, because what it records is the state the first reconcile found
// rather than what the controller did most recently.
func (r *SimplyblockDriverReconciler) recordOrigin(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver, metExisting bool,
) error {
	if d.Status.Origin != "" {
		return nil
	}

	origin := simplyblockv1alpha2.SimplyblockDriverOriginCreated
	if metExisting {
		origin = simplyblockv1alpha2.SimplyblockDriverOriginAdopted
		r.event(d, corev1.EventTypeNormal, reasonDriverAdopted,
			"took over a deployment that was already running rather than creating one")
	}
	return r.writeStatus(ctx, d, func(status *simplyblockv1alpha2.SimplyblockDriverStatus) {
		status.Origin = origin
	})
}

// recordSnapshotSupport writes status.snapshotSupport, and emits §6.1's event
// when it changes.
//
// Missing is revised to Detected once the cluster serves the API, so the field
// tells an administrator that the fix worked. Turning volume snapshots off
// clears it: the class goes with the toggle, so no origin is left to report.
func (r *SimplyblockDriverReconciler) recordSnapshotSupport(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) error {
	origin, err := r.snapshotOrigin(ctx, d)
	if err != nil {
		return err
	}
	if origin == d.Status.SnapshotSupport {
		return nil
	}
	if origin == "" {
		return r.writeStatus(ctx, d, func(status *simplyblockv1alpha2.SimplyblockDriverStatus) {
			status.SnapshotSupport = ""
		})
	}

	if origin == simplyblockv1alpha2.SnapshotSupportOriginMissing {
		r.event(d, corev1.EventTypeWarning, reasonSnapshotsMissing,
			"the cluster serves no snapshot API, so VolumeSnapshots cannot work: install the "+
				"external-snapshotter CRDs and snapshot-controller")
	} else {
		r.event(d, corev1.EventTypeNormal, reasonSnapshotsEnabled,
			fmt.Sprintf("volume snapshots are available through %s, on a cluster that %s",
				names(d).snapshotClass, snapshotOriginPhrase(origin)))
	}
	return r.writeStatus(ctx, d, func(status *simplyblockv1alpha2.SimplyblockDriverStatus) {
		status.SnapshotSupport = origin
	})
}

// snapshotOriginPhrase is how an event says which of the two happened.
func snapshotOriginPhrase(origin simplyblockv1alpha2.SnapshotSupportOrigin) string {
	if origin == simplyblockv1alpha2.SnapshotSupportOriginInstalled {
		return "had no snapshot support until this deployment installed it"
	}
	return "was already serving the snapshot API"
}

// applyConfiguration turns a built object into the shape a server-side apply
// takes. The apiVersion and kind have to be on the wire for an apply, and a
// typed object built in Go carries an empty TypeMeta, so the kind is resolved
// from the scheme rather than written by hand at each call site.
func (r *SimplyblockDriverReconciler) applyConfiguration(obj client.Object) (runtime.ApplyConfiguration, error) {
	if u, ok := obj.(*unstructured.Unstructured); ok {
		return client.ApplyConfigurationFromUnstructured(u), nil
	}

	gvk, err := apiutil.GVKForObject(obj, r.Scheme)
	if err != nil {
		return nil, err
	}
	content, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		return nil, err
	}
	u := &unstructured.Unstructured{Object: content}
	u.SetGroupVersionKind(gvk)
	// A built object has no status and an apply that carries an empty one
	// claims ownership of a field the controller does not set.
	unstructured.RemoveNestedField(u.Object, "status")
	unstructured.RemoveNestedField(u.Object, "metadata", "creationTimestamp")
	return client.ApplyConfigurationFromUnstructured(u), nil
}

// finalize removes what the garbage collector will not, then releases the
// finalizer. The namespaced children go with the object through their owner
// references, so only the cluster-scoped half is deleted here, and only where
// this controller's label says it may.
func (r *SimplyblockDriverReconciler) finalize(ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver) error {
	if !controllerutil.ContainsFinalizer(d, driverFinalizer) {
		return nil
	}

	// Deleting a driver that never held the deployment must take nothing with
	// it. The check is repeated here rather than trusted from the reconcile
	// that added the finalizer, because an object may carry one from before
	// that ordering existed, and the cost of being wrong is the running
	// deployment's RBAC and registration.
	holder, err := r.deploymentHolder(ctx)
	if err != nil {
		return err
	}
	if holder.Name != "" && (holder.Namespace != d.Namespace || holder.Name != d.Name) {
		controllerutil.RemoveFinalizer(d, driverFinalizer)
		return r.Update(ctx, d)
	}

	if err := r.removeRemoteEntries(ctx, d); err != nil {
		return err
	}

	for _, obj := range r.ownedClusterScoped(d) {
		if err := r.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			// A kind the cluster does not serve has no object to delete.
			if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
				continue
			}
			return fmt.Errorf("read %T %s before deleting it: %w", obj, obj.GetName(), err)
		}
		if !mayDelete(obj) {
			// Somebody else's, or nobody's. A cluster-scoped object is shared
			// ground and deleting one this controller did not mark is deleting
			// another deployment's RBAC.
			continue
		}
		if err := r.Delete(ctx, obj); err != nil && !errors.IsNotFound(err) {
			return fmt.Errorf("delete %T %s: %w", obj, obj.GetName(), err)
		}
	}

	controllerutil.RemoveFinalizer(d, driverFinalizer)
	return r.Update(ctx, d)
}

// pruneCSIAddons removes the csi-addons Role and bindings once the sidecar is
// turned off. desired stops applying them, but an apply never deletes, and left
// behind they grant the controller's account permissions for a sidecar that no
// longer runs. Only objects this deployment controls, or labeled as its own for
// the cluster-scoped binding, are removed.
func (r *SimplyblockDriverReconciler) pruneCSIAddons(ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver) error {
	if csiAddonsEnabled(d) {
		return nil
	}
	n := names(d)
	if err := r.deleteOwned(ctx, d, &rbacv1.RoleBinding{}, n.roleBinding(csiAddonsComponent)); err != nil {
		return err
	}
	if err := r.deleteOwned(ctx, d, &rbacv1.Role{}, n.csiAddonsRole); err != nil {
		return err
	}
	binding := &rbacv1.ClusterRoleBinding{}
	key := client.ObjectKey{Name: n.clusterRoleBinding("csi-addons-auth-delegator")}
	if err := r.Get(ctx, key, binding); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("read ClusterRoleBinding %s: %w", key.Name, err)
	}
	if !mayDelete(binding) {
		return nil
	}
	if err := r.Delete(ctx, binding); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete ClusterRoleBinding %s: %w", key.Name, err)
	}
	return nil
}

// pruneSnapshotClass removes the snapshot class once snapshots are turned off.
// desired stops applying it, but an apply never deletes, and left behind it
// keeps taking new VolumeSnapshots for a deployment that no longer offers them.
// Existing snapshots do not need it: their content carries the driver and the
// deletion policy itself. The class is cluster-scoped, so only one labeled as
// this deployment's own is removed, and a cluster serving no snapshot API has
// none to remove.
func (r *SimplyblockDriverReconciler) pruneSnapshotClass(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) error {
	if snapshotsEnabled(d) {
		return nil
	}
	class := &unstructured.Unstructured{}
	class.SetGroupVersionKind(volumeSnapshotClassGVK)
	name := names(d).snapshotClass
	if err := r.Get(ctx, client.ObjectKey{Name: name}, class); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return nil
		}
		return fmt.Errorf("read VolumeSnapshotClass %s: %w", name, err)
	}
	if !mayDelete(class) {
		return nil
	}
	if err := r.Delete(ctx, class); err != nil && !errors.IsNotFound(err) {
		return fmt.Errorf("delete VolumeSnapshotClass %s: %w", name, err)
	}
	r.event(d, corev1.EventTypeNormal, reasonSnapshotClassRemoved,
		fmt.Sprintf("removed %s with volume snapshots turned off; existing snapshots are kept", name))
	return nil
}

// ownedClusterScoped is everything the finalizer has to consider: the
// cluster-scoped half of the object set, and the snapshot class, the
// csi-addons auth-delegator binding, and the snapshot-metadata RBAC and
// SnapshotMetadataService whether or not their toggles currently ask for them. A class applied while snapshots were enabled, or a binding applied
// while csi-addons was on, is one nothing else would ever remove.
//
// It is built here rather than filtered out of desired, because the two answer
// different questions. desired is what to apply now, and on a cluster serving no
// snapshot API that excludes the class. This is what might exist, which includes
// a class applied before the toggle was turned off or before the kinds were
// removed from under it — and a deletion that consulted the live API would skip
// exactly the object nothing else removes.
func (r *SimplyblockDriverReconciler) ownedClusterScoped(
	d *simplyblockv1alpha2.SimplyblockDriver,
) []client.Object {
	out := make([]client.Object, 0, 12)
	for _, cr := range clusterRoles(d) {
		out = append(out, cr)
	}
	for _, crb := range clusterRoleBindings(d) {
		out = append(out, crb)
	}
	out = append(out, csiDriver(d), volumeSnapshotClass(d), csiAddonsAuthDelegatorBinding(d))
	return append(out, snapshotMetadataClusterScoped(d)...)
}

// deploymentHolder is the object that owns the deployment: the oldest in the
// Kubernetes cluster, with namespace and name breaking a tie. The webhook picks
// the same one from the same list, so the two never disagree about which object
// is the second.
func (r *SimplyblockDriverReconciler) deploymentHolder(ctx context.Context) (client.ObjectKey, error) {
	var drivers simplyblockv1alpha2.SimplyblockDriverList
	if err := r.List(ctx, &drivers); err != nil {
		return client.ObjectKey{}, err
	}
	if len(drivers.Items) == 0 {
		return client.ObjectKey{}, nil
	}
	oldest := DeploymentHolder(drivers.Items)
	return client.ObjectKey{Namespace: oldest.Namespace, Name: oldest.Name}, nil
}

// setStatus writes the phase and the observed generation together, so that a
// reader can tell whether the phase was computed from the spec they are looking
// at.
func (r *SimplyblockDriverReconciler) setStatus(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
	phase simplyblockv1alpha2.SimplyblockDriverPhase, message string,
) error {
	return r.writeStatus(ctx, d, func(status *simplyblockv1alpha2.SimplyblockDriverStatus) {
		status.Phase = phase
		status.Message = message
	})
}

// setHealth writes the phase together with the counts it is explained by, since
// a phase a reader cannot check against the numbers behind it sends them to
// kubectl describe to learn which worker is short.
//
// It is also where §6.2's gauges are published, because this is the pass that
// measured them. The paths that write a phase without one — a refusal, a
// failure — leave the last reading standing rather than replacing it with
// zeros they did not observe.
func (r *SimplyblockDriverReconciler) setHealth(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver, h health,
) error {
	err := r.writeStatus(ctx, d, func(status *simplyblockv1alpha2.SimplyblockDriverStatus) {
		status.Phase = h.phase
		status.Message = h.message
		status.NodesReady = h.nodesReady
		status.NodesTotal = h.nodesTotal
		status.ControllerReady = h.controllerReady
	})
	if err != nil {
		return err
	}
	observeHealth(d.Namespace, d.Status.Version, h)
	return nil
}

func (r *SimplyblockDriverReconciler) writeStatus(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
	mutate func(*simplyblockv1alpha2.SimplyblockDriverStatus),
) error {
	key := client.ObjectKeyFromObject(d)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current simplyblockv1alpha2.SimplyblockDriver
		if err := r.Get(ctx, key, &current); err != nil {
			return client.IgnoreNotFound(err)
		}
		mutate(&current.Status)
		current.Status.ObservedGeneration = current.Generation
		if err := r.Status().Update(ctx, &current); err != nil {
			return err
		}
		d.Status = current.Status
		return nil
	})
	return err
}

func (r *SimplyblockDriverReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&simplyblockv1alpha2.SimplyblockDriver{}).
		Owns(&appsv1.DaemonSet{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		// A storage node's listener port is one the mds-proxy may dial, so a
		// node that comes or changes its port rewrites the proxy's ports.
		Watches(&simplyblockv1alpha2.StorageNode{}, handler.EnqueueRequestsFromMapFunc(r.driversWithMDS)).
		// A driver that states no TLS follows the control plane's, so the control
		// plane appearing re-reconciles the drivers beside it.
		Watches(&simplyblockv1alpha2.ControlPlane{}, handler.EnqueueRequestsFromMapFunc(r.driversInNamespace)).
		// A rotated cluster secret is written into its entry on the next pass.
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.driversReferencingSecret)).
		Named("simplyblockdriver").
		Complete(r)
}

// driversWithMDS maps any event to every driver running a metadata server.
func (r *SimplyblockDriverReconciler) driversWithMDS(ctx context.Context, _ client.Object) []reconcile.Request {
	var drivers simplyblockv1alpha2.SimplyblockDriverList
	if err := r.List(ctx, &drivers); err != nil {
		log.FromContext(ctx).Error(err, "listing drivers for a StorageNode event")
		return nil
	}
	var requests []reconcile.Request
	for _, d := range drivers.Items {
		if d.Spec.PNFS.MDS != nil {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&d)})
		}
	}
	return requests
}

// driversReferencingSecret maps a Secret event to the drivers whose
// spec.remoteClusters name it, for credentials or a CA bundle.
func (r *SimplyblockDriverReconciler) driversReferencingSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	var drivers simplyblockv1alpha2.SimplyblockDriverList
	if err := r.List(ctx, &drivers, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing drivers for a Secret event")
		return nil
	}
	var requests []reconcile.Request
	for _, d := range drivers.Items {
		if slices.ContainsFunc(d.Spec.RemoteClusters, func(rc simplyblockv1alpha2.RemoteStorageCluster) bool {
			return rc.CredentialsSecretRef.Name == obj.GetName() ||
				(rc.CABundleSecretRef != nil && rc.CABundleSecretRef.Name == obj.GetName())
		}) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&d)})
		}
	}
	return requests
}

// driversInNamespace maps a ControlPlane event to every driver in its namespace.
func (r *SimplyblockDriverReconciler) driversInNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	var drivers simplyblockv1alpha2.SimplyblockDriverList
	if err := r.List(ctx, &drivers, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "listing drivers for a ControlPlane event")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(drivers.Items))
	for _, d := range drivers.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&d)})
	}
	return requests
}

// withInheritedTLS returns a copy of d whose unset TLS fields are filled from
// the ControlPlane in its namespace, or off where there is none.
func (r *SimplyblockDriverReconciler) withInheritedTLS(
	ctx context.Context, d *simplyblockv1alpha2.SimplyblockDriver,
) (*simplyblockv1alpha2.SimplyblockDriver, error) {
	var cp *simplyblockv1alpha2.ControlPlane
	found, err := utils.FindControlPlane(ctx, r.Client, d.Namespace)
	switch {
	case err == nil:
		cp = found
	case !errors.IsNotFound(err):
		return nil, fmt.Errorf("reading the ControlPlane the driver's TLS follows: %w", err)
	}
	out := d.DeepCopy()
	out.Spec.TLS = inheritTLS(d.Spec.TLS, cp)
	return out, nil
}
