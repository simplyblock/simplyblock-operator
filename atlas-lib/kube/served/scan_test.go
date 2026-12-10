// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// A source scan that keeps every discovery question in this package (test plan
// U-80). Test files are skipped: their fakes implement the discovery methods.

package served

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var discoveryCall = regexp.MustCompile(`\.(ServerGroups|ServerResourcesForGroupVersion)\(`)

func TestNoDiscoveryQuestionOutsideThisPackage(t *testing.T) { // U-80
	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	self, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, module := range []string{"operator", "atlas-lib", "csi-driver"} {
		root := filepath.Join(repo, module)
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if path == self || d.Name() == "vendor" || d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(src), "\n") {
				if discoveryCall.MatchString(line) {
					rel, _ := filepath.Rel(repo, path)
					t.Errorf("%s:%d asks discovery directly; ask atlas-lib/kube/served", rel, i+1)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
