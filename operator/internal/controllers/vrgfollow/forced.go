package vrgfollow

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

const (
	// EventSyncForcedPromote is emitted on this site's stretched StorageCluster
	// when the backend took a forced promote of a volume, the site that served
	// it not being online. Its PersistentVolume is the related object.
	EventSyncForcedPromote = "SyncForcedPromote"
	// EventSyncForcedPromoteFailed is emitted there when the backend turned a
	// forced promote down or could not be asked.
	EventSyncForcedPromoteFailed = "SyncForcedPromoteFailed"

	// actionPromote is the operation both events report.
	actionPromote = "Promote"

	// forcedLookupTimeout bounds the reads behind one announcement, which runs
	// on the switchover server's request path.
	forcedLookupTimeout = 10 * time.Second
)

// ForcedPromotions announces the switchover server's forced promotes, as its
// OnForced and OnForcedFailed hooks.
type ForcedPromotions struct {
	Client    client.Reader
	Recorder  events.EventRecorder
	Namespace string
}

// Promoted announces a forced promote the backend took.
func (f *ForcedPromotions) Promoted(volume, from, to string) {
	f.announce(corev1.EventTypeWarning, EventSyncForcedPromote, volume,
		func(subject string) string {
			return fmt.Sprintf("%s was promoted on site %s by force: site %s, which served it, is not online",
				subject, to, from)
		})
}

// Failed announces a forced promote the backend turned down.
func (f *ForcedPromotions) Failed(volume, from, to string, err error) {
	f.announce(corev1.EventTypeWarning, EventSyncForcedPromoteFailed, volume,
		func(subject string) string {
			return fmt.Sprintf("%s could not be promoted on site %s by force after site %s went offline: %v",
				subject, to, from, err)
		})
}

// announce records the event on this site's stretched StorageCluster, with the
// volume's PersistentVolume as the related object when one carries it.
func (f *ForcedPromotions) announce(eventType, reason, volume string, message func(subject string) string) {
	ctx, cancel := context.WithTimeout(context.Background(), forcedLookupTimeout)
	defer cancel()
	log := logf.FromContext(ctx).WithValues("volume", volume, "reason", reason)

	cluster, err := f.stretchedCluster(ctx)
	if err != nil {
		log.Error(err, "the forced promote could not be announced")
		return
	}
	if cluster == nil {
		log.Info("no stretched StorageCluster in the namespace; the forced promote is not announced",
			"namespace", f.Namespace)
		return
	}

	subject := "volume " + volume
	var related runtime.Object
	if pv := f.persistentVolume(ctx, volume); pv != nil {
		related = pv
		subject = fmt.Sprintf("volume %s (PV %s", volume, pv.Name)
		if ref := pv.Spec.ClaimRef; ref != nil {
			subject += fmt.Sprintf(", PVC %s/%s", ref.Namespace, ref.Name)
		}
		subject += ")"
	}
	f.Recorder.Eventf(cluster, related, eventType, reason, actionPromote, "%s", message(subject))
}

// stretchedCluster is the StorageCluster that is this site of a stretched
// cluster, or nil when the namespace has none.
func (f *ForcedPromotions) stretchedCluster(ctx context.Context) (*simplyblockv1alpha2.StorageCluster, error) {
	var clusters simplyblockv1alpha2.StorageClusterList
	if err := f.Client.List(ctx, &clusters, client.InNamespace(f.Namespace)); err != nil {
		return nil, fmt.Errorf("list StorageClusters in %s: %w", f.Namespace, err)
	}
	for i := range clusters.Items {
		if s := clusters.Items[i].Spec.Stretched; s != nil && s.Site != "" {
			return &clusters.Items[i], nil
		}
	}
	return nil, nil
}

// persistentVolume is the simplyblock PersistentVolume carrying the volume
// handle, or nil when none does or they cannot be read: the event goes out
// either way, naming the handle.
func (f *ForcedPromotions) persistentVolume(ctx context.Context, volume string) *corev1.PersistentVolume {
	var pvs corev1.PersistentVolumeList
	if err := f.Client.List(ctx, &pvs); err != nil {
		return nil
	}
	for i := range pvs.Items {
		if csi := pvs.Items[i].Spec.CSI; csi != nil && csi.Driver == csiDriver && csi.VolumeHandle == volume {
			return &pvs.Items[i]
		}
	}
	return nil
}
