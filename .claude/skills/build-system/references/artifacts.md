<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Generated Artifacts

One row per artifact: where it comes from, what regenerates it, and which CI job
fails when it is stale. Everything above the horizontal rule is committed, so a
stale copy is a defect a reviewer can see.

## Committed artifacts

| Artifact                                                                              | Generated from                                                 | Regenerate with                    | CI gate                                            |
|---------------------------------------------------------------------------------------|----------------------------------------------------------------|------------------------------------|----------------------------------------------------|
| `operator/config/crd/bases/*.yaml`                                                    | `+kubebuilder:` markers on the API types                       | `make -C operator manifests`       | `Operator: Manifests` → `git diff --exit-code`     |
| `operator/config/rbac/role.yaml` and the other `*_role*.yaml`                         | `+kubebuilder:rbac:` markers                                   | `make -C operator manifests`       | same                                               |
| `operator/config/webhook/manifests.yaml`                                              | `+kubebuilder:webhook:` markers                                | `make -C operator manifests`       | same                                               |
| `operator/api/**/zz_generated.deepcopy.go`                                            | the API structs                                                | `make -C operator generate`        | same                                               |
| `operator/dist/install.yaml` (not committed; attached to each release)                | `kustomize build config/default`                               | `make -C operator build-installer` | `Operator: Manifests` → `kubeconform -strict`      |
| `helm-charts/charts/simplyblock-operator/crds/*.yaml`                                 | `operator/config/crd/bases`                                    | `make helm-sync`                   | `Operator: Manifests` → `helm-sync` job            |
| `helm-charts/charts/simplyblock-operator/templates/roles/*.yaml`                      | `operator/config/rbac`                                         | `make helm-sync`                   | same                                               |
| `helm-charts/charts/simplyblock-operator/templates/simplyblock-operator-webhook.yaml` | `kustomize build operator/config/webhook`                      | `make helm-sync`                   | same                                               |
| `shared/openapi.json`                                                                 | the control plane's own FastAPI app, in a local sbcli checkout | `make openapi-sync`                | `Repo: Sync OpenAPI Spec` → a nightly pull request |
| `atlas-lib/internal/cpapi/cpapi.gen.go`                                               | `shared/openapi.json` + `oapi-codegen.yaml`                    | `make -C atlas-lib generate`       | compiles in `Atlas: Test`                          |
| `atlas-lib/internal/cpapi/validation.gen.go`                                          | `validation.yaml` + the generated client                       | `make -C atlas-lib generate`       | same                                               |
| `atlas-lib/link/linkv1/link{,_grpc}.pb.go`                                            | `link.proto` + `buf.gen.yaml` + `buf.yaml`                     | `make -C atlas-lib generate`       | compiles in `Atlas: Test`, **no drift gate**       |
| `atlas-lib/storage/storagerpc/storagev1/nvme{,_grpc}.pb.go`                           | `nvme.proto` + `buf.gen.yaml` + `buf.yaml`                     | `make -C atlas-lib generate`       | same                                               |

---

## Build output, never committed

| Artifact                                                  | Produced by                                                | Ignored via                                         |
|-----------------------------------------------------------|------------------------------------------------------------|-----------------------------------------------------|
| `operator/build/manager`                                  | `make -C operator build`                                   | `.gitignore: build/`                                |
| `csi-driver/build/spdkcsi`                                | `make -C csi-driver spdkcsi`                               | same                                                |
| `operator/cover.out`, `atlas-lib/coverage.out`            | the `test` targets                                         |                                                     |
| `operator/bundle/`                                        | `make -C operator bundle`                                  | packaged as a release asset                         |
| `operator/Dockerfile.cross`                               | `docker-buildx` (removed again at the end)                 |                                                     |
| `.bin/*`                                                  | `scripts/tools.sh`                                         | `.gitignore: .bin/`                                 |
| `helm-charts/charts/<version>/*.tgz`, `charts/index.yaml` | `helm package` + `helm repo index` in the release workflow | `.gitignore`; published through the `charts` branch |

## Which symptom points at which artifact

| Symptom                                                              | Stale artifact                                                                                | Command                                                         |
|----------------------------------------------------------------------|-----------------------------------------------------------------------------------------------|-----------------------------------------------------------------|
| A CR rejects a field that exists in the Go type                      | CRD schema                                                                                    | `make -C operator manifests`                                    |
| The operator logs a `forbidden` error on a verb it needs             | `role.yaml` (and the chart's `manager_role.yaml`)                                             | `make -C operator manifests && make helm-sync`                  |
| A new CRD is missing after a Helm install                            | chart `crds/`                                                                                 | `make helm-sync`                                                |
| The webhook does not fire, or fires on the wrong object              | chart webhook template (the `matchConditions` patch lives in `kustomize`, not in the markers) | `make helm-sync`                                                |
| `kubectl apply -f dist/install.yaml` lacks a resource                | the installer                                                                                 | `make -C operator build-installer`                              |
| A deepcopy compile error after adding a field                        | `zz_generated.deepcopy.go`                                                                    | `make -C operator generate`                                     |
| An OpenShift install shows the wrong image or misses `relatedImages` | the OLM bundle                                                                                | `make -C operator bundle` (image must be pushed)                |
| A control-plane call sends the wrong field name                      | the atlas client                                                                              | update `shared/openapi.json`, then `make -C atlas-lib generate` |
| A Helm release does not appear in the repo index                     | `Chart.yaml` `version:` was not bumped                                                        | bump it, since the release workflow triggers on that file       |

## Staleness rules that actually bite

- **Phony targets cannot be stale.** `manifests`, `generate`, `build-installer`,
  and `helm-sync` re-run unconditionally. When their output still looks wrong,
  the input is wrong: a missing marker, a type outside `./...`, or an edit to a
  chart file that the sync script overwrites on the next run. Never hand-edit a
  file under `helm-charts/charts/simplyblock-operator/crds/` or
  `templates/roles/`.
- **File targets can be stale.** `atlas-lib`'s two `.gen.go` files and its four
  `.pb.go` files. Force them by deleting them or by touching a prerequisite
  (`touch shared/openapi.json`). For a protocol, delete the `.pb.go`: the
  `_grpc.pb.go` half is expressed as depending on it, so one recipe rebuilds
  both.
- **Nothing gates the protocols.** The `.pb.go` files are committed, but no CI
  job regenerates them and diffs, and `lint-proto` does not run in CI either. So
  a `.proto` edited without a regeneration reaches `main` as long as the
  previously generated code still compiles, and the mismatch surfaces only as a
  field that silently reads as its zero value. Run
  `make -C atlas-lib generate && git diff --exit-code` yourself when touching
  one.
- **`.bin` tools are cached by version.** A pinned version already present is
  never re-downloaded. Delete `.bin/<tool>*` to force it.
- **A generator writing no diff is the success condition**, not a sign that it
  did not run. Confirm with `git diff --exit-code` rather than by watching the
  output.

## The CI contract, in one block

What every drift job does, and what to run locally before pushing:

```bash
# Operator: Manifests → manifests job
make -C operator manifests generate && git diff --exit-code
make -C operator build-installer   && git diff --exit-code   # only the image pin can change
kubeconform -strict -summary \
  -skip CustomResourceDefinition,Certificate,ClusterIssuer \
  operator/dist/install.yaml

# Operator: Manifests → helm-sync job
make helm-sync && git diff --exit-code -- helm-charts
```

`git diff --exit-code` means "no diff, or fail." Both jobs run on every pull
request that touches `operator/**`.

## Release flows, for orientation

- **Operator image and bundle** (`Operator: Release`, manual or on a tag):
  `make docker-buildx` and `make docker-buildx-simplyblock-rebalancer` with
  `VERSION` and `IMG_TAG` from the tag, then `operator-sdk` v1.42.2 is installed,
  then `make bundle`, and `bundle/manifests` plus `bundle/metadata` are zipped
  onto the GitHub release. The bundle step needs the images pushed first, which
  is why it runs after buildx in the same job.
- **Helm chart** (`Helm: Release`, on a change to the chart's `Chart.yaml`):
  `helm package` into `helm-charts/charts/<version>/`, then
  `helm repo index --url https://install.simplyblock.io/helm`.
- **Chart repository** (`Repo: Release`, job `release-helm`): the operator and
  CSI chart artifacts are added to the `charts` branch by
  `helm-charts/scripts/add-released-charts.sh`, and the branch is uploaded to
  `https://install.simplyblock.io/helm`. The branch holds every released chart,
  so a release from any release branch keeps the others.
- **Image pins** (`release-images.env`): empty on main. An operator-only release
  sets `SIMPLYBLOCK_IMAGE_TAG` and `ULTRA_IMAGE_TAG` on its release branch to the
  tags of the release whose sbcli and SPDK images it reuses. `make bundle`,
  `check-bundle-pinned.sh`, and the chart stamp then use those tags instead of
  the ones derived from the release tag.
- **CSI sidecar images:** the defaults are constants in
  `operator/internal/controllers/driver/sidecars.go`, and every one names a copy
  under `quay.io/simplyblock-io`, so an air-gapped cluster mirrors one registry
  namespace. No job makes the copy. Adding or moving a default takes three steps:
  someone with push rights to the quay.io organization copies the upstream image
  with `skopeo copy --all` (every architecture, upstream digest kept) into a public
  repository, `make -C operator check-sidecar-images` confirms that every default
  can be pulled, and the documentation repository lists the new image in
  `docs/kubernetes/installation/air-gap.md` and in the `ImageSetConfiguration` of
  `docs/kubernetes/installation/openshift.md`.

The chart's `version:` is the release trigger, `appVersion:` is `latest`, and the
component image tags live in `values.yaml`, so a new operator image needs both
the chart `values.yaml` tag and the chart `version:` bumped.
