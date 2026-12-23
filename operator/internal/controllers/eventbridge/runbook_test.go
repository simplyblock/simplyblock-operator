// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// What the events runbook (docs/runbooks/events.md) tells a reader about the
// events, held to what the operator does: the level the bridge keeps on its
// events, the names its events are told by, and which event ends which
// failure.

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
// Warning, Error or Critical, and the runbook selects by that.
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

func eventsRunbook(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "runbooks", "events.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestTheRunbookNamesTheBridgesEventsAsTheBridgeDoes(t *testing.T) {
	runbook := eventsRunbook(t)
	for what, text := range map[string]string{
		"the level annotation":     LevelAnnotation,
		"the reporting controller": "reportingComponent=" + ReportingController,
		// In a kubectl path, the dots of the annotation's name are escaped.
		"the level in a column": strings.ReplaceAll(LevelAnnotation, ".", `\.`),
	} {
		if !strings.Contains(runbook, text) {
			t.Errorf("the runbook does not name %s as the bridge does: no %s", what, text)
		}
	}
}

// A row of the runbook's table of failures and the events that end them:
// reasons in backticks, a column of failures and one recovery.
var pairRow = regexp.MustCompile("(?m)^\\| (`[A-Za-z]+`(?:, `[A-Za-z]+`)*) +\\| `([A-Za-z]+)` +\\|$")

// The runbook says which event ends which failure. A reason the operator no
// longer records would send a reader looking for an event that never comes.
func TestEveryReasonTheRunbookPairsIsOneTheOperatorRecords(t *testing.T) {
	rows := pairRow.FindAllStringSubmatch(eventsRunbook(t), -1)
	if len(rows) < 5 {
		t.Fatalf("the runbook pairs %d failures with their end, want its table", len(rows))
	}
	var source strings.Builder
	err := filepath.WalkDir(filepath.Join("..", ".."), func(path string, d fs.DirEntry, err error) error {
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
	for _, row := range rows {
		reasons := append(strings.Split(strings.ReplaceAll(row[1], "`", ""), ", "), row[2])
		for _, reason := range reasons {
			if !strings.Contains(recorded, `"`+reason+`"`) {
				t.Errorf("the runbook pairs %s, which the operator records nowhere", reason)
			}
		}
	}
}
