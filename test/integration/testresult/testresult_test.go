// Unit tests for Judge, against output shaped like what the on-node binary prints.
package testresult

import (
	"strings"
	"testing"
)

func noSkips(string) bool { return false }

// Regression: 2026-12-04-integration-skip-reads-as-pass. A driven phase whose env
// was miswired skips and still prints PASS, so the driver counted the phase as run.
func TestJudgeFailsAPhaseThatSkipped(t *testing.T) {
	out := `=== RUN   TestGrowStage
    grow_test.go:92: no expand is being driven: SB_GROW_PLAN is unset
--- SKIP: TestGrowStage (0.00s)
PASS
`
	err := Judge(out, []string{"TestGrowStage"}, noSkips)
	if err == nil || !strings.Contains(err.Error(), "TestGrowStage") {
		t.Fatalf("a skipped phase was judged as run: err=%v", err)
	}
}

// Regression: 2026-12-04-integration-skip-reads-as-pass. A run that matches no
// test prints a warning and PASS, and so read as a pass.
func TestJudgeFailsARunThatSelectedNothing(t *testing.T) {
	out := "testing: warning: no tests to run\nPASS\n"
	if err := Judge(out, []string{"TestGrowStage"}, noSkips); err == nil {
		t.Fatal("a run that ran no test was judged as passing")
	}
}

// Regression: 2026-12-04-integration-skip-reads-as-pass. A skip outside the
// allowlist in a full run went unnoticed.
func TestJudgeFailsASkipOutsideTheAllowlist(t *testing.T) {
	out := `=== RUN   TestVolumeStackOnNode
=== RUN   TestVolumeStackOnNode/TestLVMStackTagsWhatItMakes
--- SKIP: TestLVMStackTagsWhatItMakes (0.00s)
--- PASS: TestPlainStackIsIdempotent (0.08s)
PASS
`
	allowVDO := func(name string) bool { return strings.HasPrefix(name, "TestVDO") }
	err := Judge(out, nil, allowVDO)
	if err == nil || !strings.Contains(err.Error(), "TestLVMStackTagsWhatItMakes") {
		t.Fatalf("a skip outside the allowlist was judged as passing: err=%v", err)
	}
}

func TestJudgeAcceptsAllowedSkips(t *testing.T) {
	out := `--- PASS: TestPlainStackIsIdempotent (0.08s)
--- SKIP: TestVDOStackRefusesAPoolBesideSomebodysVolume (0.00s)
PASS
`
	allowVDO := func(name string) bool { return strings.HasPrefix(name, "TestVDO") }
	if err := Judge(out, nil, allowVDO); err != nil {
		t.Fatalf("an allowed skip failed the run: %v", err)
	}
}

// Regression: 2026-12-04-integration-skip-reads-as-pass. Any line containing
// FAIL, such as an LVM "FAILED" message logged by a passing case, failed the run.
func TestJudgeIgnoresFailInsideLogLines(t *testing.T) {
	out := `=== RUN   TestGrowStage
    grow_test.go:120: lvextend: WARNING: sync FAILED, retrying
--- PASS: TestGrowStage (10.29s)
PASS
`
	if err := Judge(out, []string{"TestGrowStage"}, noSkips); err != nil {
		t.Fatalf("a passing phase that logged FAILED was judged as failed: %v", err)
	}
}

func TestJudgeFailsAFailedTest(t *testing.T) {
	out := `--- PASS: TestHandoffWrite (10.55s)
--- FAIL: TestHandoffRead (0.94s)
FAIL
`
	err := Judge(out, nil, noSkips)
	if err == nil || !strings.Contains(err.Error(), "TestHandoffRead") {
		t.Fatalf("a failed test was not reported: err=%v", err)
	}
}

func TestJudgeFailsWhenAWantedTestIsMissing(t *testing.T) {
	out := "--- PASS: TestHandoffWrite (10.55s)\nPASS\n"
	err := Judge(out, []string{"TestHandoffRead"}, noSkips)
	if err == nil || !strings.Contains(err.Error(), "TestHandoffRead") {
		t.Fatalf("a wanted test that never ran was not reported: err=%v", err)
	}
}
