// Running the migration of migrate.go in the operator: which CRDs are
// simplyblock's, the CRDs this release ships, and the loop that makes passes
// until nothing is left.

package groupsnapshot

import (
	"context"
	"fmt"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/simplyblock/simplyblock-operator/internal/prerequisites"
)

// +kubebuilder:rbac:groups=groupsnapshot.storage.k8s.io,resources=volumegroupsnapshots;volumegroupsnapshotcontents;volumegroupsnapshotclasses,verbs=get;list;update
// +kubebuilder:rbac:groups=groupsnapshot.storage.k8s.io,resources=volumegroupsnapshotcontents/status,verbs=update
// +kubebuilder:rbac:groups=snapshot.storage.k8s.io,resources=volumesnapshots,verbs=get;list;update
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions/status,verbs=update,resourceNames=volumegroupsnapshotclasses.groupsnapshot.storage.k8s.io;volumegroupsnapshotcontents.groupsnapshot.storage.k8s.io;volumegroupsnapshots.groupsnapshot.storage.k8s.io

const (
	// The marks Helm leaves on what a release installed. A CRD the chart
	// installed keeps them after the chart stops rendering it (its
	// helm.sh/resource-policy is keep).
	helmManagedByLabel      = "app.kubernetes.io/managed-by"
	helmManagedBy           = "Helm"
	helmReleaseNamespaceKey = "meta.helm.sh/release-namespace"

	// The snapshot controller the chart and the operator's manifest both
	// install. It looks for the group's CRDs when it starts and serves group
	// snapshots only if it finds the version it speaks, so it is started again
	// once the CRDs are the shipped ones.
	snapshotControllerNamespace = "kube-system"
	snapshotControllerName      = "simplyblock-snapshot-controller"
	restartedAnnotation         = "storage.simplyblock.io/group-snapshot-crds-migrated-at"

	fieldOwner = client.FieldOwner("simplyblock-operator-groupsnapshot")

	// How long the loop waits: for the API server to serve what a pass
	// applied, after a pass that failed, and between looks once nothing is left.
	afterApply   = 5 * time.Second
	afterFailure = 30 * time.Second
	atRest       = 10 * time.Minute
)

// InstalledBySimplyblock reports whether a CRD of the group came from
// simplyblock: from the operator's own manifest, or from a Helm release in the
// operator's namespace, which is the simplyblock chart. Anything else, the
// CRDs of a platform or of a cluster administrator, is somebody else's.
func InstalledBySimplyblock(operatorNamespace string) func(*unstructured.Unstructured) bool {
	return func(crd *unstructured.Unstructured) bool {
		labels, annotations := crd.GetLabels(), crd.GetAnnotations()
		if labels[prerequisites.LabelInstalledBy] == prerequisites.SnapshotController.Name {
			return true
		}
		return labels[helmManagedByLabel] == helmManagedBy &&
			operatorNamespace != "" && annotations[helmReleaseNamespaceKey] == operatorNamespace
	}
}

// ShippedCRDs are the group's CRDs of this release, from the manifest the
// operator installs the snapshot controller with. They carry no mark of who
// installed them: applied over a CRD of the chart, that stays the chart's.
func ShippedCRDs() (map[string]*unstructured.Unstructured, error) {
	objs, err := prerequisites.SnapshotController.Objects()
	if err != nil {
		return nil, err
	}
	names := CRDNames()
	crds := map[string]*unstructured.Unstructured{}
	for _, o := range objs {
		if o.GetKind() != crdGVK.Kind || !slices.Contains(names, o.GetName()) {
			continue
		}
		labels := o.GetLabels()
		delete(labels, prerequisites.LabelInstalledBy)
		o.SetLabels(labels)
		annotations := o.GetAnnotations()
		delete(annotations, prerequisites.AnnotationDigest)
		o.SetAnnotations(annotations)
		if storageVersion(o) != StorageVersion {
			return nil, fmt.Errorf("the shipped CRD %s stores %q, not %q", o.GetName(), storageVersion(o), StorageVersion)
		}
		crds[o.GetName()] = o
	}
	if len(crds) != len(names) {
		return nil, fmt.Errorf("the snapshot controller manifest ships %d of the %d CRDs of %s", len(crds), len(names), Group)
	}
	return crds, nil
}

// Handover runs the migration for as long as the operator leads. Most clusters
// need one look: the CRDs are a platform's, or already at StorageVersion.
type Handover struct {
	Migration Migration

	// Now is the clock the restart of the snapshot controller is stamped
	// with. Nil is time.Now.
	Now func() time.Time
}

// NewHandover is the Handover of an operator running in operatorNamespace.
func NewHandover(c client.Client, operatorNamespace string) (*Handover, error) {
	shipped, err := ShippedCRDs()
	if err != nil {
		return nil, err
	}
	return &Handover{Migration: Migration{
		Client:     c,
		Shipped:    shipped,
		Ours:       InstalledBySimplyblock(operatorNamespace),
		FieldOwner: fieldOwner,
	}}, nil
}

// NeedLeaderElection keeps the migration to one operator replica.
func (h *Handover) NeedLeaderElection() bool { return true }

// Start makes passes until ctx ends. A failure is logged and tried again: the
// operator has other work, and none of it depends on this.
func (h *Handover) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("groupsnapshot-handover")
	reported := map[string]bool{}
	for {
		wait := h.pass(log.IntoContext(ctx, logger), reported)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// pass makes one pass and says how long to wait before the next.
func (h *Handover) pass(ctx context.Context, reported map[string]bool) time.Duration {
	logger := log.FromContext(ctx)
	progress, err := h.Migration.Run(ctx)
	if progress.Changed() {
		logger.Info("migrating the VolumeGroupSnapshot CRDs to "+StorageVersion,
			"applied", progress.Applied, "contentsConverted", progress.Converted,
			"snapshotOwnersRetargeted", progress.Retargeted,
			"objectsRewritten", progress.Rewritten, "pruned", progress.Pruned)
	}
	for _, name := range progress.Foreign {
		if !reported[name] {
			reported[name] = true
			logger.Info("a VolumeGroupSnapshot CRD stores a version older than "+StorageVersion+
				" and was not installed by simplyblock; it is left to whoever installed it", "crd", name)
		}
	}
	if err != nil {
		logger.Error(err, "the VolumeGroupSnapshot CRDs are not migrated yet")
		return afterFailure
	}
	if len(progress.Pruned) > 0 {
		if err := h.restartSnapshotController(ctx); err != nil {
			logger.Error(err, "the snapshot controller was not restarted; group snapshots stay off in it until it is")
			return afterFailure
		}
	}
	if !progress.Done() {
		return afterApply
	}
	return atRest
}

// restartSnapshotController rolls the snapshot controller simplyblock runs, if
// there is one. A cluster whose platform runs the controller has none.
func (h *Handover) restartSnapshotController(ctx context.Context) error {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	deployment := &appsv1.Deployment{}
	deployment.Namespace, deployment.Name = snapshotControllerNamespace, snapshotControllerName
	patch := fmt.Sprintf(`{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`,
		restartedAnnotation, now().UTC().Format(time.RFC3339))
	err := h.Migration.Client.Patch(ctx, deployment, client.RawPatch(types.StrategicMergePatchType, []byte(patch)))
	return client.IgnoreNotFound(err)
}
