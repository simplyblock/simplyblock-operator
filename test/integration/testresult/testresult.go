// Package testresult judges the `-test.v` output of the on-node suite binary, which
// the suites drivers run on a node and read back as text. It is its own package
// because the CI unit step skips the suites package, which needs a cluster.
package testresult

import (
	"fmt"
	"strings"
)

// Result is the per-test outcome lines of one run, by test name.
type Result struct {
	Passed  []string
	Skipped []string
	Failed  []string
}

// Parse reads the `--- PASS/SKIP/FAIL: Name (...)` lines, at any indentation.
// Log lines that merely contain those words are not outcomes.
func Parse(out string) Result {
	var r Result
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		for prefix, into := range map[string]*[]string{
			"--- PASS: ": &r.Passed,
			"--- SKIP: ": &r.Skipped,
			"--- FAIL: ": &r.Failed,
		} {
			if rest, ok := strings.CutPrefix(line, prefix); ok {
				name, _, _ := strings.Cut(rest, " ")
				*into = append(*into, name)
			}
		}
	}
	return r
}

// Judge returns an error unless the output reports a passing run: no test failed,
// every test in want passed, at least one test passed, and every skip is allowed.
func Judge(out string, want []string, allowSkip func(name string) bool) error {
	r := Parse(out)
	if len(r.Failed) > 0 {
		return fmt.Errorf("failed: %v", r.Failed)
	}
	var problems []string
	for _, name := range want {
		if !contains(r.Passed, name) {
			problems = append(problems, name+" did not pass")
		}
	}
	for _, name := range r.Skipped {
		if !allowSkip(name) {
			problems = append(problems, name+" skipped")
		}
	}
	if len(r.Passed) == 0 {
		problems = append(problems, "no test passed")
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

func contains(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}
