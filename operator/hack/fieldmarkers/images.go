// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// The image table: resolves the +simplyblock:image markers of the API's spec
// fields to the Go accessors of internal/images/zz_generated.spec.go, one
// SpecSource per kind (design-image-list.md §6.4).
//
// Usage: go run ./hack/fieldmarkers -images <file.go> -list <images.yaml> <api-packages>
//
// +simplyblock:image=<entry>[,<entry>] names the entries of the image list a
// field sets, and +simplyblock:image=- exempts a field and everything below
// it. A spec field whose JSON name ends in image or images, or whose type is
// the image reference type, and that is not a struct must carry one or the
// other, so an image field added to the API is recorded from the start. A
// marked field below a list or a map is refused, since one entry cannot name
// the images of many elements.
//
// The generator reads the list's entry names from images.yaml itself and
// writes them as literals, so a stale generated file in internal/images never
// keeps this command from building.

package main

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/format"
	"go/token"
	"go/types"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
	"sigs.k8s.io/yaml"
)

// markerImage is the marker the image table reads. It is not a CRD
// annotation.
const markerImage = "image"

var imageMarker = regexp.MustCompile(`^\+simplyblock:image=(\S+)$`)

// imageMark is one +simplyblock:image marker: the entries it names, or exempt
// for `-`.
type imageMark struct {
	entries []string
	exempt  bool
}

// step is one Go field on the way from the object to an image field.
type step struct {
	name string
	ptr  bool
}

// imageField is one marked field of a kind.
type imageField struct {
	path    string
	steps   []step
	entries []string
}

// imageKind is one kind with marked fields.
type imageKind struct {
	group, kind, pkgPath, pkgName string
	fields                        []imageField
}

// renderImages loads the API packages matching patterns and writes the image
// table for the entries of the list at listPath.
func renderImages(listPath string, patterns ...string) ([]byte, error) {
	entries, err := listEntries(listPath)
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode: packages.NeedName | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo |
			packages.NeedImports | packages.NeedDeps,
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("load %v: %w", patterns, err)
	}
	marks := map[token.Pos]imageMark{}
	var roots []root
	for _, pkg := range pkgs {
		for _, e := range pkg.Errors {
			if e.Kind != packages.TypeError {
				return nil, fmt.Errorf("load %s: %v", pkg.PkgPath, e)
			}
		}
		for _, file := range pkg.Syntax {
			if err := imageMarkers(pkg.Fset, file, marks); err != nil {
				return nil, err
			}
		}
		roots = append(roots, rootsOf(pkg)...)
	}

	var kinds []imageKind
	var errs []error
	for _, r := range roots {
		st, ok := r.named.Underlying().(*types.Struct)
		if !ok {
			continue
		}
		w := imageWalk{module: r.named.Obj().Pkg().Path(), marks: marks, entries: entries, onPath: map[*types.Named]bool{}}
		for i := 0; i < st.NumFields(); i++ {
			f := st.Field(i)
			if name, _ := jsonName(f, st.Tag(i)); name == "spec" {
				w.walk(f.Type(), "spec", []step{{name: f.Name(), ptr: isPointer(f.Type())}}, false)
			}
		}
		errs = append(errs, w.errs...)
		if len(w.fields) > 0 {
			kinds = append(kinds, imageKind{
				group: r.group, kind: r.named.Obj().Name(),
				pkgPath: r.named.Obj().Pkg().Path(), pkgName: r.named.Obj().Pkg().Name(),
				fields: w.fields,
			})
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].group+kinds[i].kind < kinds[j].group+kinds[j].kind })
	return renderImageTable(kinds)
}

// writeImages renders the image table and writes it to out.
func writeImages(out, listPath string, patterns ...string) error {
	if listPath == "" || len(patterns) == 0 {
		return fmt.Errorf("-images needs -list <images.yaml> and the API packages to read")
	}
	src, err := renderImages(listPath, patterns...)
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o644)
}

// listEntries reads the entry names of an image list.
func listEntries(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var list struct {
		Images map[string]any `json:"images"`
	}
	if err := yaml.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	entries := map[string]bool{}
	for name := range list.Images {
		entries[name] = true
	}
	return entries, nil
}

// imageMarkers records the +simplyblock:image marker of every field in file,
// keyed as fieldMarkers keys its markers.
func imageMarkers(fset *token.FileSet, file *ast.File, marks map[token.Pos]imageMark) error {
	var err error
	ast.Inspect(file, func(n ast.Node) bool {
		field, ok := n.(*ast.Field)
		if !ok || field.Doc == nil || err != nil {
			return err == nil
		}
		for _, c := range field.Doc.List {
			m := imageMarker.FindStringSubmatch(strings.TrimSpace(strings.TrimPrefix(c.Text, "//")))
			if m == nil {
				continue
			}
			pos := field.Type.Pos()
			if len(field.Names) > 0 {
				pos = field.Names[0].Pos()
			}
			if _, dup := marks[pos]; dup {
				err = fmt.Errorf("%s: a field carries two +simplyblock:image markers", fset.Position(c.Pos()))
				return false
			}
			if m[1] == "-" {
				marks[pos] = imageMark{exempt: true}
			} else {
				marks[pos] = imageMark{entries: strings.Split(m[1], ",")}
			}
		}
		return true
	})
	return err
}

// imageWalk collects the marked fields below one kind's spec.
type imageWalk struct {
	module  string
	marks   map[token.Pos]imageMark
	entries map[string]bool
	onPath  map[*types.Named]bool
	fields  []imageField
	errs    []error
}

// walk visits the fields of t, whose JSON path is path and whose Go accessor
// is steps. below is set under a list or a map.
func (w *imageWalk) walk(t types.Type, path string, steps []step, below bool) {
	for {
		switch u := t.(type) {
		case *types.Pointer:
			t = u.Elem()
			continue
		case *types.Slice:
			t, below = u.Elem(), true
			continue
		case *types.Array:
			t, below = u.Elem(), true
			continue
		case *types.Map:
			t, below = u.Elem(), true
			continue
		}
		break
	}
	named, ok := t.(*types.Named)
	if !ok {
		return
	}
	if pkg := named.Obj().Pkg(); pkg == nil || !sameModule(pkg.Path(), w.module) || w.onPath[named] {
		return
	}
	st, ok := named.Underlying().(*types.Struct)
	if !ok {
		return
	}
	w.onPath[named] = true
	defer delete(w.onPath, named)
	for i := 0; i < st.NumFields(); i++ {
		field := st.Field(i)
		name, inline := jsonName(field, st.Tag(i))
		if name == "-" {
			continue
		}
		fieldPath := path
		if !inline {
			fieldPath = join(path, name)
		}
		fieldSteps := append(steps[:len(steps):len(steps)], step{name: field.Name(), ptr: isPointer(field.Type())})
		mark, marked := w.marks[field.Pos()]
		switch {
		case marked && mark.exempt:
			continue
		case marked:
			w.record(field, fieldPath, fieldSteps, mark, below)
			continue
		case !inline && (isImageName(name) || isImageReference(field.Type())) && !isStruct(field.Type()):
			w.errs = append(w.errs, fmt.Errorf("%s: %s is an image field without a +simplyblock:image marker "+
				"(name its entry, or write +simplyblock:image=- for a field that is no source)",
				w.position(field), fieldPath))
			continue
		}
		w.walk(field.Type(), fieldPath, fieldSteps, below)
	}
}

func (w *imageWalk) record(field *types.Var, path string, steps []step, mark imageMark, below bool) {
	if below {
		w.errs = append(w.errs, fmt.Errorf("%s: %s is below a list or a map, and one entry cannot name its images",
			w.position(field), path))
		return
	}
	if !isStringLike(field.Type()) {
		w.errs = append(w.errs, fmt.Errorf("%s: %s carries +simplyblock:image and is not a string", w.position(field), path))
		return
	}
	for _, e := range mark.entries {
		if !w.entries[e] {
			w.errs = append(w.errs, fmt.Errorf("%s: %s names entry %q, which the image list does not hold",
				w.position(field), path, e))
			return
		}
	}
	w.fields = append(w.fields, imageField{path: path, steps: steps, entries: mark.entries})
}

func (w *imageWalk) position(field *types.Var) string {
	return field.Pkg().Path() + "." + field.Name()
}

// isImageName reports whether a JSON name names an image field.
func isImageName(name string) bool {
	lower := strings.ToLower(name)
	return strings.HasSuffix(lower, "image") || strings.HasSuffix(lower, "images")
}

// isImageReference reports whether t is the API's image reference type
// (crdtypes.ImageReference), which names an image whatever the field is
// called, as the sidecars of SimplyblockDriver are.
func isImageReference(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Name() == "ImageReference"
}

func isPointer(t types.Type) bool {
	_, ok := t.(*types.Pointer)
	return ok
}

func isStruct(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	_, ok := t.Underlying().(*types.Struct)
	return ok
}

func isStringLike(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Kind() == types.String
}

// renderImageTable writes the generated Go file.
func renderImageTable(kinds []imageKind) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// Code generated by hack/fieldmarkers from the +simplyblock:image markers. DO NOT EDIT.

package images

import (
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
`)
	imports := map[string]string{}
	for _, k := range kinds {
		imports[k.pkgName] = k.pkgPath
	}
	for _, alias := range slices.Sorted(mapKeysString(imports)) {
		fmt.Fprintf(&b, "\n\t%s %q", alias, imports[alias])
	}
	b.WriteString("\n)\n\n// specSources declares the image fields of every kind that carries one.\n" +
		"var specSources = map[schema.GroupKind]SpecSource{\n")
	for _, k := range kinds {
		fmt.Fprintf(&b, "{Group: %q, Kind: %q}: {\n", k.group, k.kind)
		fmt.Fprintf(&b, "NewList: func() client.ObjectList { return &%s.%sList{} },\n", k.pkgName, k.kind)
		b.WriteString("Images: func(obj client.Object) map[Name]string {\n")
		fmt.Fprintf(&b, "o := obj.(*%s.%s)\nout := map[Name]string{}\n", k.pkgName, k.kind)
		for _, f := range k.fields {
			fmt.Fprintf(&b, "// %s\n", f.path)
			b.WriteString(accessor(f))
		}
		b.WriteString("return out\n},\n},\n")
	}
	b.WriteString("}\n")
	return format.Source(b.Bytes())
}

// accessor is the statement that reads one field into out, nil-safe through
// every pointer on the way.
func accessor(f imageField) string {
	quoted := make([]string, len(f.entries))
	for i, e := range f.entries {
		quoted[i] = strconv.Quote(e)
	}
	entries := strings.Join(quoted, ", ")

	var b strings.Builder
	expr, open, n := "o", 0, 0
	last := len(f.steps) - 1
	for i, s := range f.steps {
		access := expr + "." + s.name
		if !s.ptr {
			if i == last {
				fmt.Fprintf(&b, "set(out, string(%s), %s)\n", access, entries)
			}
			expr = access
			continue
		}
		n++
		v := "p" + strconv.Itoa(n)
		fmt.Fprintf(&b, "if %s := %s; %s != nil {\n", v, access, v)
		open++
		if i == last {
			fmt.Fprintf(&b, "set(out, string(*%s), %s)\n", v, entries)
		}
		expr = v
	}
	b.WriteString(strings.Repeat("}\n", open))
	return b.String()
}

func mapKeysString(m map[string]string) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
