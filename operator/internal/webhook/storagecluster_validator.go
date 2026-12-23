// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The StorageCluster guard: a validating webhook that enforces what a
// supercluster and its members may be (design-superclusters.md §4.2, §4.4),
// and, on update, refuses a content change to an already-configured
// spec.backup.
//
// It once also refused a second cluster in a namespace, because every cluster's
// workload carried constant names. Every cluster now records names of its own
// (§6.1), and a supercluster's members share the Services the supercluster
// builds (§6.2), so clusters of any role share a namespace.
//
// The supercluster rules sit here rather than in CEL where they need to read
// another object (a member's supercluster, a supercluster's members) or to
// enumerate the keys a spec carries, which CEL cannot do. The backup rule
// joins them for the same reason, reaching further still: whether the control
// plane already holds spec.backup is not a fact about another Kubernetes
// object CEL could in principle be taught to read, but about the control
// plane's own record, which only an HTTP call can answer (see
// admitBackupConfigChange).

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"sort"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	atlascp "github.com/simplyblock/atlas/controlplane"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	clustercontroller "github.com/simplyblock/simplyblock-operator/internal/controllers/cluster"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
	"github.com/simplyblock/simplyblock-operator/internal/webapi"
)

// +kubebuilder:webhook:path=/validate-storage-simplyblock-io-v1alpha2-storagecluster,mutating=false,failurePolicy=fail,sideEffects=None,groups=storage.simplyblock.io,resources=storageclusters,verbs=create;update,versions=v1alpha2,name=vstoragecluster.simplyblock.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-storage-simplyblock-io-v1alpha2-storagecluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=storage.simplyblock.io,resources=storageclusters,verbs=delete,versions=v1alpha2,name=vstoragecluster-delete.simplyblock.io,admissionReviewVersions=v1

// StorageClusterValidator refuses a member whose supercluster does not resolve, a supercluster carrying fields that describe nodes, and the
// deletion of a supercluster its members still name.
//
// Creates and updates fail closed, because the webhook server runs inside the
// operator pod: its availability tracks the operator's, and a cluster created
// while the operator is down has nothing to reconcile it anyway. Deletes fail
// open, under a webhook entry of their own: an uninstall that removes the
// operator before the clusters would otherwise leave every cluster behind a
// webhook nothing answers, and the worst a missed check costs is a supercluster
// deleted while members still name it.
type StorageClusterValidator struct {
	Client  client.Client
	Decoder admission.Decoder

	// ControlPlane answers whether a cluster already has a backup
	// configuration -- the one fact admitBackupConfigChange needs, and the
	// reason this guard reaches outside the cluster at all. The same shared
	// instance the StorageCluster reconciler uses, authenticated per cluster
	// the same way: a bearer token attached to the context, not a client
	// built per request (see admitBackupConfigChange).
	ControlPlane BackupConfigReader
}

// BackupConfigReader is the one control-plane read admitBackupConfigChange
// needs. The reconciler's shared ControlPlane instance already satisfies it.
type BackupConfigReader interface {
	Cluster(ctx context.Context, clusterID string) (atlascp.Cluster, error)
}

// superclusterSpecFields are the spec fields a supercluster may carry with a
// value of its own: the field that makes it one, and the thresholds that apply
// to the members' combined capacity. Every other field describes nodes, which
// a supercluster does not have.
var superclusterSpecFields = map[string]bool{
	"supercluster":      true,
	"warningThreshold":  true,
	"criticalThreshold": true,
}

// Handle admits a cluster when every rule below holds.
func (v *StorageClusterValidator) Handle(
	ctx context.Context, req admission.Request,
) admission.Response {
	switch req.Operation {
	case admissionv1.Delete:
		return v.admitDelete(ctx, req)
	case admissionv1.Create, admissionv1.Update:
	default:
		return admission.Allowed("")
	}

	var cluster simplyblockv1alpha2.StorageCluster
	if err := v.Decoder.Decode(req, &cluster); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if cluster.Namespace == "" {
		cluster.Namespace = req.Namespace
	}

	if cluster.Spec.Supercluster != nil {
		return v.admitSupercluster(req)
	}
	switch req.Operation {
	case admissionv1.Create:
		if denial := hugePagesSizeDenial("", cluster.Spec.MinHugePagesSize); denial != "" {
			return admission.Denied(denial)
		}
		if cluster.Spec.SuperclusterRef != "" {
			return v.admitMembership(ctx, &cluster)
		}
	case admissionv1.Update:
		var old simplyblockv1alpha2.StorageCluster
		if len(req.OldObject.Raw) > 0 {
			if err := v.Decoder.DecodeRaw(req.OldObject, &old); err != nil {
				return admission.Errored(http.StatusBadRequest, err)
			}
		}
		if denial := hugePagesSizeDenial(
			old.Spec.MinHugePagesSize, cluster.Spec.MinHugePagesSize); denial != "" {
			return admission.Denied(denial)
		}
		return v.admitBackupConfigChange(ctx, req, &cluster)
	}
	return admission.Allowed("")
}

// hugePagesSizeDenial refuses a minHugePagesSize that does not read as a size,
// when the request is what states it: a create, or an update of a cluster that
// had none. The field cannot change once set, so that is the last moment the
// value can be corrected. A value the cluster already carries is left alone:
// refusing it would lock a cluster admitted before this check out of every
// other edit.
func hugePagesSizeDenial(was, stated string) string {
	if stated == "" || stated == was {
		return ""
	}
	if _, err := utils.ParseHugePagesSize(stated); err != nil {
		return fmt.Sprintf("spec.%v", err)
	}
	return ""
}

// admitMembership refuses a member whose superclusterRef names no supercluster
// in its namespace. The field is immutable, so a member admitted with a
// reference that does not resolve could only be deleted.
func (v *StorageClusterValidator) admitMembership(
	ctx context.Context, cluster *simplyblockv1alpha2.StorageCluster,
) admission.Response {
	var supercluster simplyblockv1alpha2.StorageCluster
	err := v.Client.Get(ctx, client.ObjectKey{
		Namespace: cluster.Namespace, Name: cluster.Spec.SuperclusterRef,
	}, &supercluster)
	switch {
	case apierrors.IsNotFound(err):
		return admission.Denied(fmt.Sprintf(
			"StorageCluster %s names supercluster %q in spec.superclusterRef, and namespace %s "+
				"holds no StorageCluster by that name. The reference is set at creation and never "+
				"changed, so create the supercluster first, or fix the name",
			cluster.Name, cluster.Spec.SuperclusterRef, cluster.Namespace))
	case err != nil:
		return admission.Errored(http.StatusInternalServerError, err)
	case supercluster.Spec.Supercluster == nil:
		return admission.Denied(fmt.Sprintf(
			"StorageCluster %s names %q in spec.superclusterRef, and %s is a standalone cluster "+
				"rather than a supercluster. A cluster becomes a supercluster only when it is "+
				"created with spec.supercluster",
			cluster.Name, cluster.Spec.SuperclusterRef, cluster.Spec.SuperclusterRef))
	}
	return admission.Allowed("")
}

// admitSupercluster refuses a supercluster whose spec carries a field other
// than its own and the capacity thresholds. A field holding its schema default
// counts as unset, because the API server writes defaults before admission and
// the author of the object wrote none of them.
func (v *StorageClusterValidator) admitSupercluster(req admission.Request) admission.Response {
	var raw struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Spec map[string]json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(req.Object.Raw, &raw); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	defaults, err := storageClusterSpecDefaults()
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}

	var refused []string
	for field, value := range raw.Spec {
		if superclusterSpecFields[field] {
			continue
		}
		if def, ok := defaults[field]; ok && sameJSON(def, value) {
			continue
		}
		refused = append(refused, "spec."+field)
	}
	if len(refused) == 0 {
		return admission.Allowed("")
	}
	sort.Strings(refused)
	name := raw.Metadata.Name
	if name == "" {
		name = req.Name
	}
	return admission.Denied(fmt.Sprintf(
		"supercluster %s carries %s, and a supercluster has no nodes for it to describe. "+
			"A supercluster may carry only spec.supercluster, spec.warningThreshold, and "+
			"spec.criticalThreshold; sizing and node settings belong on each member",
		name, strings.Join(refused, ", ")))
}

// admitBackupConfigChange refuses a content change to spec.backup that the
// control plane would refuse. spec.backup cannot be cleared once set -- a CEL
// rule on StorageClusterSpec, a fact about the object's own fields that needs no
// external read. Whether a *content* change (bucket, region, credentials) would
// be accepted needs the control plane's own record, exactly the kind of fact
// CEL cannot reach: a cluster with a store moves it to the new one, unless a
// move is already in progress, or the control plane predates moves and refuses
// to change a store it holds. Refusing those here says so while the user is
// looking, instead of leaving an edit on the object that is never applied.
func (v *StorageClusterValidator) admitBackupConfigChange(
	ctx context.Context, req admission.Request, newCluster *simplyblockv1alpha2.StorageCluster,
) admission.Response {
	if len(req.OldObject.Raw) == 0 {
		return admission.Allowed("")
	}
	var oldCluster simplyblockv1alpha2.StorageCluster
	if err := json.Unmarshal(req.OldObject.Raw, &oldCluster); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}

	// Setting spec.backup from none, and every edit that leaves it untouched,
	// need no external read at all -- only a change to its content does.
	if oldCluster.Spec.Backup == nil || reflect.DeepEqual(oldCluster.Spec.Backup, newCluster.Spec.Backup) {
		return admission.Allowed("")
	}
	// A cluster with no backend record yet has nothing for the control plane
	// to have accepted; the CEL no-clear rule is the only guard that applies
	// before creation produces a UUID.
	if oldCluster.Status.UUID == "" {
		return admission.Allowed("")
	}

	// Mirrors StorageClusterReconciler.sync(): a cluster's own recorded secret
	// authenticates the read as that cluster, since the control plane this
	// cluster belongs to may be on a different Kubernetes cluster where this
	// operator's own identity means nothing. An unreadable secret falls back
	// to the operator's own ambient credentials, same as sync() does.
	readCtx := ctx
	if secret, err := clustercontroller.ReadClusterSecret(ctx, v.Client, &oldCluster); err == nil && secret != "" {
		readCtx = webapi.WithBearerToken(ctx, secret)
	}

	reading, err := v.ControlPlane.Cluster(readCtx, oldCluster.Status.UUID)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	switch {
	case !reading.BackupConfigured:
		return admission.Allowed("")
	case reading.BackupStoreChanging == nil:
		return admission.Denied(
			"spec.backup cannot be changed: the control plane already holds a backup configuration " +
				"for this cluster, and its version cannot move a backup store")
	case *reading.BackupStoreChanging:
		return admission.Denied(
			"spec.backup cannot be changed while a backup store change is in progress: edit it again " +
				"once the s3_backup_store_change task has left status.tasks")
	}
	return admission.Allowed("")
}

// admitDelete refuses the deletion of a supercluster while a member names it.
// Every member names its supercluster in an immutable field, so a member left
// behind would name nothing for the rest of its life.
func (v *StorageClusterValidator) admitDelete(
	ctx context.Context, req admission.Request,
) admission.Response {
	if len(req.OldObject.Raw) == 0 {
		return admission.Allowed("")
	}
	var cluster simplyblockv1alpha2.StorageCluster
	if err := json.Unmarshal(req.OldObject.Raw, &cluster); err != nil {
		return admission.Errored(http.StatusBadRequest, err)
	}
	if cluster.Spec.Supercluster == nil {
		return admission.Allowed("")
	}
	namespace := cluster.Namespace
	if namespace == "" {
		namespace = req.Namespace
	}

	var clusters simplyblockv1alpha2.StorageClusterList
	if err := v.Client.List(ctx, &clusters, client.InNamespace(namespace)); err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	var members []string
	for i := range clusters.Items {
		if clusters.Items[i].Spec.SuperclusterRef == cluster.Name {
			members = append(members, clusters.Items[i].Name)
		}
	}
	if len(members) == 0 {
		return admission.Allowed("")
	}
	sort.Strings(members)
	return admission.Denied(fmt.Sprintf(
		"supercluster %s still has members (%s), and each names it in spec.superclusterRef, "+
			"which never changes. Delete the members first",
		cluster.Name, strings.Join(members, ", ")))
}
