// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Tests for the prepare check that names the chart defaults an upgrade changes
// under a release that does not set them, against Helm release Secrets in a
// fake client.

package releases

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/release"
)

// helmRevision is one revision of the operator's Helm release as Helm stores
// it: the chart's values.yaml under chart.values, and the values the release
// was given under config.
func helmRevision(t *testing.T, number int, status string, defaults, config map[string]any) *corev1.Secret {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"name": "simplyblock-operator", "namespace": ns, "version": number, "config": config,
		"chart": map[string]any{
			"metadata": map[string]any{"name": "simplyblock-operator", "version": fmt.Sprintf("26.4.0-beta%d", 5+number)},
			"values":   defaults,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name: fmt.Sprintf("sh.helm.release.v1.simplyblock-operator.v%d", number), Namespace: ns,
			Labels: map[string]string{"owner": "helm", "status": status},
		},
		Type: release.SecretType,
		Data: map[string][]byte{"release": []byte(base64.StdEncoding.EncodeToString(buf.Bytes()))},
	}
}

// chartWith is a chart's defaults: TLS on or off, and an operator image tag.
func chartWith(tls bool, tag string) map[string]any {
	return map[string]any{
		"chartDefaultsVersion": tag,
		"tls":                  map[string]any{"enabled": tls},
		"image":                map[string]any{"operator": map[string]any{"tag": tag}},
	}
}

func severities(findings upgrade.Findings) (errors, warnings []upgrade.Finding) {
	for _, f := range findings {
		switch f.Severity {
		case upgrade.SeverityError:
			errors = append(errors, f)
		case upgrade.SeverityWarning:
			warnings = append(warnings, f)
		}
	}
	return errors, warnings
}

// The concern the check answers: `--reset-then-reuse-values` takes the target
// chart's defaults, so a default that describes the deployment, changed between
// two charts, changes the deployment of a release that never set it.
func TestADefaultTheReleaseDoesNotSetRefusesTheUpgrade(t *testing.T) {
	s := scopeWith(t,
		helmRevision(t, 1, "deployed", chartWith(false, "v1"), nil),
		helmRevision(t, 2, "pending-upgrade", chartWith(true, "v2"), nil))

	errs, _ := severities(run(t, s, defaultChanges))
	if len(errs) != 1 {
		t.Fatalf("errors = %v, want one refusal", errs)
	}
	text := errs[0].String()
	for _, want := range []string{"tls.enabled", "false", "true", "upgrade.skip"} {
		if !strings.Contains(text, want) {
			t.Errorf("the refusal does not name %q:\n%s", want, text)
		}
	}
}

// A value the release sets is the release's, whatever either chart defaults it
// to. The pending revision's values are the ones the upgrade applies, so a
// value set only in the `helm upgrade` command counts.
func TestADefaultTheReleaseSetsIsLeftToTheRelease(t *testing.T) {
	keep := map[string]any{"tls": map[string]any{"enabled": false}}
	s := scopeWith(t,
		helmRevision(t, 1, "deployed", chartWith(false, "v1"), nil),
		helmRevision(t, 2, "pending-upgrade", chartWith(true, "v2"), keep))

	if errs, _ := severities(run(t, s, defaultChanges)); len(errs) != 0 {
		t.Errorf("errors = %v, want none for a value the upgrade sets", errs)
	}
}

// Image defaults are meant to follow the release. A moved one is reported, so a
// mirrored or air-gapped registry is updated, and does not refuse.
func TestAnImageDefaultIsReportedAndDoesNotRefuse(t *testing.T) {
	s := scopeWith(t,
		helmRevision(t, 1, "deployed", chartWith(true, "v1"), nil),
		helmRevision(t, 2, "pending-upgrade", chartWith(true, "v2"), nil))

	errs, warnings := severities(run(t, s, defaultChanges))
	if len(errs) != 0 {
		t.Errorf("errors = %v, want none for an image tag", errs)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0].String(), "image.operator.tag") {
		t.Errorf("warnings = %v, want one naming image.operator.tag", warnings)
	}
	for _, f := range append(errs, warnings...) {
		if strings.Contains(f.String(), "chartDefaultsVersion") {
			t.Errorf("a finding names chartDefaultsVersion, which every release changes:\n%s", f)
		}
	}
}

// Run by hand before `helm upgrade`, the prepare stage has no pending revision,
// and compares against the defaults of the chart this binary was built with.
func TestWithoutAPendingRevisionTheEmbeddedDefaultsAreTheTarget(t *testing.T) {
	target, err := release.TargetDefaults()
	if err != nil {
		t.Fatal(err)
	}
	deployed := map[string]any{}
	for k, v := range target {
		deployed[k] = v
	}
	tls, _ := target["tls"].(map[string]any)
	enabled, _ := tls["enabled"].(bool)
	deployed["tls"] = map[string]any{"enabled": !enabled}

	s := scopeWith(t, helmRevision(t, 1, "deployed", deployed, nil))
	errs, _ := severities(run(t, s, defaultChanges))
	if len(errs) != 1 || !strings.Contains(errs[0].String(), "tls.enabled") {
		t.Errorf("errors = %v, want one naming tls.enabled", errs)
	}
}

func TestWithoutAHelmReleaseThereIsNothingToCompare(t *testing.T) {
	if findings := run(t, scopeWith(t), defaultChanges); len(findings) != 0 {
		t.Errorf("findings = %v, want none without a Helm release", findings)
	}
}
