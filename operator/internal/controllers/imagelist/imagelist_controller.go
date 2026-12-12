// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// ImageListReconciler writes and guards simplyblock-images
// (design-image-list.md §8.1–§8.4, §9): defaults.yaml, the release's defaults
// on this cluster, and resolved.yaml, every image in use with its source. At
// its first reconcile it compares the defaults the previous operator recorded
// with its own and reports the entries the release moved, and moves the image
// environment variables of a pre-Phase 3 installation into
// simplyblock-image-overrides. It reports every override it ignores, and
// exports the image metrics.
//
// It lives in its own package because it owns one object and no workload: the
// controllers that deploy images learn of an override through the resolver.

package imagelist

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
	"github.com/simplyblock/simplyblock-operator/internal/images"
)

// The event reasons of design §12 this reconciler emits.
const (
	ReasonOverrideIgnored    = "ImageOverrideIgnored"
	ReasonOverrideUnused     = "ImageOverrideUnused"
	ReasonOverrideUnpinned   = "ImageOverrideUnpinned"
	ReasonListUnsealed       = "ImageListUnsealed"
	ReasonResolutionRestored = "ImageResolutionRestored"
	ReasonDefaultChanged     = "ImageDefaultChanged"
	ReasonMirrorIgnored      = "ImageMirrorIgnored"
	ReasonChangePending      = "ImageChangePending"
)

// RequeueAfter is the served-API cache window, after which a group version an
// entry depends on may have appeared or gone (§9.2).
const RequeueAfter = 2 * time.Minute

// managedByLabel marks simplyblock-images as the operator's.
const managedByLabel = "app.kubernetes.io/managed-by"

// Reconciler is ImageListReconciler. It reconciles one object, the
// simplyblock-images ConfigMap of Namespace, at a concurrency of one.
type Reconciler struct {
	client.Client
	Images    *images.Resolver
	Namespace string
	Recorder  events.EventRecorder

	// started is set after the first reconcile, which compares the previous
	// release's defaults and migrates the environment variables.
	started bool
	// startupReported is set once the startup warnings are emitted, so a
	// first pass that fails after them does not emit them twice.
	startupReported bool
	// written is what this process last wrote to each key, so an edit by
	// anyone else is told apart from a change of the inputs.
	written map[string]string
	// reported are the override reports already emitted, so each is
	// reported once while it lasts.
	reported map[string]bool
	// pending are the entries pending at the last pass, so one becoming
	// pending is reported once.
	pending map[pendingKey]bool
}

// defaultsRecord is the content of defaults.yaml.
type defaultsRecord struct {
	Release     string                            `json:"release,omitempty"`
	Environment string                            `json:"environment,omitempty"`
	Channel     string                            `json:"channel,omitempty"`
	Images      map[images.Name]images.Resolution `json:"images"`
}

// resolvedRecord is the content of resolved.yaml.
type resolvedRecord struct {
	Release  string                                       `json:"release,omitempty"`
	Images   map[images.Name]images.Resolution            `json:"images"`
	Clusters map[string]map[images.Name]images.Resolution `json:"clusters,omitempty"`
	Objects  map[string]map[images.Name]images.Resolution `json:"objects,omitempty"`
}

// Reconcile writes both records, creating simplyblock-images where it does
// not exist, and reports what changed.
func (r *Reconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	if r.written == nil {
		r.written, r.reported = map[string]string{}, map[string]bool{}
	}
	first := !r.started

	cm, err := r.imagesConfigMap(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	// The variables move into the ConfigMap at the first start of Phase 3
	// alone, which no defaults.yaml yet records (§8.2).
	if first && (cm == nil || cm.Data[images.DefaultsKey] == "") {
		if err := r.migrateEnvironment(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}

	defaults, err := r.Images.Defaults(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	env := r.Images.Environment()
	defaultsDoc := defaultsRecord{
		Release: r.Images.Release(), Environment: string(env.Distribution), Channel: string(env.Channel),
		Images: defaults,
	}
	all, err := r.Images.All(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	observedClusters, err := r.observe(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	pending := markPending(&all, observedClusters)
	controlPlanes, err := r.observeControlPlanes(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	pending = append(pending, markControlPlanePending(&all, controlPlanes)...)
	resolvedDoc := resolvedRecord{
		Release: r.Images.Release(), Images: all.Images, Clusters: all.Clusters, Objects: all.Objects,
	}

	// The issues as this pass resolved, read before defaults.yaml is written,
	// after which the environment variables are no longer read.
	issues := r.Images.OverrideIssues(ctx)

	var changes []string
	if first && cm != nil {
		changes = compare(cm.Data[images.DefaultsKey], defaultsDoc, all)
	}

	cm, err = r.write(ctx, cm, defaultsDoc, resolvedDoc)
	if err != nil {
		return ctrl.Result{}, err
	}
	for _, message := range changes {
		r.event(cm, corev1.EventTypeNormal, ReasonDefaultChanged, "%s", message)
	}
	if !r.startupReported {
		r.startupEvents(cm)
		r.startupReported = true
	}
	if err := r.reportOverrides(ctx, cm, all, issues); err != nil {
		return ctrl.Result{}, err
	}
	r.reportPending(cm, all, pending)
	recordMetrics(all)

	if first {
		logf.FromContext(ctx).Info("recorded the images in use",
			"release", r.Images.Release(), "sealed", r.Images.Sealed())
	}
	r.started = true
	return ctrl.Result{RequeueAfter: RequeueAfter}, nil
}

// imagesConfigMap reads simplyblock-images, nil where it does not exist.
func (r *Reconciler) imagesConfigMap(ctx context.Context) (*corev1.ConfigMap, error) {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: images.ImagesConfigMap}, cm)
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read ConfigMap %s: %w", images.ImagesConfigMap, err)
	}
	return cm, nil
}

// write writes both records into simplyblock-images, creating it where it
// does not exist, and keeps every other key, the deployment documents' keys,
// as it is. It writes only what differs, so a restart on the same release
// writes nothing, and reports a record someone else edited as restored.
func (r *Reconciler) write(
	ctx context.Context, cm *corev1.ConfigMap, defaultsDoc defaultsRecord, resolvedDoc resolvedRecord,
) (*corev1.ConfigMap, error) {
	desired := map[string]string{}
	for key, doc := range map[string]any{images.DefaultsKey: defaultsDoc, images.ResolvedKey: resolvedDoc} {
		raw, err := yaml.Marshal(doc)
		if err != nil {
			return nil, err
		}
		desired[key] = string(raw)
	}

	if cm == nil {
		cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Namespace: r.Namespace, Name: images.ImagesConfigMap,
			Labels: map[string]string{managedByLabel: "simplyblock-operator"},
		}, Data: desired}
		if err := r.Create(ctx, cm); err != nil {
			return nil, fmt.Errorf("create ConfigMap %s: %w", images.ImagesConfigMap, err)
		}
		maps.Copy(r.written, desired)
		return cm, nil
	}

	// written records only what this process wrote: a pass that writes
	// nothing, as on a stale cache, leaves it as it is, so the next pass does
	// not read its own earlier write as someone else's edit.

	var restored []string
	changed := cm.Labels[managedByLabel] != "simplyblock-operator"
	for _, key := range slices.Sorted(maps.Keys(desired)) {
		stored, ok := cm.Data[key]
		if ok && stored == desired[key] {
			continue
		}
		if last, wrote := r.written[key]; wrote && stored != last {
			restored = append(restored, key)
		}
		changed = true
	}
	if changed {
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels[managedByLabel] = "simplyblock-operator"
		if cm.Data == nil {
			cm.Data = map[string]string{}
		}
		maps.Copy(cm.Data, desired)
		if err := r.Update(ctx, cm); err != nil {
			return nil, fmt.Errorf("update ConfigMap %s: %w", images.ImagesConfigMap, err)
		}
		maps.Copy(r.written, desired)
	}
	if len(restored) > 0 {
		r.event(cm, corev1.EventTypeNormal, ReasonResolutionRestored,
			"%s was edited and has been rewritten from the image list", strings.Join(restored, " and "))
	}
	return cm, nil
}

// migrateEnvironment creates simplyblock-image-overrides with the images the
// environment variables of §10 set, where one is set and the ConfigMap does
// not exist, so an installation upgraded into Phase 3 keeps them (§8.2).
func (r *Reconciler) migrateEnvironment(ctx context.Context) error {
	env := r.Images.EnvironmentOverrides()
	if len(env) == 0 {
		return nil
	}
	key := client.ObjectKey{Namespace: r.Namespace, Name: images.OverridesConfigMap}
	err := r.Get(ctx, key, &corev1.ConfigMap{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("read ConfigMap %s: %w", images.OverridesConfigMap, err)
	}
	raw, err := yaml.Marshal(map[string]map[images.Name]string{"images": env})
	if err != nil {
		return err
	}
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: r.Namespace, Name: images.OverridesConfigMap},
		Data:       map[string]string{images.OverridesKey: string(raw)},
	}
	if err := r.Create(ctx, cm); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create ConfigMap %s: %w", images.OverridesConfigMap, err)
	}
	logf.FromContext(ctx).Info("moved the image environment variables into the overrides ConfigMap",
		"configMap", images.OverridesConfigMap, "entries", slices.Sorted(maps.Keys(env)))
	return nil
}

// compare reports the entries whose default the release moved since the
// release that wrote previous, one message per entry, saying for each what
// decides the image now (§8.3).
func compare(previous string, current defaultsRecord, all images.Resolutions) []string {
	if previous == "" {
		return nil
	}
	var old defaultsRecord
	if err := yaml.Unmarshal([]byte(previous), &old); err != nil || old.Release == current.Release {
		return nil
	}
	var out []string
	for _, change := range images.CompareDefaults(old.Images, current.Images) {
		if change.Kind == images.ChangeRemoved {
			out = append(out, fmt.Sprintf("the default of %s %s since %s: the release no longer deploys it",
				change.Name, describeChange(change), displayRelease(old.Release)))
			continue
		}
		cases := map[string][]string{}
		add := func(res images.Resolution, where string) {
			cases[outcome(res)] = append(cases[outcome(res)], where)
		}
		add(all.Images[change.Name], "the installation")
		for _, cluster := range slices.Sorted(maps.Keys(all.Clusters)) {
			if res, ok := all.Clusters[cluster][change.Name]; ok {
				add(res, "StorageCluster "+cluster)
			}
		}
		var parts []string
		for _, what := range slices.Sorted(maps.Keys(cases)) {
			parts = append(parts, what+" for "+strings.Join(cases[what], ", "))
		}
		out = append(out, fmt.Sprintf("the default of %s %s since %s: %s",
			change.Name, describeChange(change), displayRelease(old.Release), strings.Join(parts, "; ")))
	}
	return out
}

func displayRelease(release string) string {
	if release == "" {
		return "the previous development build"
	}
	return release
}

// describeChange names the old and the new default.
func describeChange(c images.DefaultChange) string {
	switch c.Kind {
	case images.ChangeAdded:
		return "was added as " + imageOf(c.New)
	case images.ChangeRemoved:
		return "was removed, from " + imageOf(c.Old)
	}
	return "moved from " + imageOf(c.Old) + " to " + imageOf(c.New)
}

func imageOf(res images.Resolution) string {
	if res.Rejected {
		return "a rejection"
	}
	return res.Image
}

// outcome says what a moved default does where res is what decides now.
func outcome(res images.Resolution) string {
	switch {
	case res.Rejected:
		return "the component is not deployed"
	case res.From == images.SourceOverride || res.From == images.SourceClusterOverride || res.From == images.SourceSpec:
		return "an override keeps " + res.Image
	case res.From == images.SourceControlPlane:
		return "the control plane's image keeps " + res.Image
	case res.Rollout == images.RolloutUpgrade:
		return "it waits for the upgrade operation"
	}
	return "its workloads roll"
}

// startupEvents reports, once per process, a release running the base file
// and a mirror registry the channel ignores (§11).
func (r *Reconciler) startupEvents(cm *corev1.ConfigMap) {
	if r.Images.UnsealedRelease() {
		r.event(cm, corev1.EventTypeWarning, ReasonListUnsealed,
			"this release reads the base image list instead of the sealed one, so images named by tag are pulled by tag")
	}
	if r.Images.MirrorIgnored() {
		r.event(cm, corev1.EventTypeWarning, ReasonMirrorIgnored,
			"SB_IMAGE_MIRROR_REGISTRY is ignored: channel %s leaves mirroring to the nodes", r.Images.Channel())
	}
}

// overrideReport is one report about an override, on the ConfigMap that holds
// it.
type overrideReport struct {
	configMap, reason, message string
}

// reportOverrides reports each ignored or warned override once while it
// lasts, on the ConfigMap that holds it, and sets the ignored count (§8.4).
func (r *Reconciler) reportOverrides(
	ctx context.Context, cm *corev1.ConfigMap, all images.Resolutions, issues []images.OverrideIssue,
) error {
	var reports []overrideReport
	ignored := 0
	for _, issue := range issues {
		reason := ReasonOverrideIgnored
		if issue.Applied() {
			reason = ReasonOverrideUnpinned
		} else {
			ignored++
		}
		reports = append(reports, overrideReport{issue.ConfigMap, reason, issue.String()})
	}

	overridden, err := r.Images.Overridden(ctx)
	if err != nil {
		return err
	}
	for _, name := range overridden.Installation {
		if all.Images[name].Rejected {
			ignored++
			reports = append(reports, overrideReport{images.OverridesConfigMap, ReasonOverrideIgnored,
				fmt.Sprintf("the override of %s names an entry the image list rejects on this cluster", name)})
		}
	}
	clusters, err := r.storageClusters(ctx)
	if err != nil {
		return err
	}
	for _, key := range overridden.ClusterKeys {
		for _, name := range key.Entries {
			if all.Images[name].Rejected {
				ignored++
				reports = append(reports, overrideReport{key.ConfigMap, ReasonOverrideIgnored,
					fmt.Sprintf("the override of %s in %s names an entry the image list rejects on this cluster",
						name, key.Key)})
			}
		}
		if !clusters[key.Cluster] {
			reports = append(reports, overrideReport{key.ConfigMap, ReasonOverrideUnused,
				fmt.Sprintf("%s names StorageCluster %s, which does not exist; it applies once that cluster does",
					key.Key, key.Cluster)})
		}
	}
	overridesIgnored.Set(float64(ignored))

	current := map[string]bool{}
	for _, rep := range reports {
		id := rep.reason + "\x00" + rep.message
		current[id] = true
		if !r.reported[id] {
			r.event(r.regarding(ctx, rep.configMap, cm), corev1.EventTypeWarning, rep.reason, "%s", rep.message)
		}
	}
	r.reported = current
	return nil
}

// reportPending reports each entry that became pending since the last pass:
// its image changed and waits for the upgrade operation (§8.5).
func (r *Reconciler) reportPending(cm *corev1.ConfigMap, all images.Resolutions, pending []pendingKey) {
	current := map[pendingKey]bool{}
	for _, key := range pending {
		current[key] = true
		if r.pending[key] {
			continue
		}
		res, where := all.Images[key.name], "the installation"
		switch {
		case key.cluster != "":
			res, where = all.Clusters[key.cluster][key.name], "StorageCluster "+key.cluster
		case key.object != "":
			res, where = all.Objects[key.object][key.name], key.object
		}
		r.event(cm, corev1.EventTypeNormal, ReasonChangePending,
			"%s for %s is %s, which waits for the upgrade operation: nothing restarts before it", key.name, where, res.Image)
	}
	r.pending = current
}

// regarding is the ConfigMap an event about an override lands on: the one
// holding the override, where it exists, and simplyblock-images otherwise.
func (r *Reconciler) regarding(ctx context.Context, name string, imagesCM *corev1.ConfigMap) runtime.Object {
	if name == images.ImagesConfigMap || name == "" {
		return imagesCM
	}
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: name}, cm); err != nil {
		return imagesCM
	}
	return cm
}

// storageClusters lists the StorageClusters that exist, by key.
func (r *Reconciler) storageClusters(ctx context.Context) (map[client.ObjectKey]bool, error) {
	var list simplyblockv1alpha2.StorageClusterList
	if err := r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list StorageClusters: %w", err)
	}
	out := map[client.ObjectKey]bool{}
	for i := range list.Items {
		out[client.ObjectKeyFromObject(&list.Items[i])] = true
	}
	return out, nil
}

func (r *Reconciler) event(regarding runtime.Object, eventType, reason, note string, args ...any) {
	if r.Recorder != nil && regarding != nil {
		r.Recorder.Eventf(regarding, nil, eventType, reason, reason, note, args...)
	}
}
