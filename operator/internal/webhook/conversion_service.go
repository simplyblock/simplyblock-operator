// Correction of the conversion webhook's service reference on the converted CRDs.
//
// The CRD manifests ship a service reference naming the namespace of the default
// install, because a CRD is cluster-scoped and lands in the chart's `crds/`
// directory, which Helm does not template. An install into any other namespace
// therefore ships a reference to a service that is not there.
//
// That is not a degradation. The API server cannot reach a conversion webhook it
// cannot resolve, so every read of the kind fails until the reference is right,
// and the operator is the only party that knows which namespace it is in.
//
// The CA bundle goes with it, because it is lost the same way. Whatever
// re-applies a converted CRD writes the shipped stanza back, and the shipped
// stanza carries no bundle. The bootstrap injects one before the manager starts
// and nothing in the conversion webhook's process injects one afterward, so a
// correction of the namespace alone leaves the API server pointed at the right
// service and refusing its certificate until the pod restarts.

package webhook

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/simplyblock/simplyblock-operator/internal/utils"
)

// conversionServiceInterval is how often the correction is re-applied.
const conversionServiceInterval = 30 * time.Second

// conversionServiceReconciler points every converted CRD's conversion webhook at
// the namespace this operator is running in.
type conversionServiceReconciler struct {
	client    client.Client
	apiReader client.Reader
	namespace string
	// interval is how often the correction is re-applied. Zero means
	// conversionServiceInterval.
	interval time.Duration
}

// NeedLeaderElection reports that only the leader corrects the CRDs. They are
// cluster-scoped and shared, so several replicas writing the same field would
// contend for nothing.
func (r *conversionServiceReconciler) NeedLeaderElection() bool { return true }

// Start re-applies the correction until the manager shuts down.
//
// One pass is not enough, for two reasons that pull the same way. The operator
// and its CRDs are applied by separate steps and in either order, so a CRD may
// not exist yet when the operator starts; and re-applying the CRDs, as an
// upgrade does, puts the shipped namespace back over a correction already made.
// In both cases a one-shot pass leaves the conversion webhook pointing at a
// service that is not there, which does not degrade the kind — it makes every
// read of it fail, for as long as the operator keeps running.
//
// The pass is cheap when there is nothing to do: an uncached read per converted
// CRD, and a write only when the namespace actually differs.
func (r *conversionServiceReconciler) Start(ctx context.Context) error {
	interval := r.interval
	if interval == 0 {
		interval = conversionServiceInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if err := r.reconcileOnce(ctx); err != nil {
			// A failure here is not fatal to the manager: the next tick retries,
			// and returning would stop the correction for the process's lifetime.
			logf.FromContext(ctx).WithName("conversion-service").
				Error(err, "correcting the conversion service reference, will retry")
		}

		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// reconcileOnce points every converted CRD's conversion webhook at this
// operator's namespace and at the CA its serving certificate was issued by.
func (r *conversionServiceReconciler) reconcileOnce(ctx context.Context) error {
	ca, err := r.servingCA(ctx)
	if err != nil {
		return err
	}
	return injectConversionTrust(ctx, r.client, r.apiReader, ca, r.namespace)
}

// servingCA reads the CA to trust from the conversion webhook's serving Secret,
// the same way the bootstrap reads it: cert-manager publishes the issuing CA in
// ca.crt, and a self-signed issuer may omit it, in which case the leaf is its
// own trust root.
//
// A Secret that is absent or empty yields no CA and no error. The bundle is then
// left as it is and the namespace is still corrected, which is the most this
// pass can do, and the next one reads the Secret again.
func (r *conversionServiceReconciler) servingCA(ctx context.Context) ([]byte, error) {
	var secret corev1.Secret
	key := types.NamespacedName{Namespace: r.namespace, Name: utils.ConversionWebhookServerCertSecret}
	if err := r.apiReader.Get(ctx, key, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get the conversion webhook's serving secret: %w", err)
	}
	if ca := secret.Data[caCrtKey]; len(ca) > 0 {
		return ca, nil
	}
	if crt := secret.Data[tlsCertFileName]; len(crt) > 0 {
		return crt, nil
	}
	return nil, nil
}

// SetupConversionServiceReference adds the correction to the manager. It runs
// under both TLS providers, because the namespace in the shipped manifest is
// wrong for the same reason under either.
func SetupConversionServiceReference(mgr ctrl.Manager, namespace string) error {
	return mgr.Add(&conversionServiceReconciler{
		client:    mgr.GetClient(),
		apiReader: mgr.GetAPIReader(),
		namespace: namespace,
	})
}
