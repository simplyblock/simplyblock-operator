// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the consolidated event view (kubectl simplyblock events,
// helm-charts/scripts/kubectl-simplyblock-events) reads off the events.
//
// The view is a script outside this module, so what it relies on is held
// here: the level the bridge keeps on its events, the names it tells the
// bridge's events by, and the reasons it pairs a failure with its end by.

package eventbridge

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/simplyblock/simplyblock-operator/internal/cpinformer/subscriptions"
)

// A Kubernetes event is Normal or Warning. The control plane's entry is Info,
// Warning, Error or Critical, and the view filters by that.
func TestAnEventKeepsTheControlPlanesLevel(t *testing.T) {
	for _, level := range []string{levelWarning, levelError, levelCritical} {
		b, c, _, _ := newBridge(t)
		entry := at(id(1), 1)
		entry.Level = level

		b.process(context.Background(), batch(subscriptions.LogBatchCreated, entry))

		events := recorded(t, c)
		if len(events) != 1 {
			t.Fatalf("level %s: %d events, want 1", level, len(events))
		}
		if got := events[0].Annotations[LevelAnnotation]; got != level {
			t.Errorf("level %s: annotation %q", level, got)
		}
	}
}

func viewScript(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "helm-charts", "scripts", "kubectl-simplyblock-events"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheViewTellsTheBridgesEventsByItsNames(t *testing.T) {
	script := viewScript(t)
	for what, line := range map[string]string{
		"the level annotation":      `LEVEL_ANNOTATION="` + LevelAnnotation + `"`,
		"the reporting controller":  `BRIDGE="` + ReportingController + `"`,
		"the level in the template": `index . "` + LevelAnnotation + `"`,
	} {
		if !strings.Contains(script, line) {
			t.Errorf("the view does not name %s as the bridge does: no %s", what, line)
		}
	}
}

var pairLine = regexp.MustCompile(`(?m)^\s*pair\("([^"]+)", "([^"]+)"\)$`)

// The view pairs a failure with its end by the operator's reasons. A reason
// the operator no longer records would leave a failure open for ever, or
// never shown as one.
func TestEveryReasonTheViewPairsIsOneTheOperatorRecords(t *testing.T) {
	pairs := pairLine.FindAllStringSubmatch(viewScript(t), -1)
	if len(pairs) == 0 {
		t.Fatal("the view pairs nothing")
	}
	var source strings.Builder
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		source.Write(raw)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	recorded := source.String()
	seen := map[string]bool{}
	for _, pair := range pairs {
		reasons := append(strings.Fields(pair[1]), pair[2])
		for _, reason := range reasons {
			if !strings.Contains(recorded, `"`+reason+`"`) {
				t.Errorf("the view pairs %s, which the operator records nowhere", reason)
			}
		}
		for _, failure := range strings.Fields(pair[1]) {
			if seen[failure] {
				t.Errorf("%s is paired twice", failure)
			}
			seen[failure] = true
		}
	}
}
