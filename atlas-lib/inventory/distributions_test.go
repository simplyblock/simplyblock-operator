// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Distributions lists every Distribution constant, which a caller that
// enumerates them (the image list's tie check) relies on.

package inventory

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every constant of type Distribution declared in this package is listed, so
// one added later is enumerated without a second edit (image list test plan
// U-15).
func TestDistributionsListsEveryConstant(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var declared []Distribution
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, spec := range gen.Specs {
				vs := spec.(*ast.ValueSpec)
				if ident, ok := vs.Type.(*ast.Ident); !ok || ident.Name != "Distribution" {
					continue
				}
				for _, v := range vs.Values {
					lit, ok := v.(*ast.BasicLit)
					if !ok {
						t.Fatalf("a Distribution constant is not a string literal: %#v", v)
					}
					s, _ := strconv.Unquote(lit.Value)
					declared = append(declared, Distribution(s))
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("found no Distribution constant to compare with")
	}

	listed := Distributions()
	for _, d := range declared {
		if !slices.Contains(listed, d) {
			t.Errorf("Distributions() leaves out %q", d)
		}
	}
	if len(listed) != len(declared) {
		t.Errorf("Distributions() has %d values, the package declares %d", len(listed), len(declared))
	}
}

// The slice a caller gets is its own.
func TestDistributionsReturnsACopy(t *testing.T) {
	first := Distributions()
	first[0] = "changed"
	if Distributions()[0] == "changed" {
		t.Error("a caller's edit reached the package's list")
	}
}
