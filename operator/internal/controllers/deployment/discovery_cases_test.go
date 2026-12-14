// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The case tree under testdata/discovery, driven through the discovery run.
//
// Each directory there is a fleet: the probe reports, the node objects, and the
// OperatorOps a run is started from. This drives every one of them through the
// step that turns reports into a document, and compares what came out against
// what the directory says should.
//
// It goes through the reconciler rather than through the planner because the
// document is the product. What a reviewer approves is a
// ClusterDeploymentConfig, and the parts of it the planner has no hand in are
// exactly the parts a fixture is worth having for: the name, the environment,
// the cluster block, and whether the run refused outright.
//
// The expectations are files rather than assertions in Go. A case that produces
// a different document produces a diff a reviewer reads, which is the only form
// in which 171 outcomes can be reviewed at all. The same run with -update
// rewrites them, so recording a new case is not transcription. A case records
// its document as the difference from the values most cases share, which are
// recorded once in baseline.yaml (see discovery_baseline_test.go), so a change
// every fleet's draft makes the same way is one line rather than one per case.
//
// Every document is also read through the approval checks, as written and with
// enableJournalDevice flipped, and what they find is recorded beside it. A draft
// discovery writes that its own approval refuses is a disagreement between the
// two halves of the product, and the flipped variant is the edit a reviewer
// makes most: discovery decides the journal from the disks it sees, and a
// fleet whose disks the checks count differently is refused only once somebody
// turns it on (2026-12-11-device-floor-counts-controllers).
//
// What that buys is a record of today's behavior and nothing more. A recorded
// file is evidence that the output has not changed since somebody read it; it
// is not evidence that the output is right. Reading each one against the row in
// its case.md is the step that supplies the second, and it is a step no harness
// can do.

package deployment

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"

	simplyblockv1alpha2 "github.com/simplyblock/simplyblock-operator/api/v1alpha2"
)

// update rewrites every expectation from what the run produced, for recording a
// case rather than checking one. The baseline is rewritten too, but only by a
// run that reached every case: one narrowed by -run has not seen enough to say
// what most cases share, and records its cases against the baseline as it is.
var update = flag.Bool("update", false,
	"rewrite the expected files of every discovery case from what the run produced")

// caseRoot is the tree the cases live in, and baselineFile the values most of
// their documents share.
const (
	caseRoot     = "testdata/discovery"
	baselineFile = "testdata/discovery/baseline.yaml"
)

// licenseHeader opens every YAML file this test writes. The files are
// generated, and a header the writer did not emit would be stripped by the next
// -update run.
//
// REUSE-IgnoreStart
const licenseHeader = "# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH\n" +
	"# SPDX-License-Identifier: Apache-2.0\n\n"

// REUSE-IgnoreEnd

// baselineHeader opens the baseline file, which is written rather than edited.
const baselineHeader = licenseHeader +
	"# The values most discovery cases' documents share. Each case's\n" +
	"# expected.yaml is a JSON merge patch against this file. Written by\n" +
	"# `go test ./internal/controllers/deployment/ -run TestDiscoveryCases -update`.\n"

// The files a case directory holds. The inputs are written by
// hack/discoveryfixtures and the expectations by this test.
const (
	caseFile     = "case.md"
	opsFile      = "ops.yaml"
	nodesFile    = "nodes.yaml"
	reportsDir   = "reports"
	expectedFile = "expected.yaml"
	refusalsFile = "expected-refusals.txt"
	notesFile    = "expected-notes.txt"
	findingsFile = "expected-findings.txt"
	errorFile    = "expected-error.txt"
)

// discoveryCase is one directory, loaded.
type discoveryCase struct {
	// Name is the path under the case root, which is what a failure names.
	Name string

	// Dir is where the case's files are.
	Dir string

	// Ops is the run, and Objects is everything the run reads: the node
	// objects and the ConfigMaps the probes wrote.
	Ops     *simplyblockv1alpha2.OperatorOps
	Objects []client.Object
}

func TestDiscoveryCases(t *testing.T) {
	cases := loadDiscoveryCases(t)
	if len(cases) == 0 {
		t.Fatalf("no cases under %s: the tree is written by hack/discoveryfixtures", caseRoot)
	}

	baseline, err := readBaseline()
	if err != nil {
		t.Fatalf("read %s: %v", baselineFile, err)
	}

	outcomes := map[string]outcome{}
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			got := runDiscoveryCase(t, c)
			if *update {
				outcomes[c.Name] = got
				return
			}
			compareDiscoveryOutcome(t, c, got, baseline)
		})
	}

	if *update {
		recordDiscoveryCases(t, cases, outcomes, baseline)
	}
}

// outcome is everything one case produced.
type outcome struct {
	// Config is the document the run wrote, or nil when it wrote none.
	Config *simplyblockv1alpha2.ClusterDeploymentConfig

	// Refusals are the device and worker refusals the run reported, and Notes
	// are the sentences accounting for the numbers in the cluster block. Both
	// reach a reviewer as events, which is where they are read from.
	Refusals []string
	Notes    []string

	// Failure is why the run wrote no document.
	Failure string

	// Findings is what the approval checks find in the document, as written
	// and with enableJournalDevice flipped, one "<variant>: <reason>: <message>"
	// line each.
	Findings []string
}

// runDiscoveryCase drives one case through the writing step.
func runDiscoveryCase(t *testing.T, c discoveryCase) outcome {
	t.Helper()

	scheme := opsScheme(t)
	ops := c.Ops.DeepCopy()
	objects := append([]client.Object{ops}, c.Objects...)

	recorder := events.NewFakeRecorder(1024)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		WithStatusSubresource(&simplyblockv1alpha2.OperatorOps{}).
		Build()

	reconciler := &OperatorOpsReconciler{
		Client: fakeClient, Scheme: scheme, Recorder: recorder, ProbeImage: opsImage,
	}

	_, err := reconciler.write(context.Background(), ops)

	out := outcome{}
	if err != nil {
		out.Failure = err.Error()
	}

	// The document is read back from the client rather than taken from the
	// reconciler, so that what is compared is what a reviewer would get.
	var written simplyblockv1alpha2.ClusterDeploymentConfigList
	if listErr := fakeClient.List(context.Background(), &written); listErr != nil {
		t.Fatalf("list the documents the run wrote: %v", listErr)
	}
	switch len(written.Items) {
	case 0:
	case 1:
		out.Config = &written.Items[0]
	default:
		t.Fatalf("the run wrote %d documents, and a run writes one", len(written.Items))
	}

	out.Refusals, out.Notes = drainEvents(recorder)
	if out.Config != nil {
		out.Findings = approvalFindings(t, c, out.Config)
	}
	return out
}

// approvalFindings reads a written document through the approval checks, with
// the objects the run read, which carry the probe reports the checks count
// devices from: once as written, and once with enableJournalDevice flipped.
func approvalFindings(
	t *testing.T, c discoveryCase, written *simplyblockv1alpha2.ClusterDeploymentConfig,
) []string {
	t.Helper()

	variants := []struct {
		name   string
		mutate func(*simplyblockv1alpha2.ClusterDeploymentConfig)
	}{
		{"as written", func(*simplyblockv1alpha2.ClusterDeploymentConfig) {}},
		{"enableJournalDevice flipped", func(config *simplyblockv1alpha2.ClusterDeploymentConfig) {
			if config.Spec.Cluster == nil {
				return
			}
			enabled := config.Spec.Cluster.EnableJournalDevice != nil && *config.Spec.Cluster.EnableJournalDevice
			config.Spec.Cluster.EnableJournalDevice = &[]bool{!enabled}[0]
		}},
	}

	out := make([]string, 0, len(variants))
	for _, variant := range variants {
		config := comparableConfig(written)
		config.Spec.Approved = false
		variant.mutate(config)
		// Each pass gets its own copies, because a fake client keeps what it is
		// built with and the run's own client was built from these.
		objects := make([]client.Object, 0, len(c.Objects))
		for _, object := range c.Objects {
			copied, ok := object.DeepCopyObject().(client.Object)
			if !ok {
				t.Fatalf("%T does not copy as a client.Object", object)
			}
			copied.SetResourceVersion("")
			objects = append(objects, copied)
		}
		for _, f := range findingsOf(t, config, objects...) {
			out = append(out, fmt.Sprintf("%s: %s: %s", variant.name, f.reason, f.message))
		}
	}
	return out
}

// drainEvents separates what the run said into the refusals and the notes,
// which are the two things a reviewer is owed and are read from different
// events.
func drainEvents(recorder *events.FakeRecorder) (refusals, notes []string) {
	for {
		select {
		case line := <-recorder.Events:
			message := eventMessage(line)
			switch {
			case strings.Contains(line, DeviceDeclined):
				refusals = append(refusals, message)
			case strings.Contains(line, ConfigWritten):
				notes = append(notes, message)
			}
		default:
			return refusals, notes
		}
	}
}

// eventMessage is the message out of a recorded event, which the fake renders
// as a single line with the type and the reason ahead of it.
func eventMessage(line string) string {
	parts := strings.SplitN(line, " ", 3)
	if len(parts) < 3 {
		return line
	}
	return parts[2]
}

// recordDiscoveryCases writes what the run produced: the baseline when every
// case ran, then each case's files against it.
func recordDiscoveryCases(
	t *testing.T, cases []discoveryCase, outcomes map[string]outcome, baseline map[string]any,
) {
	t.Helper()

	if len(outcomes) == len(cases) {
		var documents []map[string]any
		for _, c := range cases {
			if document := outcomeDocument(t, outcomes[c.Name]); document != nil {
				documents = append(documents, document)
			}
		}
		baseline = discoveryBaseline(documents)
		rendered, err := yaml.Marshal(baseline)
		if err != nil {
			t.Fatalf("render the baseline: %v", err)
		}
		if err := os.WriteFile(baselineFile, append([]byte(baselineHeader), rendered...), 0o644); err != nil {
			t.Fatalf("write %s: %v", baselineFile, err)
		}
	}

	for _, c := range cases {
		got, ran := outcomes[c.Name]
		if !ran {
			continue
		}
		for name, content := range caseFiles(t, got, baseline) {
			path := filepath.Join(c.Dir, name)
			if content == "" {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatalf("remove %s: %v", path, err)
				}
				continue
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}
	}
}

// compareDiscoveryOutcome checks one case against its recorded expectations.
func compareDiscoveryOutcome(t *testing.T, c discoveryCase, got outcome, baseline map[string]any) {
	t.Helper()

	for name, content := range caseFiles(t, got, baseline) {
		path := filepath.Join(c.Dir, name)
		want, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(want) == content {
			continue
		}
		produced := content
		if name == expectedFile {
			produced = fmt.Sprintf("%s--- the document it stands for ---\n%s", content, renderDocument(t, got))
		}
		t.Errorf("%s does not match.\n--- recorded ---\n%s\n--- produced ---\n%s\n"+
			"Run `go test ./internal/controllers/deployment/ -run TestDiscoveryCases -update` "+
			"to record this, and read the result against the row in case.md before committing it.",
			name, want, produced)
	}
}

// caseFiles is what a case records of an outcome: its document as a delta from
// the baseline, the notes that differ from it, the refusals, and the failure.
// An empty entry is a file the case does not have.
func caseFiles(t *testing.T, got outcome, baseline map[string]any) map[string]string {
	t.Helper()

	document := outcomeDocument(t, got)
	delta := ""
	if document != nil {
		patch, err := discoveryDelta(baseline, document)
		if err != nil {
			t.Fatalf("the document as a delta from the baseline: %v", err)
		}
		back, err := applyDiscoveryDelta(baseline, patch)
		if err != nil {
			t.Fatalf("apply the delta to the baseline: %v", err)
		}
		if !reflect.DeepEqual(back, document) {
			t.Fatalf("the delta applied to the baseline does not give the document back:\n%v\n%v", back, document)
		}
		rendered, err := yaml.Marshal(patch)
		if err != nil {
			t.Fatalf("render the delta: %v", err)
		}
		delta = licenseHeader + string(rendered)
	}

	return map[string]string{
		expectedFile: delta,
		refusalsFile: lines(got.Refusals),
		notesFile:    lines(recordedDiscoveryNotes(got.Notes, document, baseline)),
		findingsFile: lines(got.Findings),
		errorFile:    trailing(got.Failure),
	}
}

// outcomeDocument is the document an outcome carries as generic JSON, the form
// a merge patch is taken in, and nil when the run wrote none.
func outcomeDocument(t *testing.T, got outcome) map[string]any {
	t.Helper()

	if got.Config == nil {
		return nil
	}
	raw, err := json.Marshal(comparableConfig(got.Config))
	if err != nil {
		t.Fatalf("render the document: %v", err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("read the document back: %v", err)
	}
	return document
}

// renderDocument is the whole document an outcome carries, for a reader.
func renderDocument(t *testing.T, got outcome) string {
	t.Helper()

	if got.Config == nil {
		return ""
	}
	rendered, err := yaml.Marshal(comparableConfig(got.Config))
	if err != nil {
		t.Fatalf("render the document: %v", err)
	}
	return string(rendered)
}

// readBaseline is the recorded baseline, and an empty one before any is.
func readBaseline() (map[string]any, error) {
	raw, err := os.ReadFile(baselineFile)
	if os.IsNotExist(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	baseline := map[string]any{}
	if err := yaml.Unmarshal(raw, &baseline); err != nil {
		return nil, err
	}
	return baseline, nil
}

// comparableConfig is the document with the fields a fake client invents
// stripped, so that a diff is about the draft rather than about the harness.
func comparableConfig(
	config *simplyblockv1alpha2.ClusterDeploymentConfig,
) *simplyblockv1alpha2.ClusterDeploymentConfig {
	out := config.DeepCopy()
	out.ResourceVersion = ""
	out.CreationTimestamp = metav1.Time{}
	out.ManagedFields = nil
	out.UID = ""
	out.Generation = 0
	out.TypeMeta = metav1.TypeMeta{
		APIVersion: simplyblockv1alpha2.GroupVersion.String(),
		Kind:       "ClusterDeploymentConfig",
	}
	return out
}

// lines renders a list as a file, one entry per line.
func lines(entries []string) string {
	if len(entries) == 0 {
		return ""
	}
	return strings.Join(entries, "\n") + "\n"
}

// trailing renders a single value as a file, and nothing for an empty one.
func trailing(value string) string {
	if value == "" {
		return ""
	}
	return value + "\n"
}

// loadDiscoveryCases reads every case directory under the root.
//
// A directory carrying a case.md is a case, which is what lets the tree be
// organized into families without the loader knowing what a family is.
func loadDiscoveryCases(t *testing.T) []discoveryCase {
	t.Helper()

	var cases []discoveryCase
	err := filepath.WalkDir(caseRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || entry.Name() != caseFile {
			return nil
		}

		dir := filepath.Dir(path)
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// A case whose harness is the discovery package has no objects to be
		// driven from, and its directory carries the row alone.
		if strings.Contains(string(body), "**Harness.** `GO`") {
			return nil
		}

		loaded, err := loadDiscoveryCase(dir)
		if err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		loaded.Name = strings.TrimPrefix(dir, caseRoot+string(filepath.Separator))
		cases = append(cases, loaded)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", caseRoot, err)
	}

	sort.Slice(cases, func(i, j int) bool { return cases[i].Name < cases[j].Name })
	return cases
}

// loadDiscoveryCase reads one directory's objects.
func loadDiscoveryCase(dir string) (discoveryCase, error) {
	out := discoveryCase{Dir: dir}

	opsRaw, err := os.ReadFile(filepath.Join(dir, opsFile))
	if err != nil {
		return out, fmt.Errorf("read the run: %w", err)
	}
	var ops simplyblockv1alpha2.OperatorOps
	if err := yaml.Unmarshal(opsRaw, &ops); err != nil {
		return out, fmt.Errorf("parse the run: %w", err)
	}
	out.Ops = &ops

	nodes, err := readDocuments[corev1.Node](filepath.Join(dir, nodesFile))
	if err != nil {
		return out, fmt.Errorf("read the nodes: %w", err)
	}
	for i := range nodes {
		out.Objects = append(out.Objects, &nodes[i])
	}

	entries, err := os.ReadDir(filepath.Join(dir, reportsDir))
	if err != nil && !os.IsNotExist(err) {
		return out, fmt.Errorf("list the reports: %w", err)
	}
	for _, entry := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, reportsDir, entry.Name()))
		if err != nil {
			return out, err
		}
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal(raw, &cm); err != nil {
			return out, fmt.Errorf("parse %s: %w", entry.Name(), err)
		}
		out.Objects = append(out.Objects, &cm)
	}
	return out, nil
}

// readDocuments reads a multi-document file, and nothing for a file that is not
// there: a case with no node objects is a run whose workers Kubernetes says
// nothing about.
func readDocuments[T any](path string) ([]T, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var out []T
	for _, document := range strings.Split(string(raw), "\n---\n") {
		if strings.TrimSpace(document) == "" {
			continue
		}
		var object T
		if err := yaml.Unmarshal([]byte(document), &object); err != nil {
			return nil, err
		}
		out = append(out, object)
	}
	return out, nil
}
