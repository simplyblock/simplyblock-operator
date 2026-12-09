// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the release an upgrade starts from, read from the Helm release's
// history rather than from its deployed revision, which the upgrade itself
// moves to the target before the rollout runs.

package release

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// revision encodes one revision of the operator's Helm release, installed from
// a chart version and in a Helm status.
func revision(t *testing.T, number int, chart, status string) *corev1.Secret {
	t.Helper()
	return revisionWith(t, number, chart, status, nil, nil)
}

// revisionWith is a revision whose chart carries defaults and whose release set
// config, as Helm stores them: the chart's values.yaml under chart.values, and
// the values the release was given under config.
func revisionWith(t *testing.T, number int, chart, status string, defaults, config map[string]any) *corev1.Secret {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"name": "simplyblock-operator", "namespace": "simplyblock", "version": number,
		"manifest": manifest,
		"config":   config,
		"chart": map[string]any{
			"metadata": map[string]any{"name": "simplyblock-operator", "version": chart},
			"values":   defaults,
		},
	})
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("compressing: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("closing: %v", err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("sh.helm.release.v1.simplyblock-operator.v%d", number),
			Namespace: "simplyblock",
			Labels:    map[string]string{labelOwner: ownerHelm, labelStatus: status},
		},
		Type: SecretType,
		Data: map[string][]byte{"release": []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))},
	}
}

// The release the tests upgrade from, and the one they upgrade to.
const (
	beta6 = "26.4.0-beta6.2"
	beta7 = "26.4.0-beta7"
)

// sourceOf is the source of an upgrade to beta7 over the given revisions.
func sourceOf(t *testing.T, objects ...client.Object) (string, bool) {
	t.Helper()
	source, found, err := Source(t.Context(), clusterWith(t, objects...), "simplyblock", beta7)
	if err != nil {
		t.Fatalf("Source: %v", err)
	}
	return source, found
}

// Regression: a rollout Job pod that is retried after `helm upgrade` finished
// read the deployed revision, which was the target already, reported that
// there was nothing to do, and completed with nothing upgraded.
func TestSourceIsTheReleaseBeforeTheTargetOnceHelmHasUpgraded(t *testing.T) {
	source, found := sourceOf(t,
		revision(t, 1, beta6, "superseded"),
		revision(t, 2, beta7, "deployed"))
	if !found || source != beta6 {
		t.Errorf("source = %q (found %v), want 26.4.0-beta6.2, the release Helm upgraded from", source, found)
	}
}

// The pre-upgrade hook runs while the target's revision is still pending.
func TestSourceIsTheDeployedReleaseWhileTheUpgradeIsPending(t *testing.T) {
	source, found := sourceOf(t,
		revision(t, 1, beta6, "deployed"),
		revision(t, 2, beta7, "pending-upgrade"))
	if !found || source != beta6 {
		t.Errorf("source = %q (found %v), want 26.4.0-beta6.2", source, found)
	}
}

// Further upgrades within the target, such as one that only changes values,
// do not move the source.
func TestSourceSkipsEveryRevisionOfTheTarget(t *testing.T) {
	source, _ := sourceOf(t,
		revision(t, 3, beta6, "superseded"),
		revision(t, 4, beta7, "superseded"),
		revision(t, 5, beta7, "superseded"),
		revision(t, 6, beta7, "deployed"))
	if source != beta6 {
		t.Errorf("source = %q, want 26.4.0-beta6.2", source)
	}
}

// A revision that never ran, a failed upgrade to another release, is not
// where the deployment comes from.
func TestSourceIgnoresAFailedRevision(t *testing.T) {
	source, _ := sourceOf(t,
		revision(t, 1, beta6, "superseded"),
		revision(t, 2, "26.4.0-beta8", "failed"),
		revision(t, 3, beta7, "deployed"))
	if source != beta6 {
		t.Errorf("source = %q, want 26.4.0-beta6.2", source)
	}
}

// A release whose kept history is all at the target runs the target.
func TestSourceIsTheTargetWhenEveryRevisionIsAtTheTarget(t *testing.T) {
	source, found := sourceOf(t,
		revision(t, 7, beta7, "superseded"),
		revision(t, 8, beta7, "deployed"))
	if !found || source != beta7 {
		t.Errorf("source = %q (found %v), want the target, so that there is nothing to do", source, found)
	}
}

func TestSourceWithoutAReleaseIsNotFound(t *testing.T) {
	if _, found := sourceOf(t); found {
		t.Error("found a source without a Helm release")
	}
}
