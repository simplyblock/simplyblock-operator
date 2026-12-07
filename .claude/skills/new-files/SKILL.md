---
name: new-files
description: What every new file in this repository opens with: the SPDX license header, then a comment stating what is in the file and why it lives there. Covers Go, Python, YAML, shell, Makefile, and Markdown, plus where a new file belongs and what to regenerate after adding one. Use whenever a file is created, and when reviewing a file that was just added.
---
<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# New files

Two rules decide the top of every new file. The first is mechanical, the second
is where the value is. Before either applies, one question decides whether the file
should exist at all.

## 0. Does the file need to exist?

**A file is a unit of separation of concerns, and a new one is the claim that a
concern is separate.** Make that claim deliberately: the file boundary is what
the next reader will treat as the seam of the design, and every later change
either respects it or works around it.

The opening comment of rule 2 is the test. If its honest version needs an
`and also`, the concern is not one concern: the file is either two files, or a
part of one that already exists. Both failures cost something different, and

- **Splitting what belongs together** scatters one concern across files that each
  need the same context, and the reader has to reassemble it. A 900-line file
  with one subject is easier to work in than three files with none.
- **Merging what does not** produces the file whose comment needs the
  `and also`, and it grows by accretion, because anything can plausibly go in a
  file that is about two things already.

Where a concern already lives, extend it. `atlas-lib` is the worked example of
the boundaries this repository draws: one package per cohesive concern
(`nvme` discovers devices, `nvmeof` connects fabrics, `errs/class` decides what a
caller does about a failure), each saying in its package comment why the seam is
there.

The duplicate case is checked mechanically. `dupl` (Go) and MegaLinter's
`COPYPASTE` (`.jscpd.json`) both fail on a new file that clones a helper the
repository already has, so search for the behavior before writing it. A second
copy is the strongest evidence that the concern already has a home.

## 1. The SPDX license header

**A new file opens with the SPDX header, and nothing else comes above it except
a shebang.** The copyright line is always `2023-2026 simplyblock GmbH`:

```go
// SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
// SPDX-License-Identifier: Apache-2.0

// <the opening comment of rule 2>
package foo
```

The two lines take the file's comment syntax: `//` in Go and JavaScript, `#` in
shell, Python, YAML, and Makefiles, and an HTML comment above the H1 in Markdown
(`references/openings.md` has each). A blank line separates them from the
opening comment. `reuse lint` checks that every file carries license
information, and `REUSE.toml` is not the place to add a new hand-written file.

Not every header is simplyblock's alone, and three cases are different:

- **Files derived from upstream spdk-csi:** `csi-driver/Makefile`,
  `cmd/main.go`, and `internal/driver/driver.go`, and the chart's `Chart.yaml`,
  `values.yaml`, and `templates/secret.yaml`. They carry the upstream copyright
  lines next to simplyblock's. Leave their headers as they are.
- **A file scaffolded by `kubebuilder create api` or `create webhook`:**
  kubebuilder injects an Apache license block. Replace the block with the SPDX
  header.
- **A file a generator writes:** CRDs, roles, `zz_generated*.go`, `*.gen.go`,
  `*.pb.go`, test goldens, and `dist/`. The generator writes the header, from
  `hack/boilerplate.*.txt`, a header constant, or a template. A header added by
  hand is stripped on the next run and fails the drift checks.

Editing a file that already has a header leaves the header as it is.

## 2. Open with what is in the file

**The first thing in a new file is a comment saying what is found in it.** Not
the file name restated, not a list of its functions, but the subject and why it
lives here.

`references/openings.md` has the per-language mechanics and worked examples from
the repository. The substance is the same in all of them:

- **What lives here.** One sentence, concrete. "The runner: drives component
  lifecycles, then runs detectors over the evidence."
- **Why it lives here rather than somewhere else.** This is the sentence that
  earns the comment. `atlas-lib/errs/class` does not say "classifies errors." It
  says both consumers faced the same question and used to answer it separately,
  and that answering it once is the point. A reader who knows *why* the boundary
  is here will not put the next function in the wrong file.
- **The non-obvious constraint**, when there is one: an invariant the code
  depends on, an ordering that matters, an alternative that was tried and
  rejected. `initiator_device_test.go` explains that it runs against real
  symlinks because a faked matcher would only ever test the fake.

What it never contains: an author, a date, a ticket number, a changelog, or a
summary of every symbol in the file. Git has the first three, the code is the
last.

Length follows the file. A 60-line helper needs one or two sentences, and a package
entry point earns a paragraph and an indented list. When a file resists the
one-sentence version, it is usually doing two things, and the comment has found
a design problem worth fixing instead of describing.

The comment is prose, so the `house-style` skill applies to it: American
English, the lowercase `simplyblock` brand, the Oxford comma, and the gates that
check all three (comments in Go, Python, and YAML are checked).

**A new file under `operator/api/**` inverts the middle bullet.** Its comments
are published: controller-gen copies them into the CRD description that ships in
the chart and that `kubectl explain` prints, so they are written for a user who
has no repository. Why the type lives in this package, which design document
settled it, and what the generators do with it are all invisible to that reader
and belong in the design document instead. The rule is `house-style`, "A
published comment is written for someone without the source."

## Where the file goes, and what to run after

| New file                     | Directory                                                 | After adding it                                                                                           |
|------------------------------|-----------------------------------------------------------|-----------------------------------------------------------------------------------------------------------|
| CRD type                     | `operator/api/v1alpha1/<kind>_types.go`                   | `make -C operator manifests generate`, then `make helm-sync`                                              |
| Reconciler                   | `operator/internal/controller/<kind>_controller.go`       | register it in `cmd/main.go`, then `make -C operator manifests` if it carries `+kubebuilder:rbac` markers |
| Domain logic                 | `operator/internal/<domain>/`                             | nothing                                                                                                   |
| Shared node primitive        | `atlas-lib/<concern>/` (public) or `atlas-lib/internal/`  | nothing                                                                                                   |
| CSI logic                    | `csi-driver/internal/` or `csi-driver/internal/<server>/` | nothing                                                                                                   |
| Chart template               | `helm-charts/charts/simplyblock-operator/templates/`      | never hand-write into `crds/` or `templates/roles/`, which are synced                                     |
| Design document or test plan | `operator/docs/designs/`, `operator/docs/tests/`          | see the `design-doc` skill                                                                                |

Adding an RBAC marker or a CRD field without regenerating is the most common way
a new file breaks CI. See the `build-system` skill for the drift gates.

### A new CRD kind: what the generators do not do

`make -C operator manifests generate` writes the CRD into `config/crd/bases` and
the deepcopy methods, and that is all. The rest is hand-wired, and a new kind
that skips it is silently absent from every install path:

1. **`config/crd/kustomization.yaml`:** add the new `bases/…yaml` to
   `resources:`. This list is maintained by hand (17 entries for 17 CRDs today).
   A CRD missing from it never reaches `dist/install.yaml` or the Helm chart, and
   no gate catches that, because the generator's own output is in sync.
2. **`cmd/main.go`:** register the reconciler, and the webhook if there is one.
3. **The markers on the type:** `+kubebuilder:object:root=true`, the status
   subresource, `+kubebuilder:printcolumn` for `kubectl get`, `+kubebuilder:resource:shortName=…`,
   and the validation and immutability markers. These are the API's contract, and the
   CRD is only their transcript.
4. **Then sync:** `make helm-sync`, and commit what it changes.

Optional, and only where they earn their keep: a per-kind
`<kind>_{admin,editor,viewer}_role.yaml` in `config/rbac` (4 of 17 kinds have
them, and `helm-sync` copies them into the chart automatically once they exist),
and a `config/samples/storage_v1alpha1_<kind>.yaml` plus its entry in the samples
kustomization (7 of 17 kinds have one).

A new kind is also the moment for a design document and its test plan. See the
`design-doc` and `test-scenarios` skills.

## Naming

- **Go:** lowercase, `_` between words, matching the type or concern
  (`replicationslot_controller.go`, `volumemigration_helpers.go`).
- **Go tests:** `*_unit_test.go` for tests with a fake client and mock HTTP (20
  of them in `operator/internal/controller`), `*_controller_test.go` for the
  envtest suites (6). Pick the suffix that matches what the test actually needs,
  the test plans cite these names.
- **Python:** `snake_case.py`.
- **Markdown:** `design-<slug>.md`, `test-plan-<slug>.md`: never with an issue
  number in the name (see the `design-doc` skill).
- Identifiers inside the file are American English and carry the brand as one
  word, and the `house-style` identifier gate checks that.

## What the linters require of a new Go file

`operator/.golangci.yml` and `csi-driver/.golangci.yml` enable `errcheck`,
`gocyclo`, `goconst`, `dupl`, `lll`, `prealloc`, `unparam`, `unused`,
`nakedret`, `misspell`, `copyloopvar`, `staticcheck`, `govet`, and `revive`, with
`gofmt` and `goimports` as formatters. Three of those shape a file as it is
written rather than after:

- **`revive: comment-spacings`:** `//text` fails, `// text` passes. It applies
  to the opening comment of rule 2 as much as to any other.
- **`revive: import-shadowing`:** a variable may not be named after an imported
  package (`nvme`, `utils`, `class`).
- **`lll`:** line length, excluded only under `api/*`. `dupl` is excluded under
  `internal/*`, so duplication in an API type or a CSI package is a hard failure
  where the same code in a controller is not.

`atlas-lib` has no `.golangci.yml` and runs the tool's defaults.

## Tests, scripts, and throwaway files

- **A new Go file's tests go in its sibling:** `<name>_test.go`, or the
  `*_unit_test.go` / `*_controller_test.go` suffix in
  `operator/internal/controller` (see Naming). The test plans under
  `operator/docs/tests` cite these names, so a renamed test file breaks a
  document. What to test is the `test-scenarios` skill's question, not this one.
- **A new shell script** opens with `#!/usr/bin/env bash`, then the SPDX header and the comment block
  from `references/openings.md`, then `set -euo pipefail`
  (`scripts/tools.sh` and `helm-charts/scripts/sync-from-operator.sh` are the
  models). Set the executable bit. `make -C csi-driver shellcheck` runs `bash -n`
  and `shellcheck -x` over `scripts`, `deploy`, and `e2e`.
- **Shared functionality lives in `atlas-lib`, in both directions.** Before
  writing a helper, read `atlas-lib/README.md`, which carries the worked flows with
  their idiomatic call sequence and a note on which are already wired, and check
  the package index (`go doc github.com/simplyblock/atlas`,
  `cd atlas-lib && go list ./...`). NVMe
  discovery, NVMe-oF connections, NQN handling, lvol identity, the control-plane
  client, error classification, Kubernetes object matching, locks, and state
  machines exist. And when the new functionality is shared, or could be, it goes
  there rather than into one consumer with a copy waiting to happen in the other.
  The test is what the code is about, not who needs it today: a node-level or
  control-plane-level primitive belongs in `atlas-lib`, Kubernetes-shaped logic
  (reconcilers, CR status, admission) belongs in the consumer. Public package
  under `atlas-lib/<concern>/`, internal under `atlas-lib/internal/`, and never a
  new Go module, because both consumers already carry
  `replace github.com/simplyblock/atlas => ../atlas-lib`. A new public package
  also belongs in the package list in `atlas-lib/doc.go`, and a new flow in
  `atlas-lib/README.md`, since those two are what the next person reads before
  deciding to write their own.
- **A throwaway manifest is not a repository file.** Scratch clusters, test pods,
  and fio jobs belong in the session scratchpad. A manifest that is worth keeping
  needs a home and an opening comment saying what it is for. Build output belongs
  in `.gitignore`, never in a commit.

## Before handing a new file back

1. The SPDX header with `2023-2026 simplyblock GmbH`, above everything but a shebang.
2. An opening comment that says what is in the file and why it is here.
3. One trailing newline, no trailing whitespace.
4. `.claude/skills/house-style/scripts/quality-gate.sh --changed` is clean for it.
5. `make -C <component> lint` passes on it.
6. Whatever the file makes stale is regenerated and committed with it. For a new
   CRD kind, the hand-wired list above as well.
7. Nothing scaffolded came along for the ride: no Apache license block, no
   `TODO(user)` comment, no `example` sample left as generated.
