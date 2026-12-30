// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Whether the database's log and storage processes may share a worker with
// another of their class.
//
// The fault domain is the worker (spec.faultDomain.key is the hostname), so two
// log or two storage processes on one worker are one FoundationDB zone: losing
// the worker loses both, and double redundancy does not survive that. A
// preferred anti-affinity let it happen whenever the scheduler had no other
// choice, which is every drain on a cluster whose volumes keep a pod in its
// zone (EBS, 2026-11-18: three drains stacked a class on one worker, the third
// took every remaining log and storage process down at once, and the database
// was unavailable for two minutes). A pod left Pending is one process missing,
// which the redundancy mode is there for.
//
// The rule is required where it can be met and preferred where it cannot. A
// storage class needs a worker per process. A log class needs one more: the
// FoundationDB operator's default podUpdateStrategy (ReplaceTransactionSystem)
// replaces a log pod whose template changed by creating the new process group
// before removing the old, so with no spare worker every new log pod is Pending
// beside the old ones, and the old ones go one at a time, each after five
// minutes of missing processes and with the redundancy one log short. Storage
// pods are recreated in place. The choice is written into the pod template, and the
// FoundationDB operator replaces pods whose template changed, so it is made to
// change as rarely as possible: a class that is required stays required, and
// workers that are cordoned or NotReady still count, so no drain or node
// update flips it.
//
// A control plane that names a failure-domain label
// (spec.source.local.foundationDB.faultDomainLabel) has the domain as the fault
// domain instead: each process reads the label of the Node it runs on as its
// zone, so FoundationDB keeps the copies of its data and of its log in
// different domains and the FoundationDB operator elects one coordinator per
// domain. With the worker as the zone on a fleet of two workers per domain, two
// of three processes of a class and two of three coordinators landed in one
// domain, and taking that domain down stopped the database for as long as it
// was down (openshift-baremetal stress, 2026-12-29). The classes are spread
// over the domains by a topology spread constraint beside the rule over
// workers, required and preferred by the same reasoning: a domain per process,
// every worker labeled, and no class already stacked in one domain. The skew is
// one, not zero, because the replacement of a log pod runs one pod over.
//
// A fleet with fewer domains than coordinators cannot have the domain as the
// zone: the FoundationDB operator elects one coordinator per zone and would
// never finish. The label is not refused there. The worker stays the zone and
// the pods are spread over the domains there are as a preference, which is the
// most two domains allow: one of them holds two of three coordinators whatever
// is done, and its loss stops the database. Once the fleet has a domain per
// coordinator the label becomes the zone.

package controlplane

import (
	"context"
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// The labels the FoundationDB operator puts on the database's pods, as the
// cluster's spec.labels tells it to.
const (
	fdbClusterNameLabel    = utils.LabelFDBClusterName
	fdbProcessClassLabel   = "foundationdb.org/fdb-process-class"
	fdbProcessGroupIDLabel = "foundationdb.org/fdb-process-group-id"
)

// The two process classes whose placement is decided here.
const (
	fdbClassLog     = "log"
	fdbClassStorage = "storage"
)

// fdbSpread is, per class, whether no two of its pods may share a worker. The
// zero value is the preferred rule on both.
type fdbSpread struct {
	log     bool
	storage bool

	// logDomain and storageDomain are whether the class's spread over the
	// failure domains is required. They are read only when the control plane
	// names a failure-domain label.
	logDomain     bool
	storageDomain bool

	// zoneByWorker is a control plane that names a failure-domain label on a
	// fleet with fewer domains than coordinators. The FoundationDB operator
	// elects one coordinator per zone, so the domain cannot be the zone there:
	// the worker stays the zone, and the label only spreads the pods. Read only
	// when the control plane names a label; false is the label as the zone.
	zoneByWorker bool
}

// requiredByDomain reports the choice over failure domains for a class.
func (s fdbSpread) requiredByDomain(class string) bool {
	switch class {
	case fdbClassLog:
		return s.logDomain
	case fdbClassStorage:
		return s.storageDomain
	default:
		return false
	}
}

// fdbFaultDomainLabel is the Node label the database's fault domain is read
// from, empty when it is the worker.
func fdbFaultDomainLabel(cp *simplyblockv1alpha2.ControlPlane) string {
	fdb := foundationDBSpecOf(cp)
	if fdb == nil || fdb.FaultDomainLabel == corev1.LabelHostname {
		return ""
	}
	return fdb.FaultDomainLabel
}

// nodeLabelVariable is the variable the unified monitor publishes a Node label
// under, once it is told to watch its Node: the key upper-cased, with "/" and
// "." as "_".
func nodeLabelVariable(label string) string {
	return "$NODE_LABEL_" + strings.ToUpper(strings.NewReplacer("/", "_", ".", "_").Replace(label))
}

// fdbFaultDomain is the cluster's spec.faultDomain. The worker is the form
// clusters carried before a label could be named, unchanged. With a label, the
// zone is the label's value on the process's Node rather than the Node's name,
// which is what makes two workers of one domain one zone to FoundationDB.
func fdbFaultDomain(label string) map[string]any {
	if label == "" {
		return map[string]any{"key": corev1.LabelHostname}
	}
	return map[string]any{"key": label, "valueFrom": nodeLabelVariable(label)}
}

// required reports the choice for a class.
func (s fdbSpread) required(class string) bool {
	switch class {
	case fdbClassLog:
		return s.log
	case fdbClassStorage:
		return s.storage
	default:
		return false
	}
}

// transientTaintPrefix marks the taints Kubernetes sets for a Node's condition
// (cordoned, NotReady, unreachable, under pressure). They pass, and a worker
// carrying one is still where the database will run again.
const transientTaintPrefix = "node.kubernetes.io/"

// decideFDBSpread chooses the rule for each class from the cluster as it is,
// for a database of the given coordinator count. The count is the one the
// cluster is written with, not the spec's: while a change of count is held
// (scaling.go) the two differ, and sizing the rule by the spec would rewrite
// the pod templates, and have the FoundationDB operator replace every log pod,
// for a change that was not handed over.
func decideFDBSpread(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane, processes int64,
) (fdbSpread, error) {
	live, err := liveFDBSpread(ctx, c, cp.Namespace)
	if err != nil {
		return fdbSpread{}, err
	}
	nodes, err := eligibleFDBWorkers(ctx, c, cp)
	if err != nil {
		return fdbSpread{}, err
	}
	eligible := len(nodes)
	label := fdbFaultDomainLabel(cp)
	domainOf := map[string]string{}
	if label != "" {
		for i := range nodes {
			domainOf[nodes[i].Name] = nodes[i].Labels[label]
		}
	}
	stacked, stackedByDomain, err := stackedFDBClasses(ctx, c, cp.Namespace, domainOf)
	if err != nil {
		return fdbSpread{}, err
	}

	needed := map[string]int64{fdbClassLog: processes + 1, fdbClassStorage: processes}
	choose := func(class string) bool {
		if live.required(class) {
			return true
		}
		return int64(eligible) >= needed[class] && !stacked[class]
	}
	spread := fdbSpread{log: choose(fdbClassLog), storage: choose(fdbClassStorage)}
	if label == "" {
		return spread, nil
	}

	domains, unlabeled := fdbDomains(nodes, label)
	enough := len(unlabeled) == 0 && int64(len(domains)) >= processes
	// A database that already has the label as its zone keeps it: going back
	// to the worker would restart every process because a domain went away.
	liveLabel, err := liveFDBFaultDomainLabel(ctx, c, cp.Namespace)
	if err != nil {
		return fdbSpread{}, err
	}
	spread.zoneByWorker = liveLabel != label && !enough
	chooseDomain := func(class string) bool {
		if spread.zoneByWorker {
			return false
		}
		if live.requiredByDomain(class) {
			return true
		}
		return enough && !stackedByDomain[class]
	}
	spread.logDomain, spread.storageDomain = chooseDomain(fdbClassLog), chooseDomain(fdbClassStorage)
	return spread, nil
}

// fdbDomains are the failure domains of the workers the database may run on,
// and the workers among them that carry no value for the label.
func fdbDomains(nodes []corev1.Node, label string) (domains map[string]bool, unlabeled []string) {
	domains = map[string]bool{}
	for i := range nodes {
		if value := nodes[i].Labels[label]; value != "" {
			domains[value] = true
		} else {
			unlabeled = append(unlabeled, nodes[i].Name)
		}
	}
	sort.Strings(unlabeled)
	return domains, unlabeled
}

// unlabeledShown is how many unlabeled workers a message names before it
// counts the rest.
const unlabeledShown = 5

// namedWorkers lists workers for a message, the first few by name.
func namedWorkers(names []string) string {
	if len(names) <= unlabeledShown {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(names[:unlabeledShown], ", "), len(names)-unlabeledShown)
}

// withFaultDomainLabel is the control plane with the database's fault domain
// read from the given label, which is how a refused label is kept out of
// everything rendered from the spec.
func withFaultDomainLabel(cp *simplyblockv1alpha2.ControlPlane, label string) *simplyblockv1alpha2.ControlPlane {
	if fdbFaultDomainLabel(cp) == label {
		return cp
	}
	out := cp.DeepCopy()
	if out.Spec.Source.Local.FoundationDB == nil {
		out.Spec.Source.Local.FoundationDB = &simplyblockv1alpha2.FoundationDBSpec{}
	}
	out.Spec.Source.Local.FoundationDB.FaultDomainLabel = label
	return out
}

// liveFDBFaultDomainLabel is the label the applied cluster reads its fault
// domain from, empty when that is the worker or when no cluster exists.
func liveFDBFaultDomainLabel(ctx context.Context, c client.Reader, namespace string) (string, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	key := client.ObjectKey{Namespace: namespace, Name: ComponentFDBCluster}
	if err := c.Get(ctx, key, obj); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return "", nil
		}
		return "", fmt.Errorf("read FoundationDBCluster %s: %w", ComponentFDBCluster, err)
	}
	label, _, _ := unstructured.NestedString(obj.Object, "spec", "faultDomain", "key")
	if label == corev1.LabelHostname {
		return "", nil
	}
	return label, nil
}

// fdbFaultDomainDecision is which label a running database's fault domain is
// read from, and what the status says of it.
type fdbFaultDomainDecision struct {
	// label is the one to render with: the spec's, or, while that is refused,
	// the one the database runs.
	label string
	// condition is FaultDomainApplied, nil when the spec names no label.
	condition *metav1.Condition
}

// conditions is the decision as the status carries it.
func (d fdbFaultDomainDecision) conditions() []metav1.Condition {
	if d.condition == nil {
		return nil
	}
	return []metav1.Condition{*d.condition}
}

// staleConditions are the condition types the decision takes off the status:
// FaultDomainApplied, once the spec names no label any more.
func (d fdbFaultDomainDecision) staleConditions() []string {
	if d.condition != nil {
		return nil
	}
	return []string{simplyblockv1alpha2.ControlPlaneConditionFaultDomainApplied}
}

// decideFDBFaultDomain is the decision for a running database. A label the
// workers do not support is not handed to the FoundationDB operator: a process
// on a worker without it would have no zone, and with fewer domains than
// coordinators the election never finishes. The database keeps the fault
// domain it runs until the workers are labeled. A label already in use is
// kept, and reported, when the fleet stops supporting it: taking it back would
// restart every process to no gain.
func decideFDBFaultDomain(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane,
) (fdbFaultDomainDecision, error) {
	want := fdbFaultDomainLabel(cp)
	if want == "" {
		return fdbFaultDomainDecision{}, nil
	}
	shortfall, err := fdbFaultDomainShortfall(ctx, c, cp)
	if err != nil {
		return fdbFaultDomainDecision{}, err
	}
	few, err := fdbTooFewDomains(ctx, c, cp)
	if err != nil {
		return fdbFaultDomainDecision{}, err
	}
	condition := &metav1.Condition{
		Type:    simplyblockv1alpha2.ControlPlaneConditionFaultDomainApplied,
		Status:  metav1.ConditionTrue,
		Reason:  simplyblockv1alpha2.ControlPlaneReasonFaultDomainLabel,
		Message: fmt.Sprintf("the database's fault domain is the workers' %s label", want),
	}
	if shortfall == "" && few == "" {
		return fdbFaultDomainDecision{label: want, condition: condition}, nil
	}
	live, err := liveFDBFaultDomainLabel(ctx, c, cp.Namespace)
	if err != nil {
		return fdbFaultDomainDecision{}, err
	}
	condition.Status = metav1.ConditionFalse
	if live == want {
		condition.Reason = simplyblockv1alpha2.ControlPlaneReasonFaultDomainUnsupported
		condition.Message = "the database's fault domain is the workers' " + want + " label, and " + shortfall + few
		return fdbFaultDomainDecision{label: want, condition: condition}, nil
	}
	if shortfall == "" {
		// Too few domains is not a refusal: the pods are spread over the
		// domains there are, and the worker stays the zone (decideFDBSpread).
		condition.Reason = simplyblockv1alpha2.ControlPlaneReasonFaultDomainTooFewDomains
		condition.Message = few + ": the database's pods are spread over those domains as far as they go, " +
			"and its fault domain stays the worker, so the loss of the domain that holds most of the " +
			"coordinators stops the control plane. With a domain per coordinator the label becomes the " +
			"fault domain, which restarts every database process, one at a time"
		return fdbFaultDomainDecision{label: want, condition: condition}, nil
	}
	condition.Reason = simplyblockv1alpha2.ControlPlaneReasonFaultDomainRefused
	condition.Message = "faultDomainLabel " + want +
		" is refused and the database keeps the fault domain it has: " + shortfall
	return fdbFaultDomainDecision{label: live, condition: condition}, nil
}

// announceFaultDomain emits a label the workers do not support, when that is
// new or its message changed, and its acceptance after that.
func (r *ControlPlaneReconciler) announceFaultDomain(
	cp *simplyblockv1alpha2.ControlPlane, decision fdbFaultDomainDecision,
) {
	if decision.condition == nil {
		return
	}
	previous := meta.FindStatusCondition(cp.Status.Conditions,
		simplyblockv1alpha2.ControlPlaneConditionFaultDomainApplied)
	switch {
	case decision.condition.Status == metav1.ConditionFalse:
		if previous == nil || previous.Message != decision.condition.Message {
			r.emit(cp, corev1.EventTypeWarning, FaultDomainLabelRefused, decision.condition.Message)
		}
	case previous != nil && previous.Status == metav1.ConditionFalse:
		r.emit(cp, corev1.EventTypeNormal, FaultDomainLabelApplied, decision.condition.Message)
	}
}

// fdbTooFewDomains says that the workers the database may run on are in fewer
// failure domains than it has coordinators, empty when they are not or when
// the control plane names no label.
func fdbTooFewDomains(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane,
) (string, error) {
	label := fdbFaultDomainLabel(cp)
	if label == "" {
		return "", nil
	}
	nodes, err := eligibleFDBWorkers(ctx, c, cp)
	if err != nil {
		return "", err
	}
	domains, _ := fdbDomains(nodes, label)
	coordinators := coordinatorCount(foundationDBSpecOf(cp))
	if int64(len(domains)) >= coordinators {
		return "", nil
	}
	return fmt.Sprintf("the workers the database may run on are in %d failure %s (%s) and %d coordinators "+
		"need one each", len(domains), plural(len(domains), "domain", "domains"), label, coordinators), nil
}

// fdbFaultDomainShortfall is why a failure-domain label cannot be used on this
// fleet at all, empty when it can or when the control plane names none: a
// worker the database may run on that does not carry it. Fewer domains than
// coordinators is not one (fdbTooFewDomains).
func fdbFaultDomainShortfall(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane,
) (string, error) {
	label := fdbFaultDomainLabel(cp)
	if label == "" {
		return "", nil
	}
	nodes, err := eligibleFDBWorkers(ctx, c, cp)
	if err != nil {
		return "", err
	}
	if _, unlabeled := fdbDomains(nodes, label); len(unlabeled) > 0 {
		return fmt.Sprintf("%d of the %d workers the database may run on carry no %s label, which is the "+
			"failure domain its processes read (%s): label them, or confine the database to labeled workers "+
			"with spec.source.local.foundationDB.nodeSelector",
			len(unlabeled), len(nodes), label, namedWorkers(unlabeled)), nil
	}
	return "", nil
}

// liveFDBSpread is the rule the applied cluster carries. A cluster not created
// yet carries none.
func liveFDBSpread(ctx context.Context, c client.Reader, namespace string) (fdbSpread, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(fdbClusterGVK)
	key := client.ObjectKey{Namespace: namespace, Name: ComponentFDBCluster}
	if err := c.Get(ctx, key, obj); err != nil {
		if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return fdbSpread{}, nil
		}
		return fdbSpread{}, fmt.Errorf("read FoundationDBCluster %s: %w", ComponentFDBCluster, err)
	}
	isRequired := func(class string) bool {
		_, found, _ := unstructured.NestedSlice(obj.Object, "spec", "processes", class,
			"podTemplate", "spec", "affinity", "podAntiAffinity",
			"requiredDuringSchedulingIgnoredDuringExecution")
		return found
	}
	byDomain := func(class string) bool {
		constraints, _, _ := unstructured.NestedSlice(obj.Object, "spec", "processes", class,
			"podTemplate", "spec", "topologySpreadConstraints")
		for _, constraint := range constraints {
			if m, ok := constraint.(map[string]any); ok &&
				m["whenUnsatisfiable"] == string(corev1.DoNotSchedule) {
				return true
			}
		}
		return false
	}
	return fdbSpread{
		log: isRequired(fdbClassLog), storage: isRequired(fdbClassStorage),
		logDomain: byDomain(fdbClassLog), storageDomain: byDomain(fdbClassStorage),
	}, nil
}

// eligibleFDBWorkers are the Nodes the database may be placed on: those its
// node selector matches whose taints it tolerates, a condition taint aside.
func eligibleFDBWorkers(
	ctx context.Context, c client.Reader, cp *simplyblockv1alpha2.ControlPlane,
) ([]corev1.Node, error) {
	var nodes corev1.NodeList
	if err := c.List(ctx, &nodes, client.MatchingLabels(foundationDBNodeSelector(cp))); err != nil {
		return nil, fmt.Errorf("list the nodes the database may run on: %w", err)
	}
	tolerations := foundationDBTolerations(cp)
	eligible := make([]corev1.Node, 0, len(nodes.Items))
	for i := range nodes.Items {
		if toleratesNode(nodes.Items[i].Spec.Taints, tolerations) {
			eligible = append(eligible, nodes.Items[i])
		}
	}
	return eligible, nil
}

// toleratesNode reports whether every taint that keeps a pod off the Node is
// tolerated.
func toleratesNode(taints []corev1.Taint, tolerations []corev1.Toleration) bool {
	for i := range taints {
		taint := &taints[i]
		if taint.Effect == corev1.TaintEffectPreferNoSchedule ||
			strings.HasPrefix(taint.Key, transientTaintPrefix) {
			continue
		}
		tolerated := false
		for j := range tolerations {
			// Lt and Gt are behind a scheduler feature gate; a toleration
			// that needs them is not counted on, which can only keep the rule
			// preferred.
			if tolerations[j].ToleratesTaint(klog.Background(), taint, false) {
				tolerated = true
				break
			}
		}
		if !tolerated {
			return false
		}
	}
	return true
}

// stackedFDBClasses are the classes two of whose placed pods share a worker.
// The FoundationDB operator recreates a storage pod in place when its template
// changes, and its volume binds it to the worker, so a required rule there
// would leave it Pending: such a class keeps the preferred rule.
//
// byDomain are the classes two of whose placed pods share a failure domain,
// given the domain of each worker; the same reasoning keeps their spread over
// domains a preference. A worker with no domain stacks nothing.
func stackedFDBClasses(
	ctx context.Context, c client.Reader, namespace string, domainOf map[string]string,
) (stacked, byDomain map[string]bool, err error) {
	var pods corev1.PodList
	if err := c.List(ctx, &pods, client.InNamespace(namespace),
		client.MatchingLabels{fdbClusterNameLabel: ComponentFDBCluster}); err != nil {
		return nil, nil, fmt.Errorf("list the database's pods: %w", err)
	}
	seen := map[string]map[string]bool{}
	seenDomain := map[string]map[string]bool{}
	stacked = map[string]bool{}
	byDomain = map[string]bool{}
	for i := range pods.Items {
		pod := &pods.Items[i]
		class, node := pod.Labels[fdbProcessClassLabel], pod.Spec.NodeName
		if class == "" || node == "" {
			continue
		}
		if seen[class] == nil {
			seen[class] = map[string]bool{}
		}
		if seen[class][node] {
			stacked[class] = true
		}
		seen[class][node] = true

		domain := domainOf[node]
		if domain == "" {
			continue
		}
		if seenDomain[class] == nil {
			seenDomain[class] = map[string]bool{}
		}
		if seenDomain[class][domain] {
			byDomain[class] = true
		}
		seenDomain[class][domain] = true
	}
	return stacked, byDomain, nil
}

// fdbDomainAffinity keeps a process off a worker that carries no value for the
// label, where it would start without a zone. The label is checked before it
// is applied; this is for the worker that joins afterwards.
func fdbDomainAffinity(label string) map[string]any {
	return map[string]any{
		"requiredDuringSchedulingIgnoredDuringExecution": map[string]any{
			"nodeSelectorTerms": []any{map[string]any{
				"matchExpressions": []any{map[string]any{
					"key": label, "operator": string(corev1.NodeSelectorOpExists),
				}},
			}},
		},
	}
}

// fdbDomainSpread is a class template's spread over the failure domains: no
// domain holds two more of the class than another. One process per domain is
// skew zero; the skew of one leaves room for the pod the FoundationDB operator
// creates before it removes the log pod that pod replaces.
func fdbDomainSpread(class, label string, required bool) []any {
	when := corev1.ScheduleAnyway
	if required {
		when = corev1.DoNotSchedule
	}
	return []any{map[string]any{
		"maxSkew":           int64(1),
		"topologyKey":       label,
		"whenUnsatisfiable": string(when),
		"labelSelector": map[string]any{
			"matchLabels": map[string]any{
				fdbClusterNameLabel:  ComponentFDBCluster,
				fdbProcessClassLabel: class,
			},
		},
	}}
}

// fdbAntiAffinity is a class template's pod anti-affinity. The preferred rule
// is the one clusters carried before the choice existed, unchanged, so a
// cluster that keeps it sees no template change.
func fdbAntiAffinity(class string, required bool) map[string]any {
	if !required {
		return map[string]any{
			"preferredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
				"weight": int64(100),
				"podAffinityTerm": map[string]any{
					"labelSelector": map[string]any{
						"matchLabels": map[string]any{fdbProcessClassLabel: class},
					},
					"topologyKey": "kubernetes.io/hostname",
				},
			}},
		}
	}
	return map[string]any{
		"requiredDuringSchedulingIgnoredDuringExecution": []any{map[string]any{
			"labelSelector": map[string]any{
				"matchLabels": map[string]any{
					fdbClusterNameLabel:  ComponentFDBCluster,
					fdbProcessClassLabel: class,
				},
			},
			"topologyKey": "kubernetes.io/hostname",
		}},
	}
}
