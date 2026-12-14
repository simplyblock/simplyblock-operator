// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The prepare check that names the chart defaults an upgrade changes under a
// release that does not set them (design-release-upgrade.md §7.4). It lives
// beside the other generic checks because every release upgrade can change a
// default, and the comparison itself is the release package's.
//
// `helm upgrade --reset-then-reuse-values` takes the target chart's defaults
// and lays the release's values over them. A default the release left to the
// chart therefore changes with the chart. That is what an image should do, and
// what a default describing the deployment, such as whether TLS is on, should
// not do without someone deciding it. The first is reported, the second
// refuses the upgrade until the value is set or the check is skipped.

package releases

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/simplyblock/simplyblock-operator/internal/upgrade"
	"github.com/simplyblock/simplyblock-operator/internal/upgrade/release"
)

// IDDefaultChanges is the check's identity, which a report names and --skip
// and the chart's upgrade.skip take.
const IDDefaultChanges upgrade.ID = "release-default-changes"

// uncompared are the defaults the check passes over: the chart stamps
// chartDefaultsVersion with every release.
var uncompared = map[string]bool{
	"chartDefaultsVersion": true,
}

// releaseVersions are defaults that follow the release without an image in
// their path: the MongoDB agent's version is its image's, which the subchart
// spells apart from the image.
var releaseVersions = map[string]bool{
	"mongodb-kubernetes.community.agent.version": true,
}

// defaultChanges compares the deployed chart's defaults with the target's,
// leaving out what the release sets. The target and the values are the
// pending revision's while `helm upgrade` runs the pre-upgrade hook. Run before
// `helm upgrade`, the target is the chart this binary was built with, and the
// values are the deployed revision's.
func defaultChanges(ctx context.Context, s *upgrade.Scope) (upgrade.Findings, error) {
	deployed, found, err := release.Deployed(ctx, s.Client, s.Namespace)
	if err != nil || !found {
		return nil, err
	}
	pending, underway, err := release.Pending(ctx, s.Client, s.Namespace, deployed.Name)
	if err != nil {
		return nil, err
	}
	var target, set map[string]any
	if underway {
		target, set = pending.Defaults, pending.Values
	} else {
		if target, err = release.TargetDefaults(); err != nil {
			return nil, err
		}
		set = deployed.Values
	}

	var images, state []string
	for _, change := range release.DefaultChanges(deployed.Defaults, target, set) {
		if uncompared[change.Path] {
			continue
		}
		line := fmt.Sprintf("%s: %s -> %s", change.Path, rendered(change.From), rendered(change.To))
		if followsTheRelease(change.Path) {
			images = append(images, line)
		} else {
			state = append(state, line)
		}
	}

	var findings upgrade.Findings
	if len(state) > 0 {
		findings = append(findings, upgrade.Finding{
			Rule:     IDDefaultChanges,
			Severity: upgrade.SeverityError,
			Summary:  "the target chart changes defaults the release does not set, which would change the deployment",
			Detail:   strings.Join(state, "\n"),
			Remediation: "set each value in the upgrade, to the deployed default to keep it or to the target's to take it " +
				"(helm upgrade --set <path>=<value>), and run the upgrade again\n" +
				"or, to take every new default, skip the check: --set upgrade.skip={" + string(IDDefaultChanges) +
				"} with Helm, --skip " + string(IDDefaultChanges) + " with simplyblock-upgrade",
		})
	}
	if len(images) > 0 {
		findings = append(findings, upgrade.Finding{
			Rule:     IDDefaultChanges,
			Severity: upgrade.SeverityWarning,
			Summary:  "the target chart moves image defaults the release does not set",
			Detail:   strings.Join(images, "\n"),
			Remediation: "where the cluster pulls through a mirror or a private registry, make the new images " +
				"available there before the upgrade, or set the image values",
		})
	}
	return findings, nil
}

// followsTheRelease is a default meant to move with the release: an image, its
// registry, repository, tag, or digest.
func followsTheRelease(path string) bool {
	if releaseVersions[path] {
		return true
	}
	segments := strings.Split(path, ".")
	switch segments[len(segments)-1] {
	case "tag", "repository", "repo", "digest", "imageType":
		return true
	}
	for _, segment := range segments {
		lower := strings.ToLower(segment)
		if lower == "registry" || strings.HasSuffix(lower, "image") || strings.HasSuffix(lower, "images") {
			return true
		}
	}
	return false
}

// rendered is a value as a values file spells it.
func rendered(value any) string {
	out, err := json.Marshal(value)
	if err != nil {
		return fmt.Sprint(value)
	}
	return string(out)
}
