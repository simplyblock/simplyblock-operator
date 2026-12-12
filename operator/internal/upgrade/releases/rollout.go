// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The rollout's generic steps: wait for the operator, upgrade the control plane,
// roll every cluster's storage plane onto its desired images, and verify
// (design-release-upgrade.md §6.5, steps 4 to 7). Each step that changes
// anything does it by creating an operation the operator performs, named for
// the target release, so the operation is the record of how far the rollout got
// and a rerun skips what succeeded (§8). They live here, beside the catalog
// that places module steps between them.

package releases

import (
	"context"
	"fmt"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/crdtypes"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"sigs.k8s.io/yaml"
)

// The identities of the generic steps.
const (
	IDApplyCRDs           upgrade.ID = "release-apply-crds"
	IDAwaitOperator       upgrade.ID = "release-await-operator"
	IDUnpinControlPlane   upgrade.ID = "release-unpin-control-plane"
	IDUpgradeControlPlane upgrade.ID = "release-upgrade-control-plane"
	IDRollStoragePlane    upgrade.ID = "release-roll-storage-plane"
	IDVerify              upgrade.ID = "release-verify"
)

// The objects a deployment's rollout reads by name.
const (
	operatorContainer = "manager"
	controlPlaneName  = "simplyblock"
)

// operatorDeployments are the names the operator Deployment has: the chart's,
// then the one OLM takes from the bundle's install strategy.
var operatorDeployments = []string{"simplyblock-operator", "simplyblock-operator-controller-manager"}

// Options are what a rollout is told rather than what it reads.
type Options struct {
	// SimplyblockImage is the control-plane image of the target release. The
	// control-plane step needs it, and refuses without it.
	SimplyblockImage string

	// SpdkImage, when set, is the SPDK image the target control plane reports
	// as its default. The storage-plane step waits for every cluster to report
	// it before planning a walk, which is the exact form of its readiness gate.
	SpdkImage string

	// Settle is how long after the control-plane upgrade the storage-plane step
	// waits before trusting what the clusters report, when SpdkImage is not
	// set: long enough for each cluster's reconciler to read the new record.
	Settle time.Duration

	// Poll is how often a wait reads again, and Timeout how long one waits.
	Poll    time.Duration
	Timeout time.Duration
}

func (o Options) withDefaults() Options {
	if o.Settle == 0 {
		o.Settle = 2 * time.Minute
	}
	if o.Poll == 0 {
		o.Poll = 10 * time.Second
	}
	if o.Timeout == 0 {
		o.Timeout = 24 * time.Hour
	}
	return o
}

// OperationName is the name of an operation a rollout to target creates, so a
// rerun finds the one an earlier run made.
func OperationName(target Version, parts ...string) string {
	release := strings.NewReplacer(".", "-", "+", "-").Replace(strings.ToLower(target.String()))
	return strings.Join(append([]string{"upgrade", release}, parts...), "-")
}

// step is the shape every generic step shares: it belongs to one stage, acts on
// the upgrade itself, and is described, applied, and verified by functions.
type step struct {
	id          upgrade.ID
	description string
	stage       upgrade.Stage

	// pending reports what is left to do as an action, or nil when the step's
	// effect is present.
	pending func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error)
	// validate reports why the step cannot run, or nil.
	validate func(ctx context.Context, s *upgrade.Scope) error
	// apply performs the step and waits for it.
	apply func(ctx context.Context, s *upgrade.Scope) error
}

func (st step) ID() upgrade.ID         { return st.id }
func (st step) Description() string    { return st.description }
func (st step) Stage() upgrade.Stage   { return st.stage }
func (st step) Phase() upgrade.Phase   { return "" }
func (st step) Requires() []upgrade.ID { return nil }

func (st step) Describe(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) (*upgrade.Action, error) {
	if !subject.IsUpgrade() {
		return nil, nil
	}
	return st.pending(ctx, s)
}

func (st step) Done(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) (bool, error) {
	if !subject.IsUpgrade() {
		return false, nil
	}
	action, err := st.pending(ctx, s)
	return action == nil, err
}

func (st step) Validate(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	if !subject.IsUpgrade() || st.validate == nil {
		return nil
	}
	return st.validate(ctx, s)
}

func (st step) Apply(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	if !subject.IsUpgrade() {
		return nil
	}
	return st.apply(ctx, s)
}

func (st step) Verify(ctx context.Context, s *upgrade.Scope, subject upgrade.Subject) error {
	if !subject.IsUpgrade() {
		return nil
	}
	action, err := st.pending(ctx, s)
	if err != nil {
		return err
	}
	if action != nil {
		return fmt.Errorf("%s: still to do after it ran: %s", st.id, action.Detail)
	}
	return nil
}

// await polls until done reports true, and returns its last word on timeout.
func await(ctx context.Context, o Options, what string, done func(ctx context.Context) (bool, string, error)) error {
	last := ""
	err := wait.PollUntilContextTimeout(ctx, o.Poll, o.Timeout, true, func(ctx context.Context) (bool, error) {
		ok, why, err := done(ctx)
		last = why
		return ok, err
	})
	if err != nil {
		if last != "" {
			return fmt.Errorf("waiting for %s: %s: %w", what, last, err)
		}
		return fmt.Errorf("waiting for %s: %w", what, err)
	}
	return nil
}

// readOperator reads the operator Deployment, under whichever name the chart
// or OLM gave it.
func readOperator(ctx context.Context, s *upgrade.Scope) (*appsv1.Deployment, error) {
	for _, name := range operatorDeployments {
		var d appsv1.Deployment
		err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &d)
		if err == nil {
			return &d, nil
		}
		if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("read the operator Deployment %s: %w", name, err)
		}
	}
	return nil, fmt.Errorf("no operator Deployment in %s: looked for %s",
		s.Namespace, strings.Join(operatorDeployments, ", "))
}

// operatorRelease is the tag of the image the operator container runs. When OLM
// pins the image by digest alone, the tag is in SB_OPERATOR_IMAGE, which
// the chart and the bundle both set to the operator's own image.
func operatorRelease(c corev1.Container) string {
	if tag := imageTag(c.Image); tag != "" {
		return tag
	}
	for _, e := range c.Env {
		if e.Name == "SB_OPERATOR_IMAGE" {
			return imageTag(e.Value)
		}
	}
	return ""
}

// awaitOperator waits until the operator Deployment runs the target release and
// is available. A tag that is not a version (latest, or none at all) cannot be
// compared, and availability alone decides then.
func awaitOperator(target Version, o Options) upgrade.Step {
	ready := func(ctx context.Context, s *upgrade.Scope) (string, bool, string, error) {
		d, err := readOperator(ctx, s)
		if err != nil {
			return "", false, "", err
		}
		for _, c := range d.Spec.Template.Spec.Containers {
			if c.Name != operatorContainer {
				continue
			}
			if v, err := ParseVersion(operatorRelease(c)); err == nil && !v.Equal(target) {
				return d.Name, false, fmt.Sprintf("%s runs %s", d.Name, c.Image), nil
			}
		}
		// The available count includes the old pods, and right after
		// `helm upgrade` the old pod is still available and still holds the leader
		// lease while the new one is the updated one. So no pod may remain beside
		// the updated ones, and they have to be the available ones, which is what
		// `kubectl rollout status` waits for.
		if d.Status.ObservedGeneration < d.Generation || d.Status.UpdatedReplicas < replicas(*d) ||
			d.Status.Replicas > d.Status.UpdatedReplicas || d.Status.AvailableReplicas < d.Status.UpdatedReplicas {
			return d.Name, false, d.Name + " has not finished rolling out", nil
		}
		return d.Name, true, "", nil
	}
	return step{
		id:          IDAwaitOperator,
		description: "waits until the operator runs the target release and is available",
		stage:       upgrade.StageReleaseRollout,
		pending: func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error) {
			name, ok, why, err := ready(ctx, s)
			if err != nil || ok {
				return nil, err
			}
			return &upgrade.Action{Rule: IDAwaitOperator, Verb: upgrade.VerbAwait,
				Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: name},
				Detail: fmt.Sprintf("%s -> the operator at %s", why, target)}, nil
		},
		apply: func(ctx context.Context, s *upgrade.Scope) error {
			return await(ctx, o, "the operator", func(ctx context.Context) (bool, string, error) {
				_, ok, why, err := ready(ctx, s)
				return ok, why, err
			})
		},
	}
}

// upgradeControlPlane moves a local control plane to the target image through
// a ControlPlaneOps Upgrade, which drains, applies, and verifies. A managed
// control plane is its hub's to upgrade, and the step only checks it is new
// enough.
func upgradeControlPlane(target Version, o Options) upgrade.Step {
	name := OperationName(target)
	return step{
		id:          IDUpgradeControlPlane,
		description: "upgrades a local control plane to the target image with a ControlPlaneOps Upgrade, and checks a managed one is new enough",
		stage:       upgrade.StageReleaseRollout,
		pending: func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error) {
			cp, err := readControlPlane(ctx, s)
			if err != nil || cp == nil || cp.Spec.Source.Local == nil {
				return nil, err
			}
			ops, err := readOps[simplyblockv1alpha2.ControlPlaneOps](ctx, s, name)
			if err != nil {
				return nil, err
			}
			if ops != nil && ops.Status.Phase == simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded {
				return nil, nil
			}
			// What runs is the status's record, which a spec naming no image
			// leaves the only answer.
			running := firstSet(cp.Status.Image, string(cp.Spec.Source.Local.Image))
			want, waiting, err := controlPlaneTarget(ctx, s, cp, target, o)
			if err != nil {
				return nil, err
			}
			if ops == nil && waiting != "" {
				return &upgrade.Action{Rule: IDUpgradeControlPlane, Verb: upgrade.VerbAwait,
					Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: name}, Detail: waiting}, nil
			}
			if ops == nil && want != "" && running == want {
				return nil, nil
			}
			verb, detail := upgrade.VerbCreate, fmt.Sprintf("%s -> %s", running, want)
			if ops != nil {
				verb, detail = upgrade.VerbAwait, fmt.Sprintf("%s is %s", name, phaseOrPending(string(ops.Status.Phase)))
			}
			return &upgrade.Action{Rule: IDUpgradeControlPlane, Verb: verb,
				Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: name}, Detail: detail}, nil
		},
		validate: func(ctx context.Context, s *upgrade.Scope) error {
			cp, err := readControlPlane(ctx, s)
			if err != nil || cp == nil {
				return err
			}
			if cp.Spec.Source.Managed != nil {
				if v, err := ParseVersion(cp.Status.Version); err == nil && v.LessThan(target) {
					return fmt.Errorf("the managed control plane reports %s, older than %s: "+
						"upgrade it from its hub first", cp.Status.Version, target)
				}
				return nil
			}
			// A ControlPlane naming no image moves to what the operator records,
			// so only a pinned one needs the target named.
			if cp.Spec.Source.Local != nil && cp.Spec.Source.Local.Image != "" && o.SimplyblockImage == "" {
				return fmt.Errorf("the target control-plane image is not known: pass --simplyblock-image")
			}
			return nil
		},
		apply: func(ctx context.Context, s *upgrade.Scope) error {
			cp, err := readControlPlane(ctx, s)
			if err != nil {
				return err
			}
			ops, err := readOps[simplyblockv1alpha2.ControlPlaneOps](ctx, s, name)
			if err != nil {
				return err
			}
			if failedInPreflight(ops) {
				if err := removeControlPlaneOps(ctx, s, o, ops); err != nil {
					return err
				}
				ops = nil
			}
			if ops == nil {
				if err := awaitAvailableControlPlane(ctx, s, o); err != nil {
					return err
				}
				ops = &simplyblockv1alpha2.ControlPlaneOps{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace},
					Spec: simplyblockv1alpha2.ControlPlaneOpsSpec{
						ControlPlaneRef: controlPlaneName,
						Action:          simplyblockv1alpha2.ControlPlaneOpsActionUpgrade,
						Upgrade:         &simplyblockv1alpha2.UpgradeSpec{Image: crdtypes.ImageReference(upgradeTargetOf(cp, o))},
					},
				}
				if err := s.Client.Create(ctx, ops); err != nil && !apierrors.IsAlreadyExists(err) {
					return fmt.Errorf("create %s: %w", name, err)
				}
			}
			return awaitControlPlaneOps(ctx, s, o, name)
		},
	}
}

// failedInPreflight is an Upgrade that gave up before it changed anything: the
// control plane was not Available within the Preflight deadline. It stays
// Failed, so a rerun that waited on it would fail the same way every time.
func failedInPreflight(ops *simplyblockv1alpha2.ControlPlaneOps) bool {
	return ops != nil && ops.Status.Phase == simplyblockv1alpha2.ControlPlaneOpsPhaseFailed &&
		ops.Status.Step.State == string(simplyblockv1alpha2.ControlPlaneOpsStepPreflight)
}

// removeControlPlaneOps deletes an operation and waits until it is gone, so the
// create that follows makes a new one under the same name.
func removeControlPlaneOps(
	ctx context.Context, s *upgrade.Scope, o Options, ops *simplyblockv1alpha2.ControlPlaneOps,
) error {
	if err := s.Client.Delete(ctx, ops); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s, which failed in Preflight: %w", ops.Name, err)
	}
	return await(ctx, o, "the failed "+ops.Name+" to be gone", func(ctx context.Context) (bool, string, error) {
		left, err := readOps[simplyblockv1alpha2.ControlPlaneOps](ctx, s, ops.Name)
		return err == nil && left == nil, ops.Name + " is still there", err
	})
}

// awaitAvailableControlPlane holds the Upgrade until the control plane is
// Available. The operator replaces the FoundationDB pods when it moves to the
// target release, and the control plane is Degraded for as long as that takes:
// an Upgrade created meanwhile spends its Preflight deadline waiting for the
// same thing, and fails when the replacement outlasts it.
func awaitAvailableControlPlane(ctx context.Context, s *upgrade.Scope, o Options) error {
	return await(ctx, o, "the control plane to be Available", func(ctx context.Context) (bool, string, error) {
		cp, err := readControlPlane(ctx, s)
		if err != nil || cp == nil {
			return cp == nil && err == nil, "", err
		}
		if cp.Status.Phase == simplyblockv1alpha2.ControlPlanePhaseAvailable {
			return true, "", nil
		}
		return false, fmt.Sprintf("the control plane is %s", phaseOrPending(string(cp.Status.Phase))), nil
	})
}

func awaitControlPlaneOps(ctx context.Context, s *upgrade.Scope, o Options, name string) error {
	return await(ctx, o, name, func(ctx context.Context) (bool, string, error) {
		ops, err := readOps[simplyblockv1alpha2.ControlPlaneOps](ctx, s, name)
		if err != nil || ops == nil {
			return false, "", err
		}
		switch ops.Status.Phase {
		case simplyblockv1alpha2.ControlPlaneOpsPhaseSucceeded:
			return true, "", nil
		case simplyblockv1alpha2.ControlPlaneOpsPhaseFailed, simplyblockv1alpha2.ControlPlaneOpsPhaseAborted:
			return false, "", fmt.Errorf("%s %s: %s", name, ops.Status.Phase, ops.Status.Message)
		}
		return false, fmt.Sprintf("%s is %s: %s", name, phaseOrPending(string(ops.Status.Phase)), ops.Status.Message), nil
	})
}

// rollStoragePlane rolls every storage cluster onto its nodes' desired images,
// one cluster after the other, with a RollingRestart that restarts only the
// nodes not yet on them.
//
// A walk is planned from what each node reports, so it is not created before
// the clusters report what the upgraded control plane says: its default images
// reach a cluster's status on the cluster reconciler's next pass, and the
// nodes' desired images on theirs. Planned earlier, a walk would find every
// node current against the old default and restart nothing.
func rollStoragePlane(target Version, o Options) upgrade.Step {
	return step{
		id:          IDRollStoragePlane,
		description: "rolls each storage cluster onto its nodes' desired images with a RollingRestart of the out-of-date nodes",
		stage:       upgrade.StageReleaseRollout,
		pending: func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error) {
			clusters, err := listClusters(ctx, s)
			if err != nil {
				return nil, err
			}
			var todo []string
			for i := range clusters {
				name := OperationName(target, clusters[i].Name, "restart")
				ops, err := readOps[simplyblockv1alpha2.StorageClusterOps](ctx, s, name)
				if err != nil {
					return nil, err
				}
				if ops == nil || ops.Status.Phase != simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded {
					todo = append(todo, clusters[i].Name)
				}
			}
			if len(todo) == 0 {
				return nil, nil
			}
			return &upgrade.Action{Rule: IDRollStoragePlane, Verb: upgrade.VerbCreate,
				Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: OperationName(target, "storage-plane")},
				Detail: "RollingRestart, selection OutOfDate, of " + strings.Join(todo, ", ")}, nil
		},
		apply: func(ctx context.Context, s *upgrade.Scope) error {
			clusters, err := listClusters(ctx, s)
			if err != nil {
				return err
			}
			for i := range clusters {
				if err := rollCluster(ctx, s, target, o, clusters[i].Name); err != nil {
					return err
				}
			}
			return nil
		},
	}
}

func rollCluster(ctx context.Context, s *upgrade.Scope, target Version, o Options, cluster string) error {
	name := OperationName(target, cluster, "restart")
	ops, err := readOps[simplyblockv1alpha2.StorageClusterOps](ctx, s, name)
	if err != nil {
		return err
	}
	if ops == nil {
		if err := await(ctx, o, "cluster "+cluster+" to report the target's images",
			func(ctx context.Context) (bool, string, error) { return clusterSettled(ctx, s, target, o, cluster) }); err != nil {
			return err
		}
		ops = &simplyblockv1alpha2.StorageClusterOps{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: s.Namespace},
			Spec: simplyblockv1alpha2.StorageClusterOpsSpec{
				ClusterRef: cluster,
				Action:     simplyblockv1alpha2.StorageClusterOpsActionRollingRestart,
				RollingRestart: &simplyblockv1alpha2.RollingRestartSpec{
					RefreshSNodeAPI: true,
					Selection:       simplyblockv1alpha2.RollingRestartSelectionOutOfDate,
				},
			},
		}
		if err := s.Client.Create(ctx, ops); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create %s: %w", name, err)
		}
	}
	return AwaitClusterOps(ctx, s, o, name)
}

// AwaitClusterOps waits for a StorageClusterOps to succeed, and fails with its
// message when it fails or is aborted.
func AwaitClusterOps(ctx context.Context, s *upgrade.Scope, o Options, name string) error {
	return await(ctx, o.withDefaults(), name, func(ctx context.Context) (bool, string, error) {
		ops, err := readOps[simplyblockv1alpha2.StorageClusterOps](ctx, s, name)
		if err != nil || ops == nil {
			return false, "", err
		}
		switch ops.Status.Phase {
		case simplyblockv1alpha2.StorageClusterOpsPhaseSucceeded:
			return true, "", nil
		case simplyblockv1alpha2.StorageClusterOpsPhaseFailed, simplyblockv1alpha2.StorageClusterOpsPhaseAborted:
			return false, "", fmt.Errorf("%s %s: %s", name, ops.Status.Phase, ops.Status.Message)
		}
		return false, fmt.Sprintf("%s is %s: %s", name, phaseOrPending(string(ops.Status.Phase)), ops.Status.Message), nil
	})
}

// clusterSettled is the storage-plane step's readiness gate for one cluster.
func clusterSettled(
	ctx context.Context, s *upgrade.Scope, target Version, o Options, name string,
) (bool, string, error) {
	var cluster simplyblockv1alpha2.StorageCluster
	if err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &cluster); err != nil {
		return false, "", fmt.Errorf("read cluster %s: %w", name, err)
	}

	if o.SpdkImage != "" {
		if cluster.Status.DefaultSpdkImage != o.SpdkImage {
			return false, fmt.Sprintf("the cluster reports %q as the default SPDK image, not %q",
				cluster.Status.DefaultSpdkImage, o.SpdkImage), nil
		}
	} else {
		ops, err := readOps[simplyblockv1alpha2.ControlPlaneOps](ctx, s, OperationName(target))
		if err != nil {
			return false, "", err
		}
		if ops != nil && ops.Status.CompletedAt != nil && time.Since(ops.Status.CompletedAt.Time) < o.Settle {
			return false, "letting the clusters read the upgraded control plane", nil
		}
	}

	var nodes simplyblockv1alpha2.StorageNodeList
	if err := s.Client.List(ctx, &nodes, client.InNamespace(s.Namespace)); err != nil {
		return false, "", fmt.Errorf("list the storage nodes: %w", err)
	}
	var clusterSpdk, clusterProxy crdtypes.ImageReference
	if cluster.Spec.StorageNodes != nil {
		clusterSpdk, clusterProxy = cluster.Spec.StorageNodes.SpdkImage, cluster.Spec.StorageNodes.SpdkProxyImage
	}
	listed, listedProxy, recordedBy, err := listedImages(ctx, s, client.ObjectKeyFromObject(&cluster))
	if err != nil {
		return false, "", err
	}
	// A record from the previous release's operator names the previous images:
	// the target's operator has not resolved yet.
	if recordedBy != "" && strings.TrimPrefix(recordedBy, "v") != strings.TrimPrefix(target.Original(), "v") {
		return false, fmt.Sprintf("the operator's image record is still release %s's", recordedBy), nil
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if node.Spec.ClusterRef != name || node.Status.UUID == "" {
			continue
		}
		want := firstSet(node.Spec.Config.SpdkImage, string(clusterSpdk), listed, cluster.Status.DefaultSpdkImage)
		if node.Status.DesiredSpdkImage != want {
			return false, fmt.Sprintf("node %s has not resolved its desired image yet", node.Name), nil
		}
		// The proxy follows the ControlPlane's image, which the upgrade has
		// just changed: a restart before the node resolved it carries the old.
		wantProxy := firstSet(node.Spec.Config.SpdkProxyImage, string(clusterProxy), listedProxy,
			cluster.Status.DefaultSpdkProxyImage)
		if wantProxy != "" && node.Status.DesiredSpdkProxyImage != wantProxy {
			return false, fmt.Sprintf("node %s has not resolved its desired proxy image yet", node.Name), nil
		}
	}
	return true, "", nil
}

// verify waits until every storage cluster is online and every node runs its
// desired images.
func verify() upgrade.Step {
	check := func(ctx context.Context, s *upgrade.Scope) (bool, string, error) {
		clusters, err := listClusters(ctx, s)
		if err != nil {
			return false, "", err
		}
		for i := range clusters {
			if clusters[i].Status.Phase != simplyblockv1alpha2.StorageClusterPhaseOnline {
				return false, fmt.Sprintf("cluster %s is %s", clusters[i].Name, clusters[i].Status.Phase), nil
			}
		}
		var nodes simplyblockv1alpha2.StorageNodeList
		if err := s.Client.List(ctx, &nodes, client.InNamespace(s.Namespace)); err != nil {
			return false, "", fmt.Errorf("list the storage nodes: %w", err)
		}
		for i := range nodes.Items {
			node := &nodes.Items[i]
			if node.Status.Phase == simplyblockv1alpha2.StorageNodePhaseRemoved {
				continue
			}
			if node.Status.Phase != simplyblockv1alpha2.StorageNodePhaseOnline {
				return false, fmt.Sprintf("node %s is %s", node.Name, node.Status.Phase), nil
			}
			if node.Status.ImagesCurrent != nil && !*node.Status.ImagesCurrent {
				return false, fmt.Sprintf("node %s does not run its desired images", node.Name), nil
			}
		}
		return true, "", nil
	}
	o := Options{}.withDefaults()
	o.Timeout = 30 * time.Minute
	return step{
		id:          IDVerify,
		description: "waits until every storage cluster is online and every node runs its desired images",
		stage:       upgrade.StageReleaseRollout,
		pending: func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error) {
			ok, why, err := check(ctx, s)
			if err != nil || ok {
				return nil, err
			}
			return &upgrade.Action{Rule: IDVerify, Verb: upgrade.VerbVerify,
				Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: "deployment"}, Detail: why}, nil
		},
		apply: func(ctx context.Context, s *upgrade.Scope) error {
			return await(ctx, o, "the deployment to settle", func(ctx context.Context) (bool, string, error) { return check(ctx, s) })
		},
	}
}

func readControlPlane(ctx context.Context, s *upgrade.Scope) (*simplyblockv1alpha2.ControlPlane, error) {
	var cp simplyblockv1alpha2.ControlPlane
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: controlPlaneName}, &cp)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the ControlPlane: %w", err)
	}
	return &cp, nil
}

// readOps reads an operation by name, and nil when there is none.
func readOps[T any, P interface {
	*T
	client.Object
}](ctx context.Context, s *upgrade.Scope, name string) (P, error) {
	obj := P(new(T))
	err := s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", name, err)
	}
	return obj, nil
}

func listClusters(ctx context.Context, s *upgrade.Scope) ([]simplyblockv1alpha2.StorageCluster, error) {
	var list simplyblockv1alpha2.StorageClusterList
	if err := s.Client.List(ctx, &list, client.InNamespace(s.Namespace)); err != nil {
		return nil, fmt.Errorf("list the storage clusters: %w", err)
	}
	return list.Items, nil
}

// listedImages are the ultra and spdk-proxy images the operator records for a
// cluster in resolved.yaml of simplyblock-images: the cluster's own
// resolution, else the installation's (design-image-list.md §8.1, §8.7), with
// the release the record was written by, empty for a development build. An
// image is empty where the operator records none, as before Phase 3, and the
// control plane's default then decides as it did.
func listedImages(
	ctx context.Context, s *upgrade.Scope, cluster client.ObjectKey,
) (ultra, proxy, release string, err error) {
	var cm corev1.ConfigMap
	err = s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: images.ImagesConfigMap}, &cm)
	if apierrors.IsNotFound(err) {
		return "", "", "", nil
	}
	if err != nil {
		return "", "", "", fmt.Errorf("read ConfigMap %s: %w", images.ImagesConfigMap, err)
	}
	type record struct {
		Image string `json:"image"`
	}
	var resolved struct {
		Release  string                       `json:"release"`
		Images   map[string]record            `json:"images"`
		Clusters map[string]map[string]record `json:"clusters"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data[images.ResolvedKey]), &resolved); err != nil {
		return "", "", "", fmt.Errorf("%s of ConfigMap %s: %w", images.ResolvedKey, images.ImagesConfigMap, err)
	}
	of := func(name images.ClusterScoped) string {
		if own, ok := resolved.Clusters[cluster.String()][string(name)]; ok {
			return own.Image
		}
		return resolved.Images[string(name)].Image
	}
	return of(images.Ultra), of(images.SPDKProxy), resolved.Release, nil
}

// imageTag is the tag of an image reference, empty for a digest-only one.
func imageTag(image string) string {
	image, _, _ = strings.Cut(image, "@")
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon <= slash {
		return ""
	}
	return image[colon+1:]
}

func replicas(d appsv1.Deployment) int32 {
	if d.Spec.Replicas == nil {
		return 1
	}
	return *d.Spec.Replicas
}

func phaseOrPending(phase string) string {
	if phase == "" {
		return "Pending"
	}
	return phase
}

func firstSet(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// upgradeTargetOf is the image a release upgrade's ControlPlaneOps names: the
// chart's target for a ControlPlane that pins its image, and none for one that
// follows the image list, which the operator then resolves itself.
func upgradeTargetOf(cp *simplyblockv1alpha2.ControlPlane, o Options) string {
	if cp != nil && cp.Spec.Source.Local != nil && cp.Spec.Source.Local.Image != "" {
		return o.SimplyblockImage
	}
	return ""
}

// controlPlaneTarget is the image the release upgrade moves a local control
// plane to. A ControlPlane pinning its image moves to the chart's target. One
// following the image list moves to what the target release's operator
// records for it in resolved.yaml, with the digest, channel, mirror, and
// override that record carries; waiting says why there is no target yet.
func controlPlaneTarget(
	ctx context.Context, s *upgrade.Scope, cp *simplyblockv1alpha2.ControlPlane, target Version, o Options,
) (want, waiting string, err error) {
	if cp.Spec.Source.Local.Image != "" {
		return o.SimplyblockImage, "", nil
	}
	listed, recordedBy, err := listedControlPlaneImage(ctx, s, cp)
	if err != nil {
		return "", "", err
	}
	if listed == "" {
		return "", "the operator has not recorded the control plane's image yet", nil
	}
	if recordedBy != "" && strings.TrimPrefix(recordedBy, "v") != strings.TrimPrefix(target.Original(), "v") {
		return "", fmt.Sprintf("the operator's image record is still release %s's", recordedBy), nil
	}
	return listed, "", nil
}

// listedControlPlaneImage is the simplyblock image the operator records for the
// ControlPlane in resolved.yaml: its own resolution, else the installation's,
// with the release the record was written by.
func listedControlPlaneImage(
	ctx context.Context, s *upgrade.Scope, cp *simplyblockv1alpha2.ControlPlane,
) (image, release string, err error) {
	var cm corev1.ConfigMap
	err = s.Client.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: images.ImagesConfigMap}, &cm)
	if apierrors.IsNotFound(err) {
		return "", "", nil
	}
	if err != nil {
		return "", "", fmt.Errorf("read ConfigMap %s: %w", images.ImagesConfigMap, err)
	}
	type record struct {
		Image string `json:"image"`
	}
	var resolved struct {
		Release string                       `json:"release"`
		Images  map[string]record            `json:"images"`
		Objects map[string]map[string]record `json:"objects"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data[images.ResolvedKey]), &resolved); err != nil {
		return "", "", fmt.Errorf("%s of ConfigMap %s: %w", images.ResolvedKey, images.ImagesConfigMap, err)
	}
	key := "ControlPlane/" + cp.Namespace + "/" + cp.Name
	if own, ok := resolved.Objects[key][string(images.Simplyblock)]; ok {
		return own.Image, resolved.Release, nil
	}
	return resolved.Images[string(images.Simplyblock)].Image, resolved.Release, nil
}

// unpinControlPlane removes a local ControlPlane's spec.source.local.image, so
// the control plane follows the image list from then on: overrides and new
// releases reach it through upgrade operations instead of a pinned image. It
// waits until the target release's operator has recorded what runs in
// status.image, which the control plane keeps running, so removing the pin
// rolls nothing.
func unpinControlPlane(_ Version, o Options) upgrade.Step {
	return step{
		id:          IDUnpinControlPlane,
		description: "removes a local control plane's pinned image once the operator records what runs, so it follows the image list",
		stage:       upgrade.StageReleaseRollout,
		pending: func(ctx context.Context, s *upgrade.Scope) (*upgrade.Action, error) {
			cp, err := readControlPlane(ctx, s)
			if err != nil || cp == nil || cp.Spec.Source.Local == nil || cp.Spec.Source.Local.Image == "" {
				return nil, err
			}
			return &upgrade.Action{Rule: IDUnpinControlPlane, Verb: upgrade.VerbUpdate,
				Object: upgrade.ObjectRef{Namespace: s.Namespace, Name: cp.Name},
				Detail: fmt.Sprintf("spec.source.local.image %s, which the control plane keeps running", cp.Spec.Source.Local.Image)}, nil
		},
		apply: func(ctx context.Context, s *upgrade.Scope) error {
			if err := await(ctx, o, "the operator to record the control plane's image", func(ctx context.Context) (bool, string, error) {
				cp, err := readControlPlane(ctx, s)
				if err != nil || cp == nil || cp.Spec.Source.Local == nil {
					return cp == nil || (cp != nil && cp.Spec.Source.Local == nil), "", err
				}
				if cp.Status.Image == "" {
					return false, "status.image is not recorded yet", nil
				}
				return true, "", nil
			}); err != nil {
				return err
			}
			cp, err := readControlPlane(ctx, s)
			if err != nil || cp == nil || cp.Spec.Source.Local == nil || cp.Spec.Source.Local.Image == "" {
				return err
			}
			base := cp.DeepCopy()
			cp.Spec.Source.Local.Image = ""
			if err := s.Client.Patch(ctx, cp, client.MergeFrom(base)); err != nil {
				return fmt.Errorf("unpin ControlPlane %s: %w", cp.Name, err)
			}
			return nil
		},
	}
}
