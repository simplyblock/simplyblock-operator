<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH SPDX-License-Identifier:
  Apache-2.0
-->

# Design Document: The Image List

**Status:** Draft  
**Author:** Christoph Engelbert (noctarius)  
**Date:** 2026-12-08 (last updated 2026-12-10)  
**Test Plan:** [`tests/test-plan-image-list.md`](../tests/test-plan-image-list.md)

---

## Phasing Overview

| Phase                | Status  | What it delivers                                                                                                                                                                                                                                   | Sections |
|----------------------|---------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|
| **Phase 0** (§7)     | Planned | `atlas-lib/kube/served`, and every existing served-API question in the operator and in atlas-lib moved to it                                                                                                                                       | §7       |
| **Phase 1** (§4, §6) | Planned | The base file, shipped in the operator image, the resolver every controller asks, and its inspection subcommand. Tags resolve as they are written                                                                                                  | §4, §6   |
| **Phase 2** (§5)     | Planned | The seal job, which resolves every tag to a digest, the sealed file as the last layer of the operator image, and the forms generated from it                                                                                                       | §5, §14  |
| **Phase 3** (§8)     | Planned | Two ConfigMaps: `simplyblock-images`, written by the operator, and `simplyblock-image-overrides`, written by the installation                                                                                                                      | §8       |
| **Phase 4** (§14)    | Blocked | Signatures on every release image and on the sealed file, made by the unified release workflow with a key held in a key service, and verification policies generated from the list. Blocked by that workflow, which lives in a separate repository | §14      |

Each phase ships on its own. Phase 0 changes no behavior and gives Phase 1 the
question its `apiVersion` matcher asks. Phase 1 replaces the scattered defaults
with one file and one lookup, and changes no image any cluster runs. Phase 2
makes every default of a release a digest without touching the runtime. Phase 3
adds the cluster-side view and the override path, and depends on the resolver of
Phase 1 alone. Phase 4 follows the unified release workflow and changes no image
a cluster runs.

---

## Table of Contents

1. [Background](#1-background)
2. [Goals and Non-Goals](#2-goals-and-non-goals)
3. [Architecture Overview](#3-architecture-overview)
4. [The Base File](#4-the-base-file)
5. [Build, Seal, and Publication](#5-build-seal-and-publication)
6. [Resolution at Runtime](#6-resolution-at-runtime)
7. [Served APIs](#7-served-apis)
8. [The Image ConfigMaps](#8-the-image-configmaps)
9. [Controller Design](#9-controller-design)
10. [Configuration](#10-configuration)
11. [Failure Modes and Fallback](#11-failure-modes-and-fallback)
12. [Observability](#12-observability)
13. [Testing Strategy](#13-testing-strategy)
14. [Migration Strategy](#14-migration-strategy)
15. [Open Questions](#15-open-questions)

Appendices:

- [Appendix A: `images/list.go`](#appendix-a-imageslistgo)

---

## Overview

Every image the operator deploys is named once, in one file in the repository:
the base file, `images.yaml` at the repository root. An entry names one
component, such as `csi-provisioner`, and gives its default image and the
alternatives that replace the default on some clusters, or reject the component
there. An alternative is chosen by the environment the cluster runs (the
atlas-lib distribution), by the channel the operator was installed from (the
certified catalog of OpenShift), by an API version the cluster serves, or by a
combination of them.

An entry names its image by digest, or by a tag that the release resolves to a
digest. Images that simplyblock builds, in this repository or in another, have
no digest until their build pushes them, so their entries name a tag. A seal job
that runs after every build resolves each tag to the digest the registry holds
and writes the sealed file: the base file with every image pinned. The sealed
file replaces the base file in the released operator image, so an air-gapped
installation mirrors exactly what a release was tested with. The same file
generates the CSV's `relatedImages`, the chart's image defaults, and the release
assets an administrator mirrors from and the documentation lists.

At runtime a controller asks one resolver for an image by name, and gets back
the reference to deploy together with where it came from, its digest, and its
rollout policy:

```go
res, err := r.Images.Resolve(ctx, images.CSISnapshotter, images.For(driver))
container.Image = res.Image
```

The resolver picks the matching alternative and applies, from the highest
precedence down:

| Precedence | Source                                                                                                                        | Written by                   |
|------------|-------------------------------------------------------------------------------------------------------------------------------|------------------------------|
| 1          | A field on the object being reconciled                                                                                        | The object's owner           |
| 2          | `<namespace>.<cluster>-overrides.yaml` in the `simplyblock-image-overrides` ConfigMap, for an entry one `StorageCluster` runs | The installation             |
| 3          | The same key in the `simplyblock-images` ConfigMap                                                                            | A deployment document (§8.8) |
| 4          | `overrides.yaml` in the `simplyblock-image-overrides` ConfigMap                                                               | The installation             |
| 5          | The sealed file in the operator image                                                                                         | The release                  |
| 6          | The base file in the operator image, with an entry's `development` reference in place of its image (§4.2)                     | The development build        |

The first source that names the entry decides. The last two are one level in
practice: both are the file at `/etc/simplyblock/images.yaml`, which a release
image holds sealed and a development build's image holds as the base file. A
controller passes the object it reconciles, and the resolver reads the image
that object's spec sets through a function registered for its kind (§6.4). The
second and third levels apply to an entry of `scope: StorageCluster` only, and
let one storage cluster run a different image than another (§8.7). Matching runs
before all six, so an alternative that rejects the component holds against every
one of them (§4.3).

The operator records every image in use in its own ConfigMap,
`simplyblock-images`, under `resolved.yaml`: per entry, per `StorageCluster`,
and per object whose spec sets an image, each with where it came from. Beside
it, `defaults.yaml` records what the running release defaults to on this
cluster, which an upgraded operator compares its own release against to tell
what the release moved. That ConfigMap is the one place that states which images
a cluster runs, and it is computed from the same functions the controllers
deploy with.

---

## 1. Background

The operator learns the images it deploys from five places today, and no two of
them agree on a format:

- **Go constants.** The seven CSI sidecars and the csi-addons sidecar are
  constants in `operator/internal/controllers/driver/sidecars.go`, pinned by
  tag. The snapshotter is chosen among three of them by the
  `groupsnapshot.storage.k8s.io` version the cluster serves
  (`withGroupSnapshotAPI`), and on OpenShift four sidecars are Red Hat's builds,
  chosen by the distribution atlas-lib reports. That distribution is OpenShift
  on OKD too, and on a cluster whose pull secret holds no Red Hat credentials,
  where `registry.redhat.io` cannot be pulled from.
- **An embedded YAML file.**
  `operator/internal/prerequisites/related-images.yaml` lists the images of the
  prerequisites the operator installs where a cluster lacks them, pinned by
  digest and checked against the embedded manifests by
  `TestRelatedImagesMatchTheManifests`.
- **Environment variables.** `SB_OPERATOR_IMAGE`, `SB_NODEPROBE_IMAGE`,
  `SB_NUMA_PLUGIN_IMAGE`, and `SIMPLYBLOCK_REBALANCER_IMAGE`, rendered by the
  chart (`templates/simplyblock-operator.yaml`) or set by the CSV. The CSI
  plugin image (`spdkcsi`) is derived from `SB_OPERATOR_IMAGE` by replacing the
  repository, so a driver follows the operator that reconciles it.
- **The CSV.** The Makefile's `YQ_CSV_EXPR` writes `relatedImages` by hand
  (operator, control plane, SPDK, and rebalancer), separately from everything
  above. The control plane's and SPDK's tags derive from the release tag unless
  `release-images.env` pins them for an operator-only release.
- **Chart values.** `image.*` in
  `helm-charts/charts/simplyblock-operator/values.yaml` pins the control plane,
  the NUMA plugin, the snapshot controller, and the csi-addons controller by
  tag.

One rewrite applies across them: `SB_IMAGE_MIRROR_REGISTRY` moves the images the
control-plane install deploys to a mirror
(`TestImagesAreRewrittenToTheMirrorRegistry`).

Three consequences follow. A release cannot state the set of images it ships,
because the set is spread over code, two YAML files, a Makefile, and a chart. An
air-gapped installation cannot mirror by digest, because most defaults are tags,
and a mirror that maps digests only (OpenShift's `ImageDigestMirrorSet`) cannot
serve a tag. And the digests of the images this repository builds exist only
after the build, so no file written before the build can hold them.

The certified OpenShift catalog adds a fourth. An operator installed from it
runs the images certified for it, published under
`registry.connect.redhat.com/simplyblock`, and Red Hat's builds from
`registry.redhat.io`. Nothing in the operator knows which catalog installed it,
so nothing can choose between those images and the ones on `quay.io`.

---

## 2. Goals and Non-Goals

### Goals

- One file in the repository names every image the operator deploys, with its
  alternatives.
- Every default of a release is an exact digest, and the release states its
  complete image set in a form an air-gapped installation mirrors from.
- An alternative is chosen by environment, by installation channel, by served
  API version, or by a combination of them, and every combination resolves to
  exactly one image or to a rejection, checked before the release ships.
- An installation from the certified OpenShift catalog runs only images from
  `registry.connect.redhat.com` and `registry.redhat.io`, and every other
  installation runs none from either. A later certification program, such as
  Rancher's, is one more channel of the same kind.
- An entry for an image simplyblock builds names a tag, and the release pins its
  digest without a hand edit.
- A component the platform already provides is rejected there, and no override
  deploys it.
- A controller obtains an image by one call with a compile-time checked name.
- Whether the cluster serves a group, a group version, a resource, or a kind is
  answered by one atlas-lib package, for the operator and for atlas-lib itself.
- An installation overrides any image without rebuilding anything, and the
  override survives an operator upgrade.
- An installation overrides the image of a storage-plane component for one
  `StorageCluster` without affecting the others.
- An operator upgrade moves every image the installation did not override.
- Every image a cluster runs, and where it came from, is recorded in one
  ConfigMap: release defaults, alternatives, the overrides applied, and the
  images an object's spec sets.
- A change to the image of a storage-plane component never restarts a storage
  node by itself.

### Non-Goals

- **Rolling storage nodes onto a new SPDK image.** That is the rolling restart
  of [`design-release-upgrade.md`](design-release-upgrade.md) §5, which this
  design feeds and does not replace.
- **Choosing an image per CPU architecture.** Every entry is a
  multi-architecture manifest list, and the seal job checks that it is (§5.3).
- **Overriding one alternative of an entry.** An override replaces the entry on
  every environment and every API version.
- **Per-cluster overrides of an installation-wide component.** The CSI driver,
  the prerequisites, and the other workloads that serve every `StorageCluster`
  run one image.
- **Enforcing image signatures.** Admission that checks signatures is the
  cluster's. Phase 4 signs the images and generates the policies a cluster
  enforces them with (§14).

---

## 3. Architecture Overview

### 3.1 Release Pipeline

```
┌───────────────────────────────────────────────────────────────────────┐
│ repository root: images.yaml   (the base file)                        │
│   every entry names a digest, or a tag the seal resolves              │
└───────────────┬───────────────────────────────────────────────────────┘
                │ copied into the operator image (Phase 1)
                ▼
┌───────────────────────────┐ ┌──────────────┐ ┌───────────────────────┐
│ build-operator            │ │ build-csi    │ │ other repositories    │
│  operator + base file     │ │  spdkcsi     │ │  ultra, simplyblock   │
│  rebalancer :v26.4.0      │ │  :v26.4.0    │ │  :26.4.0              │
└─────────────┬─────────────┘ └──────┬───────┘ └──────┬────────────────┘
              └──────────────────────┼────────────────┘
                                     ▼
┌───────────────────────────────────────────────────────────────────────┐
│ seal                                                                  │
│  1. resolve every tag to its digest: the sealed file                  │
│  2. check: digests only, multi-arch, no ties, complete channels       │
│  3. FROM operator@<build digest> + COPY images.yaml (the sealed file) │
└───────────────┬───────────────────────────────────────────────────────┘
                ▼
        e2e against the sealed set
                │
                ▼
┌───────────────────────────────────────────────────────────────────────┐
│ publish: operator image · CSV relatedImages · chart image defaults ·  │
│          release assets images.yaml and images.txt                    │
└───────────────────────────────────────────────────────────────────────┘
```

### 3.2 Runtime

```
┌───────────────────────────────────────────────────────────────────────┐
│                     Kubernetes Control Plane                          │
│   ┌───────────────────────────────────────────────────────────────┐   │
│   │ images.Resolver                                               │   │
│   │  1. /etc/simplyblock/images.yaml: sealed, or the base file    │   │
│   │  2. match: distribution, channel, served APIs (cached)        │   │
│   │  3. spec image of the object passed with For                  │   │
│   │  4. per-cluster key, then overrides.yaml                      │   │
│   │  5. mirror rewrite                                            │   │
│   └──────────────┬──────────────────────────────┬─────────────────┘   │
│        Resolve(ctx, name)                  All(ctx)                   │
│   ┌──────────────▼─────────────┐   ┌────────────▼─────────────────┐   │
│   │ SimplyblockDriver, Control │   │ ImageListReconciler          │   │
│   │ Plane, prerequisites, ...  │   │  writes defaults.yaml,       │   │
│   │  + their own CR fields     │   │  and resolved.yaml           │   │
│   └────────────────────────────┘   └──────────────────────────────┘   │
│ ConfigMaps simplyblock-images: defaults, resolved, document keys      │
│            simplyblock-image-overrides: overrides, cluster keys       │
└───────────────────────────────────────────────────────────────────────┘
```

**The operator image itself is not in the list.** Helm or OLM names it when it
installs the operator, and the operator learns it from `SB_OPERATOR_IMAGE` as it
does today. The seal job could not record it anyway, because the sealed image is
the one being produced. Node-probe Jobs run the same image, which
`SB_NODEPROBE_IMAGE` names, so they are not in the list either: a probe runs the
release's own operator image on every channel.

**Served API versions come from atlas-lib.** The resolver asks
`atlas-lib/kube/served` (§7), which replaces the discovery and RESTMapper
helpers the operator and atlas-lib carry today.

---

## 4. The Base File

### 4.1 Format

```yaml
version: 1
channels:
  OpenShiftCertified:
    environment: OpenShift
    registries: [registry.connect.redhat.com, registry.redhat.io]
    mirror: false
images:
  csi-provisioner:
    image: quay.io/simplyblock-io/csi-provisioner:v5.1.0@sha256:…
    alternatives:
      - channel: OpenShiftCertified
        image: registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9@sha256:a98c…

  csi-snapshotter:
    image: quay.io/simplyblock-io/csi-snapshotter:v8.2.0@sha256:…
    alternatives:
      - apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        image: quay.io/simplyblock-io/csi-snapshotter:v8.4.0@sha256:…
      - apiVersion: groupsnapshot.storage.k8s.io/v1
        image: quay.io/simplyblock-io/csi-snapshotter:v8.7.0@sha256:…
      - channel: OpenShiftCertified
        apiVersion: groupsnapshot.storage.k8s.io/v1beta2
        image: registry.redhat.io/openshift4/ose-csi-external-snapshotter-rhel9@sha256:…
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-snapshotter

  spdkcsi:
    image: quay.io/simplyblock-io/spdkcsi:${release}
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/csi-driver

  ultra:
    image: quay.io/simplyblock-io/ultra:${version}
    rollout: Upgrade
    scope: StorageCluster
    repositories:
      OpenShiftCertified: registry.connect.redhat.com/simplyblock/storage-plane

  fdb-kubernetes-monitor:
    image: quay.io/simplyblock-io/fdb-kubernetes-monitor:7.3.63@sha256:3489…

  snapshot-controller:
    image: quay.io/simplyblock-io/snapshot-controller:v8.2.0@sha256:9dad…
    alternatives:
      - environment: OpenShift
        reject: true

  ebs-csi-provisioner:
    image: public.ecr.aws/csi-components/csi-provisioner:v6.4.0-eksbuild.2@sha256:f52a…
    environment: EKS
```

The key of an entry is its name. The name is the contract between the file, the
Go code, and the ConfigMaps, so renaming an entry is a breaking change for every
installation that overrides it.

`channels` declares every channel other than `Upstream`, the channel of an
installation from no catalog, with the distribution its program certifies for
and the registries its installations pull from (§4.3).

### 4.2 Entry Attributes

| Field          | Type                             | Default        | Description                                                                                                                     |
|----------------|----------------------------------|----------------|---------------------------------------------------------------------------------------------------------------------------------|
| `image`        | image reference                  | required       | The default image: `repo:tag@digest`, or `repo:tag`, which the seal resolves to a digest (§5.1)                                 |
| `alternatives` | list                             | empty          | Images that replace `image` where their matchers hold (§4.3)                                                                    |
| `rollout`      | `Auto`, `Upgrade`                | `Auto`         | `Upgrade` keeps a change to this entry from restarting anything until the upgrade operation moves it (§8.5)                     |
| `mirror`       | boolean                          | `true`         | Whether `SB_IMAGE_MIRROR_REGISTRY` rewrites the image. Also settable per alternative, and per channel (§4.3)                    |
| `environment`  | distribution                     | unset          | The entry is deployed only on this environment. A deployment condition, not an alternative                                      |
| `repositories` | map of channel to repository     | empty          | Under a channel it names, the repository every release image of the entry is pulled from, with its digest kept (§4.3)           |
| `scope`        | `Installation`, `StorageCluster` | `Installation` | `StorageCluster` marks an entry whose workloads belong to one `StorageCluster`, which a per-cluster override can replace (§8.7) |

A tag may hold one of two placeholders, which the seal substitutes before it
resolves the tag. `${release}` is the operator's release tag, such as `v26.4.0`,
for the images this repository builds. `${version}` is the release tag as the
control plane and SPDK images are tagged, such as `26.4.0`, without the `v` and
with a hotfix's dash written as a dot. An operator-only release that reuses an
earlier control plane or SPDK image writes that image's tag into its entry,
which replaces `release-images.env`. In a development build, a placeholder
resolves to the build's own development tag.

A development build runs the base file, and its placeholders name the
operator's branch as a tag. That tag exists for the images this repository
builds, which `${release}` moves to the operator image's registry and namespace,
and nowhere else: `ultra` and `simplyblock` come from other repositories, which
never build the operator's branch. Such an entry names a `development`
reference, the image a development build deploys where the entry's own image
applies:

```yaml
  ultra:
    image: quay.io/simplyblock-io/ultra:${version}
    development: registry.simplyblock.ai/ultra:main-latest
  simplyblock:
    image: quay.io/simplyblock-io/simplyblock:${version}
    development: registry.simplyblock.ai/simplyblock/simplyblock:main
```

Every repository pushes its branches to `registry.simplyblock.ai`, so a
development reference is on that registry and names the main branch's image,
each with the tag its repository's push workflow writes: ultra tags
`<branch>-latest` on the registry's root, sbcli tags `<branch>` under
`simplyblock/`. Validation refuses a development reference elsewhere or holding a
placeholder. The resolver takes it only from the base file, never from a sealed
one, and only where neither an alternative nor a declared channel's
`repositories` moves the entry, since a channel states the registries its
images come from. Overrides, keys, spec fields, and the ControlPlane's image
for `node-agent` and `spdk-proxy` all still decide above it, so one image can
still follow a feature branch. The third-party images name no development
reference: their pinned upstream images are as available to a development build
as to a release. Resolutions record the source as `Development`.

`scope: StorageCluster` fits an entry only where every workload running it
belongs to one `StorageCluster`. Five entries are such: `ultra`, `spdk-proxy`,
and `node-agent` run on the storage nodes of one cluster, and `talosctl` and
`rebalancer` run in that cluster's Jobs. The CSI sidecars, the plugin, and the
control plane (`simplyblock`) are `Installation`, since one of each serves every
cluster.

`spdk-proxy` runs the control plane's own image beside each node's SPDK
container, so its entry names the control plane's image and, like
`node-agent`, takes the image of the ControlPlane singleton in the operator's
namespace as its default below every override (§8.7). The proxy then always
speaks the control plane's version, and the control plane's
`status.defaultSpdkProxyImage` no longer decides. As for the node agent, the
list's own entry is never the proxy's image, since it moves with every operator
release: where no field, override, or ControlPlane names one, the node is not
started. A change of the ControlPlane's image wakes every storage node, and the
upgrade operation's gate waits until each node's desired proxy is the recorded
one before it restarts any.
`talosctl` has no default image in the repository: the node agent chooses its
own. Its entry is added once its image is named (§15, question 11), and until
then its spec field carries `+simplyblock:image=-`.

Every image the operator deploys has an entry with a default. The object store
gateway (`objectstore-gateway`) has none today: `ObjectStore.spec.image` is
required, because the field's comment holds the gateway to be released apart
from the operator. The gateway is built in this repository
(`gateway_build.yaml`), though not yet by the release workflow, so once the
release builds it the entry names it with `${release}`, as `spdkcsi` is named,
and until then pins a gateway build by tag. `ObjectStore.spec.image` becomes
optional, an override for one store. Relaxing a required field is a compatible
change for every stored object.

`environment` at the top level of an entry and `environment` inside an
alternative say different things. The first states where the component exists at
all (the AWS EBS CSI driver is installed only on EKS). The second states which
image a component that exists everywhere runs.

### 4.3 Alternatives and Matching

An alternative names one or more of three matchers:

- **`environment`** is an atlas-lib `inventory.Distribution` value (`OpenShift`,
  `Talos`, `EKS`, and the others), concluded once at operator startup.
- **`channel`** is the catalog the operator was installed from, as
  `SB_IMAGE_CHANNEL` states it. The certified bundle's CSV sets the variable to
  `OpenShiftCertified` on the operator's Deployment. Every other installation
  leaves it unset and is on `Upstream`: a Helm installation, an OKD
  installation, and an installation from any other bundle. The operator detects
  nothing: the bundle states the catalog it was built for.
- **`apiVersion`** is one group version, such as
  `groupsnapshot.storage.k8s.io/v1`. It holds when that version is the newest
  the cluster serves among the versions the entry's alternatives name for its
  group, whether a CRD or the API server provides it, as `served.NewestVersion`
  answers it (§7). The versions are ordered by Kubernetes version priority
  (`v1` before `v1beta2` before `v1beta1`). A cluster commonly serves several
  versions of one group at once, and a component is built against one of them,
  so the matcher names the version the component should talk to there. A
  built-in group version qualifies as much as a CRD, since what decides an image
  is the API the component talks to, not who installed it.
- **`resources`** narrows `apiVersion` to the versions at which the cluster
  serves every resource named, by its plural. A group serves a version as soon
  as one of its CRDs does, and a CRD an earlier release left behind is enough:
  a cluster keeping only `volumegroupsnapshotclasses` at `v1` serves
  `groupsnapshot.storage.k8s.io/v1`, while the snapshotter at that version
  finds no `VolumeGroupSnapshot` CRD and turns group snapshots off. A version
  serving only some of the resources is passed over, and the next older
  version the entry names is asked. Every alternative naming one `apiVersion`
  names the same resources, because whether a version is usable is one answer
  for the entry. `csi-snapshotter` and `snapshot-controller` carry the same
  versions and the same three resources, so the sidecar and the controller
  always run one external-snapshotter release, and the driver's group snapshot
  gate asks the same question (§7).

An alternative matches when every matcher it names holds. A matching rejection
wins outright. Otherwise, among the matching alternatives, the one naming more
matchers wins. Where none matches, `image` applies.

```
match(entry, cluster):
    candidates = [a for a in entry.alternatives if all(m holds for m in a.matchers)]
    if any(a.reject for a in candidates): return REJECTED
    if empty(candidates): return entry.image
    best = max(len(a.matchers) for a in candidates)
    winners = [a for a in candidates if len(a.matchers) == best]
    # validation (§4.4) guarantees len(winners) == 1
    return winners[0].image
```

For the snapshotter of §4.1 that resolves as:

| Cluster                                   | Matching alternatives               | Image                                                   |
|-------------------------------------------|-------------------------------------|---------------------------------------------------------|
| Vanilla, no group snapshot API            | none                                | `csi-snapshotter:v8.2.0`                                |
| Vanilla, `v1beta2`                        | `apiVersion v1beta2`                | `csi-snapshotter:v8.4.0`                                |
| Vanilla, `v1beta2` and `v1`               | `apiVersion v1`                     | `csi-snapshotter:v8.7.0`, because `v1` is the newest    |
| `OpenShiftCertified`, `v1beta2`           | `apiVersion v1beta2`, both matchers | Red Hat's build, because two matchers beat one          |
| `OpenShiftCertified`, `v1`                | `apiVersion v1`                     | `csi-snapshotter:v8.7.0`, from the certified repository |
| `OpenShiftCertified`, none served         | none                                | `csi-snapshotter:v8.2.0`, from the certified repository |
| OpenShift by Helm (`Upstream`), `v1beta2` | `apiVersion v1beta2`                | `csi-snapshotter:v8.4.0`                                |

An alternative names at most one `apiVersion`, because the image of every
component depends on one API group at most. Two alternatives naming different
versions of one group never both match, since only one version is the newest.

The shipped list keeps the upstream snapshotter on OpenShift, as the operator
does today (§1), because the snapshotter's release follows the served group
snapshot version. The Red Hat alternative above shows how two matchers resolve
against one.

#### Channels and Their Repositories

A channel names one certification program, on the platform it certifies for:
`OpenShiftCertified`, and later `RancherCertified` or another. Its declaration
states that platform as `environment`, the distribution the program's
installations run, which scopes the channel's completeness check (§4.4) and the
images its bundle lists (§5.4). It is one value
rather than a `Certified` channel combined with an `environment` matcher,
because each program publishes to its own registries under its own rules, so
what a channel decides is the set of registries, and two matchers would count
twice in the specificity of §4.3. `Upstream` is not named after an installer,
since a Rancher program installs by Helm and an uncertified catalog installs by
OLM, and both differ from what the `Upstream` channel pulls.

An image certified for a program is the same manifest list as the one on
`quay.io`, published to another repository. `repositories` states that
repository once per entry and channel. Under a channel it names, the resolver
moves the winning release image to the repository and keeps the digest, whether
the entry's default won or one of its alternatives did. An alternative that is
itself another vendor's build, such as Red Hat's `ose-csi-*` sidecars, names a
different image and is chosen by `channel` instead, and the resolver does not
move it. The repository applies to release images only: an override and a spec
image are deployed as written.

The moved image is not written as a `channel` alternative of its own, although
it could be. The alternative would repeat the digest, which for an image
simplyblock builds exists only after the seal. And it would compete in matching:
a `channel` alternative and an `apiVersion` alternative name one matcher each,
so the snapshotter would tie on every certified cluster that serves a group
snapshot version, and each `apiVersion` alternative would need a certified twin
naming both. Moving the repository after matching keeps the two decisions apart:
matching chooses the release image, and the channel chooses where it is pulled
from.

The four Red Hat sidecars are `channel: OpenShiftCertified` alternatives rather
than `environment: OpenShift` ones. The certified catalog's index is itself
served from `registry.redhat.io`, so an installation from it can pull from
there, or mirrored the catalog with `oc-mirror`, which copies the bundle's
`relatedImages`, the `ose-csi-*` images among them. OKD and an OpenShift
installation by Helm keep the upstream sidecars, which need no Red Hat
credential. The rejection of the snapshot controller stays an `environment:
OpenShift` alternative, because the platform runs its own however the operator
was installed.

A channel declared with `mirror: false` turns the mirror rewrite of §6.1 off for
every image resolved under it: release images, the images `repositories` moves,
overrides, and per-cluster keys. `OpenShiftCertified` is declared so. Every
image under it is on one of its registries (§4.4), which are the registries
`oc-mirror` copies and its `ImageDigestMirrorSet` redirects, so CRI-O already
pulls them from the mirror, and a name the operator rewrote would match no
mirror set. `SB_IMAGE_MIRROR_REGISTRY` set under such a channel is ignored, with
a warning at startup (§11). `Upstream` is not declared, and its images are
rewritten whenever the variable is set.

#### Rejection

An alternative with `reject: true` carries no image. Where it wins, the
component is not deployed. The snapshot controller of §4.1 is rejected on
OpenShift, which runs its own through the cluster storage operator. A rejecting
alternative that holds wins over every image alternative, however many matchers
that one names, so one `environment: OpenShift` rejection covers every
`apiVersion` alternative of the entry, and the tie check of §4.4 never counts
it against an image.

A rejection is final for the cluster. Neither `overrides.yaml` nor a per-cluster
key deploys a rejected component (§8.4). An object field does not either, since
a rejection states that the platform owns the component.

A rejection is a release decision about an environment, and it does not replace
the runtime checks a deploying component makes. The snapshot controller is a
prerequisite, and the prerequisites reconciler installs it only where the list
does not reject it and the cluster does not already serve `VolumeSnapshot`
(`Prerequisite.Present`).

A top-level `environment` and a rejection express inverse rules. The first
deploys an entry on one environment only (the EBS CSI driver on EKS), and the
second deploys it everywhere except where an alternative rejects it.

### 4.4 Validation

The base file is checked by a unit test on every change, before anything is
built:

- Every image, of an entry or of an alternative, names a tag. A placeholder is
  `${release}` or `${version}`, and appears in the tag only.
- Every alternative names at least one matcher, and no two alternatives of an
  entry name the same matchers.
- Every alternative carries either an image or `reject: true`, never both. A
  rejecting alternative sets no `mirror`.
- No entry is rejected in every combination of the tie check below. An entry
  meant for one environment only carries a top-level `environment`.
- **No tie, exhaustively.** For every entry, every combination of distribution
  (each `inventory.Distribution` value), channel (`Upstream` and each declared
  channel), and served state of each group the entry's alternatives name (no
  named version served, or one of them the newest served) resolves to one image
  or one rejection without two image-carrying winners of equal specificity. A
  rejection that holds settles the combination, so it ties with nothing.
- **No shadowed image.** An image alternative naming every matcher a rejection
  names, with the same values, holds only where the rejection holds and can
  never be chosen, so it is refused.
- **Channel completeness.** Under each declared channel, every entry that is
  deployed and not rejected resolves, on the channel's `environment` in every
  served state, to an image on one of the channel's `registries`: through a
  `channel` alternative or through `repositories`. Under `Upstream`, no
  combination on any distribution resolves to an image on a registry a declared
  channel lists. Every image simplyblock builds and every third-party image it
  re-hosts is certified, so under `OpenShiftCertified` each entry deployed on
  OpenShift either has a `channel` alternative naming a Red Hat image or carries
  `repositories`. An entry deployed only elsewhere, such as the EBS CSI driver,
  needs neither.
- The tag of `fdb-kubernetes-monitor` is the FoundationDB version the control
  plane writes into `FoundationDBCluster.spec.version` (§5.4).
- Every `channel` an alternative names and every key of `repositories` is
  `Upstream` or a declared channel.
- Every entry has a Go name constant, and every constant is used by a caller
  (§6.3).

The three dimensions are finite. Nine distributions, two channels, and, for the
snapshotter, the three states of `groupsnapshot.storage.k8s.io` (no named
version served, `v1beta2` the newest, or `v1` the newest) give fifty-four
combinations, so the test enumerates every one rather than sampling. A channel
on a distribution other than the one its program certifies for is enumerated
too, though no bundle produces it, because the check costs nothing and a matcher
that ignores the distribution must not tie there.

---

## 5. Build, Seal, and Publication

### 5.1 Tag Resolution

An image without a digest is resolved by the seal job: it substitutes the
placeholders of §4.2 and asks the registry for the digest the tag points at,
which for a multi-architecture image is the digest of the manifest list every
build pushes. The same rule serves an image this repository builds (`spdkcsi`,
`rebalancer`, `objectstore-gateway`), one another simplyblock repository builds
(`ultra`, `simplyblock`), and a third-party image an entry names by tag, so no
build job writes anything for the seal, and an image built elsewhere needs
nothing of its own repository's pipeline.

A tag can move. A release tag is pushed only by the release workflow, and a
rerun of a release rebuilds and pushes it again. The rerun's seal runs after the
rerun's own builds, so it resolves the digests they pushed, and the sealed file
and the images agree. Only two runs of one release tag at once could interleave
a push between another run's push and seal. The release workflow's concurrency
group per release tag queues every later run, which rules that out. After the
seal a moved tag changes nothing, since the sealed file holds the digest.

A build pushes the same manifest list to several registries (quay.io, ECR,
docker.io, and the internal registry), so the digest is the same in each. The
seal resolves against the repository the entry names, and a mirror or an
override that points elsewhere keeps the digest. The same holds for a channel's
repository: the certification publish copies the manifest list to
`registry.connect.redhat.com` unchanged, so one digest serves both. The
26.4.0-beta7 operator, CSI driver, control-plane, and storage-plane images carry
the same digest on quay.io and on `registry.connect.redhat.com`.

### 5.2 The Seal Job

The seal job (`image_list_seal.yaml`) runs after every build job of a release
(`repo_release.yaml`):

1. Resolve every image without a digest (§5.1) and write the sealed file: the
   base file with every image `repo:tag@digest`, and `release` set to the
   release tag, which marks the file as sealed.
2. Check the result (§5.3) and stop the release on any failure.
3. Build the released operator image as one more layer on the image
   `build-operator` pushed:

   ```dockerfile
   FROM quay.io/simplyblock-io/simplyblock-operator@sha256:<build digest>
   COPY images.yaml /etc/simplyblock/images.yaml
   ```

   The binary is not rebuilt or relinked. The layer replaces the base file
   `build-operator` copied to the same path, and nothing else. The sealed image
   is pushed by digest, checked to carry the sealed file, and only then tagged
   with the release tag in every repository the build image was pushed to, so
   the tag names the released image. A label records the build image's digest,
   and the build image keeps the tag `<release>-build`, so a rerun of the seal
   alone layers onto it again, not onto its own earlier output. The seal checks
   out the commit the build jobs built, so the sealed file is the base file of
   the binary below it.
4. Run the release end-to-end suite against the sealed operator image, so the
   digests a release is tested with are the digests it ships.

The job reads every registry the list names and pushes the released operator
image to four, so it needs these repository secrets:

| Secret                                                 | Used for                                                                                                                                                                                                                                     |
|--------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `QUAY_USERNAME`, `QUAY_PASSWORD`                       | Reading the list's images on quay.io, and pushing the released operator image there                                                                                                                                                          |
| `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN`                | Reading the list's images on Docker Hub without its anonymous rate limit, and pushing the released operator image there                                                                                                                      |
| `AWS_ACCESS_KEY_ID`, `AWS_SECRET_ACCESS_KEY`           | Pushing the released operator image to ECR Public                                                                                                                                                                                            |
| `INTERNAL_USERNAME`, `INTERNAL_PASSWORD`               | Pushing the released operator image to registry.simplyblock.ai                                                                                                                                                                               |
| `REDHAT_REGISTRY_USERNAME`, `REDHAT_REGISTRY_PASSWORD` | Reading the certified channel's Red Hat sidecars on registry.redhat.io, which serves only a logged-in client. A registry service account from the Red Hat Customer Portal (terms-based registry), which can pull and nothing else, is enough |

The first four pairs are the ones the build jobs already use. The workflow's
own `GITHUB_TOKEN` attaches `images.yaml` and `images.txt` to the release.

### 5.3 Seal Checks

The seal job refuses to produce an image in three cases:

- A tag does not resolve, or a placeholder remains.
- An image given with a digest names a digest the registry does not hold.
- A digest is not a manifest list covering `linux/amd64` and `linux/arm64`.

The seal does not check that a digest `repositories` moves is published in that
repository. Every image, the operator image and the bundle included, is
certified and published after the release is cut, so the copies do not exist yet
when the seal runs. The bundle's certification finds a related image that is not
published.

### 5.4 Publication

The sealed file is published in five forms, all generated, none edited by hand:

| Form                                                 | Read by                                                                              | Generated by                          |
|------------------------------------------------------|--------------------------------------------------------------------------------------|---------------------------------------|
| `/etc/simplyblock/images.yaml` in the operator image | The resolver (§6)                                                                    | The seal job                          |
| Release asset `images.yaml`                          | The documentation, which renders a release's image table from it, and any other tool | The seal job: the sealed file itself  |
| The CSV's `relatedImages`                            | `oc-mirror` and OLM                                                                  | `make bundle`, from the sealed file   |
| The chart's `image.*` defaults                       | Helm, for the images the chart writes itself (control plane, snapshot controller)    | Chart packaging, from the sealed file |
| Release asset `images.txt`                           | An administrator mirroring with `skopeo` or `crane`                                  | The seal job                          |

The sealed file states every image with its tag and digest, its alternatives and
their matchers, and its channel repositories, so the documentation shows which
image runs where without a second source. `images.txt` lists every image of
every entry and alternative, the copies each channel's repositories hold of the
images that channel resolves to on its environment, and the released operator
image, one `repo@digest` per line, so one file serves every installation. The
seal writes it without the operator image, which is built after the seal from
the sealed file, and the seal job adds that image's digest once it is pushed.

The CSV's `relatedImages` list what resolves on the channel's `environment`
for the channel the bundle states, in every served state: for the certified bundle, the images on
`registry.connect.redhat.com` and the `ose-csi-*` builds on
`registry.redhat.io`, and nothing on `quay.io`. No entry whose top-level
`environment` names another distribution is listed, and no default an OpenShift
alternative rejects in every served state. A disconnected OpenShift cluster that
mirrors the bundle with `oc-mirror` therefore holds every image it runs, and
nothing it never runs.

The certified bundle names the operator image as
`registry.connect.redhat.com/simplyblock/simplyblock-operator`, at the digest it
carries on quay.io, so its CSV names no image on quay.io at all. The csi-addons
controller, which the chart renders, is not an entry of the list, so the chart
keeps its default as written.

Each related image is written as `repo@digest`, and its `name` carries the entry
and the tag a reader looks for, such as `csi-snapshotter-v8.4.0`. Tools built on
`containers/image`, which `oc-mirror` and `skopeo` are, have refused a reference
holding both a tag and a digest, so the readable part goes into the field no
tool resolves.

The FoundationDB processes are the one workload the operator does not give a
whole reference. The FoundationDB operator builds their image from
`mainContainer.imageConfigs` as `<baseImage>:<tag>`, or as
`<baseImage>:<version><tagSuffix>` when no `tag` is set, and refuses an image in
the pod template that holds a colon. Neither field is validated or parsed, so
the colon it inserts can be the one inside the digest. The control-plane
reconciler writes the `fdb-kubernetes-monitor` entry's repository, after the
mirror rewrite, with `@sha256` appended as `baseImage`, the database version as
`version`, and the digest's hex part as `tag`. The processes then run
`repo@sha256:…` and are pulled by their digest like every other image. Where the
resolution has no digest, as in a development build or for an override without
one, the reconciler writes the bare repository as `baseImage` and the image's
tag as `tag`, and the processes pull by tag. The entry's tag is the database
version, which a validation rule checks against the version the control plane
writes (§4.4).

During a version change the FoundationDB operator needs the image of the version
that runs as well as the new one. The reconciler keeps the pinned
`imageConfigs` entry the previous release wrote for the running version, read
from the live `FoundationDBCluster`, beside the new release's, so every version
the processes run is pulled by digest. A disconnected installation upgrades by
mirroring the new release's `images.txt` beside the previous release's, which
already holds the running version's digest.

A development build's image carries the base file. The resolver then deploys
each image as the base file writes it, with a placeholder resolved to the tag
of `SB_OPERATOR_IMAGE`, and an image named by tag alone is pulled by tag. An
image naming `${release}` also takes the registry and namespace of
`SB_OPERATOR_IMAGE`, since a development build pushes the operator and the
images built beside it to one registry, which is not the release's. An
operator image naming no registry or no tag leaves those images unresolved
rather than guessed.


### 5.5 Third-Party Images on the Certified Channel

Red Hat certifies a CSI driver only when the operator that deploys it and every
image it references are certified and published. A certified image passes
`preflight`:

- **Base image:** UBI or RHEL (`BasedOnUbi`).
- **Labels:** `name`, `vendor`, `version`, `release`, `summary`, `description`,
  and `maintainer`.
- **Licenses:** the license texts under `/licenses`.
- **User:** it runs as a user other than root.
- **Scan:** it passes Red Hat's vulnerability scan.

A layer added over an upstream image keeps the upstream base, so labels and
license files alone cannot make a copy pass. Every third-party image the
certified channel runs is therefore rebuilt from source on UBI.

The rebuild is limited to the images an OpenShift installation actually runs.
An image Red Hat builds is used as Red Hat publishes it: the four `ose-csi-*`
sidecars of §4.3. An image an entry rejects on OpenShift, such as the snapshot
controller, is not rebuilt. Neither is an image whose component OpenShift
provides itself or an operator in the certified catalog installs.

**Each image is built from a fork of its upstream repository** in the
`simplyblock` GitHub organization, pinned to the upstream release the list
names. A fork changes nothing but the build:

- **Base:** the runtime stage moves to UBI minimal of the same major version.
- **Labels:** the certification labels, with simplyblock as the vendor.
- **Licenses:** the upstream license, and the licenses of what the image
  bundles, under `/licenses`.
- **CI:** a workflow builds `linux/amd64` and `linux/arm64` on native runners,
  runs `preflight` on both, and pushes the manifest list to
  `quay.io/simplyblock-io/<name>`. The certification publish copies it to
  `registry.connect.redhat.com/simplyblock/<name>` at the same digest (§5.1).
  `images.yaml` names that digest.

The fork's history stays upstream's, so a new upstream release merges in, and
the build changes stay a short diff on top.

The FoundationDB images come first, since the control plane runs them on every
installation:

| Image                     | Fork                                  | Upstream build                                                                       | Upstream runtime base  |
|---------------------------|---------------------------------------|--------------------------------------------------------------------------------------|------------------------|
| `fdb-kubernetes-monitor`  | `simplyblock/foundationdb`            | `apple/foundationdb`, `packaging/docker/Dockerfile`, target `fdb-kubernetes-monitor` | Rocky Linux 10 minimal |
| `fdb-kubernetes-operator` | `simplyblock/fdb-kubernetes-operator` | `FoundationDB/fdb-kubernetes-operator`, `Dockerfile`                                 | Rocky Linux 9 minimal  |
| `foundationdb-exporter`   | `simplyblock/foundationdb-exporter`   | `aikoven/foundationdb-exporter`, `exporter/Dockerfile`                               | `node:24` (Debian)     |

The monitor and the operator already build for both architectures upstream.
The exporter does not: its image installs the `amd64` client package and a
7.1 client library that FoundationDB publishes for x86_64 only. Its fork
installs the client package of the database version the control plane runs
for each architecture (`foundationdb-clients_<version>-1_aarch64.deb` on ARM64),
and drops the 7.1 library, which serves only clusters running 7.1.

The remaining third-party images the certified channel names are
`csi-snapshotter`, `csi-external-health-monitor-controller`,
`csi-addons-k8s-sidecar`, `prometheus`, `prometheus-operator`,
`prometheus-config-reloader`, the four cert-manager images,
`numa-resource-plugin`, `local-path-provisioner`, and `busybox`. Which of them
an OpenShift installation runs is open (§15, question 12). The ones it runs
follow the FoundationDB images' pattern.

---

## 6. Resolution at Runtime

### 6.1 The Resolver

The resolver lives in `operator/internal/images` and is created once in
`cmd/main.go`, then injected into every controller that deploys an image:

```go
// Resolve returns the resolution of an entry of scope Installation: an image
// the spec of an object passed with For sets, else the installation's
// override, else the release's matching alternative or default, moved to the
// entry's repository for the installation's channel, and rewritten to the
// mirror registry where the entry allows it.
//
// It fails with ErrRejected when the matching alternative rejects the entry on
// this cluster, which tells the caller not to deploy the component. Otherwise
// it fails when the served API versions the entry's alternatives depend on
// cannot be read, and when For names a kind the SpecSource table does not
// declare (§6.4).
func (r *Resolver) Resolve(ctx context.Context, name Name, opts ...Option) (Resolution, error)

// ResolveForCluster is Resolve for an entry of scope StorageCluster, on the
// named StorageCluster: that cluster's override applies between the spec
// images and overrides.yaml.
func (r *Resolver) ResolveForCluster(ctx context.Context, cluster client.ObjectKey, name ClusterScoped, opts ...Option) (Resolution, error)

// All resolves every entry deployed on this cluster's environment, every
// per-cluster resolution, and every image an object's spec sets, for the
// ConfigMap (§8). It is Inspect with an empty query (§6.6).
func (r *Resolver) All(ctx context.Context, c client.Reader) (Resolutions, error)
```

`Resolve` performs, in order:

1. Look up the entry in the file at `SB_IMAGE_LIST`, read once at startup: the
   sealed file in a release image, the base file in a development build's.
2. Ask for the newest served version of each group the entry's alternatives
   name, only when one names an `apiVersion`, and match by §4.3 against them,
   the distribution, and the channel. A rejection returns `ErrRejected`, before any override is read.
3. With `For(obj)`, return the image the object's spec sets for the entry, when
   it sets one (§6.4).
4. Otherwise, for `ResolveForCluster`, return the override from the cluster's
   `<namespace>.<cluster>-overrides.yaml` when one names the entry, the
   installation's before the deployment document's (§8.7). Otherwise, for either
   call, return the override from `overrides.yaml` when one names the entry. An
   override is rewritten to the mirror registry where the entry allows it.
5. Otherwise, take the matched image. Where the entry's `repositories` name the
   installation's channel, move it to that repository with its digest, unless a
   `channel` alternative chose it. Then rewrite it to the mirror registry unless
   the installation's channel, the entry, or the chosen alternative says
   `mirror: false`.

### 6.2 The Resolution

`Resolve` returns a `Resolution` (Appendix A), the same type `resolved.yaml`
records, so what a controller deploys and what `simplyblock-images` shows are
one value:

| Field        | Content                                                                                                                                                       |
|--------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `Image`      | The reference to put in a pod spec, rewritten to the mirror                                                                                                   |
| `Unmirrored` | The reference before the mirror rewrite, equal to `Image` where none applied                                                                                  |
| `Digest`     | The manifest list's digest. Empty for an image named by tag alone, in the base file or in an override                                                         |
| `From`       | Where the image came from: `Spec`, `ClusterOverride`, `Override`, `ControlPlane`, `Alternative`, or `Default`                                                 |
| `Match`      | The matchers of the winning alternative, such as `channel=OpenShiftCertified`, when `From` is `Alternative`                                                   |
| `Rollout`    | The entry's `rollout`                                                                                                                                         |
| `Rejected`   | Set only in the records, `defaults.yaml` and `resolved.yaml`. `Resolve` returns `ErrRejected` instead, so a caller never holds a rejected `Resolution` (§6.5) |
| `Pending`    | Set only in `resolved.yaml`, by `ImageListReconciler` (§8.5)                                                                                                  |

Two questions compare resolutions, and they compare different things.
`SameImage` asks whether two resolutions name the same content: their digests
are equal where both carry one, and their references otherwise. Pending (§8.5)
and the upgrade comparison (§8.3) ask it. `SamePullReference` asks whether a
workload's pod template has to change: the repository, including its registry,
and the digest are equal, and a tag beside a digest is ignored. A deploying
controller asks it, so `repo:tag@sha256:a` and `repo@sha256:a` roll nothing and
emit no `ImageChanged`, while the same digest moved to another registry or
repository rolls the workload, whose pods would otherwise keep pulling from the
old location.

`Unmirrored` is logged beside `Image` when a pull fails, so a disconnected
cluster's failure names both the mirror and the source.

Rejection is an error rather than a field because a caller that forgets a field
deploys an empty image, which a Deployment's pod template accepts. A forgotten
error check fails the reconcile instead.

Matching runs before the overrides, so that a rejection holds against them. An
overridden entry with an `apiVersion` alternative therefore asks for the served
versions too, which the cache answers.

The distribution and the channel are fixed at startup. Served API versions come
from the shared `served.Cache` of §7.3, which keeps an answer for two minutes,
so a cluster that gains `groupsnapshot.storage.k8s.io/v1` is seen within one
driver resync.

### 6.3 Names

`go generate` reads the base file and writes one constant per entry into
`operator/internal/images/names.go`, typed by the entry's scope:

```go
const (
	CSIProvisioner Name = "csi-provisioner"
	CSISnapshotter Name = "csi-snapshotter"
	SPDKCSI        Name = "spdkcsi"
	// ...
)

const (
	Ultra      ClusterScoped = "ultra"
	NodeAgent  ClusterScoped = "node-agent"
	Rebalancer ClusterScoped = "rebalancer"
)
```

A misspelled name is a compile error, and so is resolving an entry of `scope:
StorageCluster` without naming the cluster: `Resolve` takes a `Name`,
`ResolveForCluster` a `ClusterScoped`. CI fails on a diff between the base file
and the generated constants, as it does for every other generated file.

`ClusterScoped` is declared as `Name`, so its constants convert
(`Name(images.Ultra)`). The `SpecSource` table and the records key every entry
by `Name`, which lets one map hold entries of both scopes.

### 6.4 Spec Images

Several CRDs let their object name an image for itself, such as
`SimplyblockDriver.spec.sidecarImages.snapshotter`. Such a field wins over every
other source, because it belongs to that object and not to the installation.
Each controller reads its field today and falls back to its own default, in code
of this shape (`driver/sidecars.go`):

```go
if d.Spec.SidecarImages.Snapshotter == "" {
	switch version {
	case "v1":
		c.Image = snapshotterImageV1
	case "v1beta2":
		c.Image = snapshotterImageV1beta2
	// ...
	}
} else {
	c.Image = string(d.Spec.SidecarImages.Snapshotter)
}
```

With the list, the controller hands its object to the resolver instead, and the
resolver reads the field. `images.For(d)` names `d`, the `SimplyblockDriver`
being reconciled, as an object whose spec may name the entry's image. When it
does, that image wins:

```go
res, err := r.Images.Resolve(ctx, images.CSISnapshotter, images.For(d))
```

`For` keeps the precedence of the Overview in one function: the resolver applies
level 1 as it applies levels 2 to 5, rather than each controller putting its own
level 1 in front of the resolver. The record follows from the same declaration,
since `ImageListReconciler` reads the same fields, so `resolved.yaml` shows
every image an object's spec sets. These are the fields, by kind:

| Kind                | Field                                                             | Entry                 |
|---------------------|-------------------------------------------------------------------|-----------------------|
| `SimplyblockDriver` | `spec.image`                                                      | `spdkcsi`             |
| `SimplyblockDriver` | `spec.sidecarImages.*`                                            | The seven sidecars    |
| `SimplyblockDriver` | `spec.pnfs.mds.image`                                             | `pnfs-mds`            |
| `ControlPlane`      | `spec.source.local.image`                                         | `simplyblock`         |
| `StorageCluster`    | `spec.storageNodes.image`                                         | `node-agent`          |
| `StorageCluster`    | `spec.storageNodes.spdkImage`, `spec.storageNodes.spdkProxyImage` | `ultra`, `spdk-proxy` |
| `StorageCluster`    | `spec.storageNodes.talosctlImage`                                 | `talosctl`            |
| `StorageCluster`    | `spec.volumeMigrationSettings.rebalancerImage`                    | `rebalancer`          |
| `StorageNode`       | `spec.config.spdkImage`, `spec.config.spdkProxyImage`             | `ultra`, `spdk-proxy` |
| `ObjectStore`       | `spec.image`, optional from Phase 1 (§4.2)                        | `objectstore-gateway` |

The talosctl field carries `+simplyblock:image=-` until the list holds its
entry (§4.2), so the table maps it to nothing yet.

The control plane's own image is `simplyblock` resolved for the `ControlPlane`:
`spec.source.local.image` where the spec names one, which is optional, else an
override, else the release's or the development build's default. The control
plane controller records the result in `status.image` at the first install and
builds every workload from that record, so a changed resolution is pending
rather than rolled (§8.5). A `ControlPlaneOps` `Upgrade` moves the record: to
`spec.upgrade.image` where the operation names one, else to the resolution, and
it rewrites `spec.source.local.image` only where the spec names an image. The
operation records its target when it starts (`status.upgradeImage`), so an
override edited while it runs does not change it. A fresh install writes no
image into the spec, so an override decides. An upgrade of the chart renders
the image an existing `ControlPlane` has, so it never drops one.

That running image is also the default of the storage node agent and the SPDK
proxy: a node agent runs the `ControlPlane`'s `status.image`, or a managed
control plane's `spec.source.managed.storageNodeImage`, where its cluster names
no image. That default sits below every key and override rather
than among the spec images, so `managed.storageNodeImage` carries
`+simplyblock:image=-`, and the node agent resolves it as described below.

Which field sets which entry is declared on the field itself, by a marker beside
the kubebuilder markers:

```go
type SidecarImages struct {
	// Snapshotter overrides the csi-snapshotter image.
	// +simplyblock:image=csi-snapshotter
	// +optional
	Snapshotter crdtypes.ImageReference `json:"snapshotter,omitempty"`
	// ...
}
```

A generator in `operator/hack/fieldmarkers`, which already turns the
`+simplyblock:` markers into CRD annotations and admission code, writes
`operator/internal/images/zz_generated.spec.go` from them: one `SpecSource` per
kind that carries a marked field, reached through every struct the kind embeds.
A marker naming an entry the base file does not have fails generation.

```go
// Code generated by fieldmarkers. DO NOT EDIT.

// SpecSource declares the image fields of one kind.
type SpecSource struct {
	// NewList returns an empty list of the kind, for ImageListReconciler.
	NewList func() client.ObjectList
	// Images returns the images the object's spec sets, by entry. An entry
	// the spec leaves empty is absent.
	Images func(obj client.Object) map[Name]string
}

var specSources = map[schema.GroupKind]SpecSource{
	{Group: v1alpha2.GroupName, Kind: "SimplyblockDriver"}: {
		NewList: func() client.ObjectList { return &v1alpha2.SimplyblockDriverList{} },
		Images: func(obj client.Object) map[Name]string {
			o := obj.(*v1alpha2.SimplyblockDriver).Spec.SidecarImages
			return nonEmpty(map[Name]string{
				CSIProvisioner: string(o.Provisioner),
				CSISnapshotter: string(o.Snapshotter),
				// ...
			})
		},
	},
	// ControlPlane, StorageCluster, StorageNode, ObjectStore
}
```

Several `For` options apply in order, and the first object whose spec sets the
entry wins. A storage node resolves `ultra` for its cluster:

```go
res, err := r.Images.ResolveForCluster(ctx, client.ObjectKeyFromObject(cluster),
	images.Ultra, images.For(node), images.For(cluster))
```

The node's `spec.config.spdkImage` beats the cluster's
`spec.storageNodes.spdkImage`, and both beat the cluster's key, as §8.7 orders
them.

The node agent resolves `node-agent` with `For(cluster)` and
`DefaultFrom(controlPlane)`. `DefaultFrom` replaces the list's default with the
control plane's image, reported as `From: ControlPlane`, and keeps every level
above it, which gives this order from the highest precedence down.

1. `StorageCluster.spec.storageNodes.image`
2. The installation's per-cluster key
3. The deployment document's per-cluster key
4. `overrides.yaml`
5. The image the control plane runs (`status.image`) or `source.managed.storageNodeImage`
6. The list's entry

A node agent therefore follows the control plane's release unless a field, a
key, or an override pins it, and a deployment document's `nodeAgent` slot takes
effect through its key whatever control plane the cluster runs.

`ImageListReconciler` lists every kind in the table, calls the same `Images`
function on each object, and records the result under `objects` in
`resolved.yaml` (§8.1). The deploy path and the record are computed from one
declaration, and the record holds no state of its own, so an operator restart
writes it identically.

A spec image is deployed as written: the mirror rewrite does not apply, since
the object's owner chose the reference, and the entry's `Rollout` is kept. `For`
with an object of a kind the table does not declare fails `Resolve`, since that
is a missing declaration rather than an object without a field.

A marker may name several entries, separated by commas, for a field whose image
two entries run.

The generator keeps the table complete. It fails on a `Spec` field whose JSON
name ends in `image` or `images` and that carries no marker, so an image field
added to a CRD is recorded from the start, and CI fails on a diff between the
markers and the generated file, as it does for every other generated file. A
field that is not a source carries `+simplyblock:image=-`, which two kinds of
field carry. The `DeploymentImages` block of a deployment document reaches a
cluster only through the expansion, which records it (§8.8). And
`ControlPlaneOps.spec.upgrade.image` is the input of a one-time operation, which
writes it to the `ControlPlane`'s `status.image` when it succeeds, and to its
spec where the spec names an image, so the `ControlPlane` records it. Status fields such as `StorageCluster.status.defaultSpdkImage`
report what runs and are not sources.

### 6.5 Rejection in Callers

A caller deploying an entry that can be rejected checks for the rejection first
and deploys nothing. A spec image cannot change that, since matching runs first
(§6.1):

```go
res, err := r.Images.Resolve(ctx, images.SnapshotController)
if errors.Is(err, images.ErrRejected) {
	return nil // the platform provides the component
}
```

A caller that does not check treats `ErrRejected` as a failure, so its reconcile
fails and requeues with the error in its condition. A missed check fails loudly
and never deploys the component.

### 6.6 Inspection

`resolved.yaml` states what the cluster runs. What it would run under a change
not yet made is answered by `Inspect`, which resolves with a query layered over
the live sources and writes nothing:

```go
// Inspect resolves every entry as All does, with the query's objects and
// overrides layered over the live ones. It writes nothing and changes no
// state, so it answers what a change would deploy before the change is made.
func (r *Resolver) Inspect(ctx context.Context, c client.Reader, q Query) (Resolutions, error)
```

`Query` (Appendix A) carries objects, which replace a live object of the same
kind, namespace, and name or add one that does not exist, and overrides, which
replace the entries they name in `overrides.yaml` or in a cluster's key. A query
also selects what is returned: one cluster, one object, or everything. `All` is
`Inspect` with an empty query, so the inspection and the record cannot disagree.

The operator binary exposes `Inspect` as a subcommand, run in the operator's pod
so that it reads the sealed file of the running release, the live ConfigMap, and
the live objects with the operator's own service account:

```bash
kubectl -n simplyblock exec deploy/simplyblock-operator -- /manager images resolve \
  --cluster storage/production \
  --override csi-provisioner=registry.example.com/csi-provisioner:v6.2.0@sha256:… \
  --cluster-override storage/production:ultra=quay.io/simplyblock-io/ultra:26.4.1@sha256:…

kubectl -n simplyblock exec -i deploy/simplyblock-operator -- /manager images resolve \
  --object-file - < storagecluster.yaml
```

| Subcommand       | Reads                                                                                                      | Answers                                                                                                                                                                                                                                    |
|------------------|------------------------------------------------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `images resolve` | The live cluster, with `--override`, `--cluster-override`, `--object`, and `--object-file` layered over it | Every image with its source, as `resolved.yaml` records it, or as a table. `--cluster` and `--object` narrow the output to one cluster or one object                                                                                       |
| `images check`   | The ConfigMap's override keys, or a file given with `--file`                                               | The outcome of §8.4 for each override. Exits non-zero when §8.4 ignores any override, so a pipeline checks an override before applying it                                                                                                  |
| `images list`    | The sealed file alone, with `--environment`, `--channel`, and `--served`                                   | What the release deploys on a stated environment and set of served group versions, without a cluster. It runs from the operator image directly (`podman run --entrypoint /manager`), which prepares a mirror before an installation exists |

The per-cluster view (`--cluster`, `--cluster-override`, and the query's
`Cluster` and `ClusterOverrides`), `images check`, and pending arrive with the
per-cluster keys and `ImageListReconciler` (Phase 3). `images resolve` then
computes pending (§8.5) as `ImageListReconciler` does. A
rejected entry is listed as rejected, and an override the query layers in is
validated by §8.4 like a live one, so an ignored override shows as ignored
rather than as applied.

The subcommand needs `pods/exec` in the operator's namespace. A process started
there runs with the operator's service account, so the subcommand is for an
administrator who can already act as the operator, and it adds no permission of
its own.

---

## 7. Served APIs

The `apiVersion` matcher of §4.3 asks whether the cluster serves a group
version. The operator asks that question, and four others like it, in seven
places today, and atlas-lib asks two of them in its inventory package. Each
place has its own helper. One atlas-lib package, `atlas-lib/kube/served`,
answers all five questions, and the resolver and every existing caller use it.
It lands before Phase 1, as Phase 0.

### 7.1 Questions and Call Sites

| Question                                                  | Call sites today                                                                                                                                                               | Mechanism  |
|-----------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|
| Is a group served?                                        | `serverHasGroup` in `operator/cmd/main.go` (the TLS provider check), `serverGroups` in `atlas-lib/inventory/environment.go` (the distribution)                                 | Discovery  |
| Is a group version served, and which is newest?           | `DiscoveredSnapshotAPI` in `operator/internal/controllers/driver/discovery.go` (`snapshot.storage.k8s.io/v1`, the `groupsnapshot.storage.k8s.io` versions, a two-minute cache) | Discovery  |
| Is a resource of a group version served?                  | `serverHasResource` in `operator/cmd/main.go` (ManifestWork, Ramen's VolumeReplicationGroup, CDI's StorageProfile), `kindServed` in `atlas-lib/inventory/netattach.go`         | Discovery  |
| Is a kind served at a version?                            | `Prerequisite.Present` in `operator/internal/prerequisites`, `servedPrometheusKinds` in `operator/internal/controllers/controlplane/prometheus_migration.go`                   | RESTMapper |
| At which version, and with which scope, is a kind served? | `get` in `operator/internal/groupsnapshot`, `address` in `operator/internal/upgrade/discover/release.go` (reads the scope)                                                     | RESTMapper |

The CSI driver asks none of these.

A resource question and a group version question differ in substance. Open
Cluster Management serves `work.open-cluster-management.io/v1` on the hub and on
every managed cluster, and only the hub lists `manifestworks` in it. A managed
cluster lists `appliedmanifestworks` alone, so asking for the group version
registers a controller whose watch never syncs.

The two mechanisms answer different callers. Discovery reads the API server's
discovery document and needs no manager, which is what `cmd/main.go` has before
it decides which controllers to register, and what atlas-lib's inventory has
outside any manager. The RESTMapper answers by kind through the manager's
mapper, which a reconciler already holds.

Roughly fifteen callers test `meta.IsNoMatchError` on the error of a `Get` or a
`List`. They classify the outcome of a read of a kind that is not installed, and
ask nothing before reading, so they stay as they are. `multus.KindNotServed` is
one of them.

### 7.2 The Package

```go
// Package served answers whether a cluster serves an API group, a group
// version, a resource, or a kind, from the discovery document or a RESTMapper.
//
// An answer of "not served" comes only from the API server saying so: a
// NotFound from discovery, a NoMatch from the mapper. Every other error is
// returned, so a caller never concludes from a server it could not reach.
package served

// Groups lists the API groups the server registers, by name.
func Groups(ctx context.Context, d discovery.ServerGroupsInterface) ([]string, error)

// GroupServed reports whether the server registers the group.
func GroupServed(ctx context.Context, d discovery.ServerGroupsInterface, group string) (bool, error)

// GroupVersionServed reports whether the server serves the group version.
func GroupVersionServed(ctx context.Context, d discovery.ServerResourcesInterface, gv schema.GroupVersion) (bool, error)

// ResourceServed reports whether the group version lists the resource. A
// group version that is served without the resource reports false.
func ResourceServed(ctx context.Context, d discovery.ServerResourcesInterface, gvr schema.GroupVersionResource) (bool, error)

// NewestVersion returns the first of versions, in the caller's order of
// preference, that the server serves for group, or the empty string when it
// serves none of them.
func NewestVersion(ctx context.Context, d discovery.ServerResourcesInterface, group string, versions ...string) (string, error)

// KindServed reports whether the mapper maps the kind at its version.
func KindServed(m meta.RESTMapper, gvk schema.GroupVersionKind) (bool, error)

// KindMapping returns the mapping of the kind at the first of versions the
// mapper serves, which carries the version and the scope, or nil when it
// serves none of them.
func KindMapping(m meta.RESTMapper, gk schema.GroupKind, versions ...string) (*meta.RESTMapping, error)
```

The discovery functions take the narrow client-go interfaces, so a test passes
the fake discovery client and nothing more. Their discovery calls take no
context, so each function checks the context before it calls. `NewestVersion`
stops at the first error, because a version it cannot read may be newer than the
next one the cluster serves.

The functions cache nothing. The RESTMapper functions rely on the manager's
mapper, which caches by itself.

### 7.3 The Cache

Discovery answers are cached by `served.Cache`, which offers the discovery
functions of §7.2 as methods:

```go
// Cache answers the discovery questions of this package from answers at most
// TTL old. An error is never cached.
type Cache struct {
	Discovery discovery.DiscoveryInterface
	TTL       time.Duration
	// unexported: one answer and its time per question, a mutex, a clock
}
```

Each question is cached under its own key: the function and its arguments. The
TTL is two minutes, the window `DiscoveredSnapshotAPI` uses today, which is
shorter than the driver's resync. One `Cache` is created in `cmd/main.go` and
shared by the resolver and every reconciler that asks, so one question is one
request per window for the whole operator.

`cmd/main.go`'s startup questions go to the uncached functions, since each is
asked once.

### 7.4 Callers After the Move

| Today                                                  | After                                                                                                                                                                                                                                                                |
|--------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `serverHasGroup`, `serverHasResource` in `cmd/main.go` | `served.GroupServed`, `served.ResourceServed`. Both helpers and their getter interfaces are deleted                                                                                                                                                                  |
| `serverGroups`, `kindServed` in `atlas-lib/inventory`  | `served.Groups`, `served.ResourceServed`                                                                                                                                                                                                                             |
| `DiscoveredSnapshotAPI` in the driver controller       | The `SnapshotAPI` interface stays as the driver's seam. Its implementation is `Cache.GroupVersionServed` for `snapshot.storage.k8s.io/v1` and `Cache.NewestVersionServing` over `groupsnapshot.Versions` and `groupsnapshot.Resources`, and its own cache is deleted |
| `groupsnapshot.get`, `address` in `upgrade/discover`   | `served.KindMapping`                                                                                                                                                                                                                                                 |
| `Prerequisite.Present`, `servedPrometheusKinds`        | `served.KindServed`. `servedPrometheusKinds` keeps its per-reconcile map                                                                                                                                                                                             |

The resolver's `apiVersion` matcher is `Cache.NewestVersion`, asked with the
versions the entry's alternatives name for the group, in version priority
order. Where the alternatives name `resources` for the version it answers,
`Cache.ResourceServed` is asked for each, and a version missing one is passed
over for the next. `Cache.NewestVersionServing` is the same question asked in
one call, for a caller that knows its resources, such as the driver's group
snapshot gate. The tie check of §4.4 enumerates the served states of a group as the
answers of that one function, so the check and the runtime read the same
question.

---

## 8. The Image ConfigMaps

### 8.1 Shape

Two ConfigMaps in the operator's namespace, split by who writes them. The
operator writes `simplyblock-images`: `defaults.yaml`, `resolved.yaml`, and the
per-cluster keys a deployment document writes through the expansion (§8.8). The
installation writes `simplyblock-image-overrides`: `overrides.yaml` and one key
per `StorageCluster` it overrides. Helm renders the second and never touches the
first, so no object has two writers:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: simplyblock-images
  namespace: simplyblock
  labels:
    app.kubernetes.io/managed-by: simplyblock-operator
data:
  defaults.yaml: |
    release: v26.4.0
    environment: OpenShift
    channel: OpenShiftCertified
    images:
      csi-provisioner:
        image: registry.redhat.io/openshift4/ose-csi-external-provisioner-rhel9@sha256:a98c…
        digest: sha256:a98c…
        from: Alternative
        match: channel=OpenShiftCertified
      snapshot-controller:
        rejected: true
        from: Alternative
        match: environment=OpenShift
      ultra:
        image: registry.connect.redhat.com/simplyblock/storage-plane@sha256:…
        unmirrored: registry.connect.redhat.com/simplyblock/storage-plane@sha256:…
        digest: sha256:…
        from: Default
        rollout: Upgrade
      # ... every entry deployed on this environment
  resolved.yaml: |
    release: v26.4.0
    images:
      # ... every entry, as defaults.yaml, with overrides.yaml applied
    clusters:
      storage/production:
        ultra:
          image: quay.io/simplyblock-io/ultra:26.4.1@sha256:…
          digest: sha256:…
          from: ClusterOverride
          rollout: Upgrade
          pending: true
    objects:
      SimplyblockDriver/simplyblock/simplyblock:
        csi-provisioner:
          image: registry.example.com/csi-provisioner:v9.9.9
          from: Spec
  storage.production-overrides.yaml: |
    writtenBy: ClusterDeploymentConfig/storage/production
    images:
      ultra: quay.io/simplyblock-io/ultra:26.4.1@sha256:…
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: simplyblock-image-overrides
  namespace: simplyblock
data:
  overrides.yaml: |
    images:
      csi-provisioner: registry.example.com/csi-provisioner:v5.3.0@sha256:…
  storage.staging-overrides.yaml: |
    images:
      ultra: quay.io/simplyblock-io/ultra:26.4.1@sha256:…
```

| Key                                    | ConfigMap                     | Owner                                                               | Content                                                                                                                                                                              |
|----------------------------------------|-------------------------------|---------------------------------------------------------------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `defaults.yaml`                        | `simplyblock-images`          | The operator                                                        | The release's defaults with the alternatives matched for this cluster: environment and served API versions applied, no override and no spec image. Carries the release that wrote it |
| `resolved.yaml`                        | `simplyblock-images`          | The operator                                                        | Every image in use, with its source: the installation's resolution of each entry, per-cluster resolutions, and the images objects' specs set                                         |
| `<namespace>.<cluster>-overrides.yaml` | `simplyblock-images`          | The deployment document named in `writtenBy`, through the expansion | Images a deployment document states for the `StorageCluster` it deploys (§8.8)                                                                                                       |
| `overrides.yaml`                       | `simplyblock-image-overrides` | The installation                                                    | Images that replace an entry, by name                                                                                                                                                |
| `<namespace>.<cluster>-overrides.yaml` | `simplyblock-image-overrides` | The installation                                                    | Images that replace an entry of `scope: StorageCluster` for that one `StorageCluster`, by name (§8.7)                                                                                |

The two operator keys answer different questions. `defaults.yaml` states what
the running release defaults to on this cluster, and is the record an upgraded
operator compares its own release against (§8.3). `resolved.yaml` states what
the cluster runs. Its `clusters` map lists, per `StorageCluster`, only the
entries whose image differs from the installation's, and its `objects` map
lists, per object, the entries its spec sets an image for.

`resolved.yaml` is rewritten whenever the operator starts, whenever a served API
version an entry depends on changes, whenever an override changes, whenever an
object of a kind in the `SpecSource` table changes its spec images or is
deleted, whenever what a `rollout: Upgrade` entry's workloads report running
changes (§8.5), and whenever someone edits the key. `defaults.yaml` is rewritten
at startup after the comparison of §8.3, and whenever a served API version an
entry depends on changes. An edit to either is reverted.

### 8.2 Creation

The operator creates `simplyblock-images` when it does not exist, and recreates
it when it is deleted. A deleted document key comes back at the expansion's next
reconcile of its document.

The operator never creates `simplyblock-image-overrides`, with one exception.
Without it no override applies, and deleting it returns every cluster to the
release defaults. The exception is the first start after an upgrade into Phase
3: when one of the environment variables of §10 is set and the ConfigMap does
not exist, the operator creates it with those images in `overrides.yaml`, so an
installation that set one keeps it (§14). Helm renders the ConfigMap before the
operator starts, so the chart's own ConfigMap is never one the operator created.

### 8.3 Upgrades

`overrides.yaml` and the per-cluster keys hold only what someone chose, so they
survive an operator upgrade unchanged. Every image nobody chose moves with the
release.

At startup, before writing either key, `ImageListReconciler` reads
`defaults.yaml`. Where the key is absent, as on a new installation or on the
first start of Phase 3, there is nothing to compare: the reconciler writes both
keys and emits no `ImageDefaultChanged`. When the key's `release` differs from
the operator's own, the previous operator wrote it, and the reconciler compares:

1. It matches its own sealed file against this cluster, as `defaults.yaml` was
   matched, and compares the two entry by entry by digest. The result is the set
   of entries the release moved. An entry in only one of the two is reported as
   added or removed by the same event, and is otherwise handled as a moved
   entry.
2. It resolves with its own release (`All`), and for each moved entry looks at
   what decides the image now: once for the installation's resolution, and for
   an entry of `scope: StorageCluster` once per `StorageCluster`, since one
   cluster's key can decide where another's does not. The `resolved.yaml` the
   previous operator wrote is not consulted.
   - **The release decides it** (`from: Default` or `Alternative`) and the entry
     is `rollout: Auto`. Its workloads roll through their ordinary reconciles,
     and an `ImageDefaultChanged` event names the old and the new image.
   - **The release decides it** and the entry is `rollout: Upgrade`. Nothing
     restarts. The entry becomes pending (§8.5) and waits for the cluster's
     upgrade operation, which an `ImageDefaultChanged` event reports.
   - **An override or a spec image decides it.** Nothing changes, and
     `ImageDefaultChanged` says the default moved under the override, so an
     administrator sees that the override now pins an older image.

   One event is emitted per entry, naming the clusters where each case holds.
3. It writes the new `defaults.yaml`, then `resolved.yaml`.

A crash before step 3 repeats the comparison at the next start, and every action
of step 2 is idempotent. A crash after it loses only the events. Whether an
entry is pending never depends on the comparison, since it is computed from the
resolved digest and the digest the workloads report (§8.5). The comparison
explains why an image moved, and decides nothing about restarts.

### 8.4 Validation of Overrides

`overrides.yaml` and every per-cluster key are user input and are validated
entry by entry:

| Override                                                                                                                       | Result                                                                                             |
|--------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------|
| Names an entry, valid reference, digest                                                                                        | Applied                                                                                            |
| Valid reference without a digest                                                                                               | Applied, with a warning event, since a mirror that maps digests cannot serve it                    |
| Names no entry                                                                                                                 | Ignored, with a warning event                                                                      |
| Reference that does not parse                                                                                                  | Ignored, with a warning event. The release default applies                                         |
| The key is not valid YAML                                                                                                      | Every override ignored, with a warning event. The release defaults apply                           |
| Names an entry rejected on this cluster (§4.3)                                                                                 | Ignored, with a warning event. The component stays undeployed                                      |
| A per-cluster key names an entry of `scope: Installation`                                                                      | Ignored, with a warning event. The installation's resolution applies                               |
| A per-cluster key names a `StorageCluster` that does not exist                                                                 | Kept and unused, with a warning event. It applies once a cluster of that namespace and name exists |
| A key of `simplyblock-image-overrides` that is neither `overrides.yaml` nor of the form `<namespace>.<cluster>-overrides.yaml` | Ignored, with a warning event                                                                      |

`writtenBy` is not an override and is not validated as one. It names the
deployment document that owns the key (§8.8), and the resolver ignores it.

An invalid override never stops resolution. The operator keeps reconciling with
the release defaults, and the events and the operator's condition say which
override was ignored.

### 8.5 What a Change Rolls

The ConfigMap is watched. A change to `overrides.yaml`, or a new release after
an upgrade, re-resolves every entry and reconciles the objects that deploy the
entries whose image changed. A change to a per-cluster key re-resolves that
cluster's entries alone, and reconciles only that cluster's objects. For an
entry with `rollout: Auto` that is an ordinary rollout of its Deployment,
DaemonSet, or StatefulSet.

An entry with `rollout: Upgrade` restarts nothing. Its new image becomes the
image the next upgrade operation moves the storage plane onto
([`design-release-upgrade.md`](design-release-upgrade.md) §5), and until then
`resolved.yaml` records it as pending:

```yaml
      ultra:
        image: quay.io/simplyblock-io/ultra:26.4.0@sha256:…
        digest: sha256:…
        from: Override
        rollout: Upgrade
        pending: true
```

`ImageListReconciler` sets `pending` on an entry of `rollout: Upgrade` whose
resolution is not the same image (`SameImage`, §6.2) as the one its workloads
run. For `ultra` and `spdk-proxy` that is `StorageNode.status.spdkImage` and
`spdkProxyImage`, which the control plane reports, of the nodes that state no
image of their own. For `simplyblock` it is the image the pod templates of the
control plane's Deployments request (webappapi, tasks, monitoring, and admin
control), counted only once the rollout of that template is complete: every
replica updated, ready, and available. They are compared with the ControlPlane's
own resolution, its spec's image where `resolved.yaml` records one under
`objects`, and the installation's otherwise, and `pending` is set on that
resolution: the installation's default does not decide for a ControlPlane whose
spec names its image, since nothing deploys it there. The image
ID a container runtime
reports for a running pod is not read, because it may name a platform manifest
or an image configuration rather than the manifest list the release pins. The
comparison is by digest where both sides carry one, and by reference otherwise,
so an override without a digest is pending until the workloads run that
reference. An entry of `rollout: Auto` is never pending: a
difference there is a rollout in progress, which its workload's status reports.
A controller deploying an entry of `rollout: Upgrade` reads `Rollout` from the
resolution and never rolls on a changed `Image`: it records the image as the
desired one, and the upgrade operation applies it.

For `ultra` the record is each node's `status.desiredSpdkImage`, which every
restart carries. `node-agent` is the exception: the storage-node DaemonSet
rolls a new image itself, one pod at a time, as it rolls every other change of
its template, so the node agent is never recorded as pending. Applying a new
agent image in the upgrade operation's walk instead is open (§15, question
13).

`simplyblock`, `ultra`, `spdk-proxy`, and `node-agent` carry `rollout: Upgrade`.
A per-cluster override of `ultra`, `spdk-proxy`, or `node-agent` is pending for
its cluster, and waits for that cluster's upgrade operation, so `resolved.yaml`
records it under `clusters` as in §8.1. `simplyblock` is installation-wide and
has no per-cluster override.

### 8.6 Installation Overrides

Helm renders `simplyblock-image-overrides` from chart values: `overrides.yaml`
from `images.overrides`, and one per-cluster key per entry of
`images.clusterOverrides`, which is keyed by `<namespace>/<cluster>`.

The chart values that set an image before Phase 3, `image.numaResource` and
`image.rebalancer`, are translated by the chart: where one differs from the
chart's default, the template renders it into `overrides.yaml` as the override
of `numa-plugin` or `rebalancer`, unless `images.overrides` names that entry. An
installation that pinned one of them keeps its pin across the upgrade into Phase
3, although Helm creates the ConfigMap before the operator starts and the
operator's own migration (§8.2) never runs for it.

An OLM installation ships no ConfigMap in its bundle, because OLM replaces a bundle's
objects on every upgrade and would discard the installation's overrides. The
administrator creates `simplyblock-image-overrides` when there is something to
override.

### 8.7 Per-Cluster Overrides

A key named `<namespace>.<cluster>-overrides.yaml` overrides entries for the
`StorageCluster` of that namespace and name, in the same format as
`overrides.yaml`. It applies above `overrides.yaml` and below a field on the
object being reconciled. The installation's key in `simplyblock-image-overrides`
decides before a deployment document's key in `simplyblock-images`. For `ultra`
the order is:

1. `StorageNode.spec.config.spdkImage`
2. `StorageCluster.spec.storageNodes.spdkImage`
3. The installation's per-cluster key
4. The deployment document's per-cluster key
5. `overrides.yaml`
6. The list's entry: the sealed file, or the base file
7. `StorageCluster.status.defaultSpdkImage`, the control plane's default

This extends the chain of
[`design-release-upgrade.md`](design-release-upgrade.md) §5.1, whose third
source, the control plane's default, moves below the list. The list always holds
an `ultra` image, so the control plane's default no longer decides once the list
is in place. An upgrade of the control plane alone therefore leaves the storage
nodes on their image, and the release that ships a control plane moves them,
through its `ultra` entry. `spdk-proxy` resolves the same way from the proxy
fields, with the ControlPlane's image in place of `defaultSpdkProxyImage`
(§4.2).

A cluster stating `spec.storageNodes.spdkImage` or `spdkProxyImage` runs that
image by its own choice, so its nodes make neither entry pending.

A storage node starts on these images. The node-add call carries the resolved
`ultra` and `spdk-proxy`, so the control plane never picks a default of its
own, and a node is current from its first reading. A node added while a change
is pending starts on the pending image, since `resolved.yaml` is the only
record of what the operator deploys; the cluster runs both images until its
upgrade operation restarts the older nodes.

The list's entry takes this place in Phase 3, with the per-cluster keys. In
Phases 1 and 2 it sits below `status.defaultSpdkImage`, which keeps deciding
where no field names an image, so those phases change no image a storage node
runs (§14).

The namespace is part of the key because `StorageCluster` is namespaced, and two
clusters of one name in two namespaces are independent. The key is parsed
without ambiguity: a namespace is a DNS label and has no dot, so the first dot
ends it, and the suffix `-overrides.yaml` ends the cluster's name. A namespace
and a `StorageCluster` name are at most 63 characters each, so a key is at most
142 characters, inside the 253 a ConfigMap key allows.

Only entries of `scope: StorageCluster` can be overridden per cluster. Every
other entry runs in a workload that serves all clusters at once, so there is no
single cluster whose image it could take.

A per-cluster key outlives its cluster. The operator never deletes one, since
the installation owns it, and a `StorageCluster` created again under the same
namespace and name picks it up. While no such cluster exists, the key is
reported as unused (§8.4).

### 8.8 Deployment Documents

A `ClusterDeploymentConfig` states the images of the cluster it deploys in
`spec.images`. Its `spdk`, `spdkProxy`, `nodeAgent`, and `talosctl` slots are
one decision for the whole cluster, so the expansion records them as one: it
writes them into the cluster's key in `simplyblock-images` as `ultra`,
`spdk-proxy`, `node-agent`, and `talosctl`, with `writtenBy` naming the
document. It leaves `spec.config.spdkImage` and `spec.config.spdkProxyImage` of
every `StorageNode` it creates empty, and `spec.storageNodes.image` and
`talosctlImage` of the `StorageCluster` too. Those fields stay for an
installation that sets them by hand, and decide above every key. The pull
policies of the two slots still land on the nodes, since the list carries images
and not pull policies.

The record is then one per-cluster override, under `clusters` in `resolved.yaml`
with `from: ClusterOverride`, and it behaves like every other choice an
installation makes. It survives operator upgrades, and the comparison of §8.3
reports the release's default moving under it. A change to it is pending until
the cluster's upgrade operation walks the nodes, which is the job the per-node
fields did for the expansion before. The four slots are `scope: StorageCluster`
entries, so they behave alike.

The expansion owns a key only by `writtenBy`:

| The cluster's keys                                                                                                      | The expansion                                                                                                                                                                          |
|-------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| Neither ConfigMap has one                                                                                               | Creates its key with the document's images and `writtenBy`                                                                                                                             |
| Its key in `simplyblock-images`, and `writtenBy` names this document                                                    | Rewrites the entries from the document                                                                                                                                                 |
| The installation's key in `simplyblock-image-overrides`, or a key whose `writtenBy` is absent or names another document | Writes nothing when that key already states the document's images, and otherwise refuses, with an `ImageOverrideConflict` warning event on the document and the conflict in its status |

A document that states no slot writes nothing, and so does a growth document
whose slots match the key. A growth document whose slots differ from a key
another document wrote is the conflict above: the nodes it adds would run one
image and the cluster's other nodes another.

The key outlives the document, as every per-cluster key outlives its cluster.
Deleting the document leaves the images the cluster runs unchanged.

The `DeploymentImages` type is exempt from the API scan of §6.4 wherever it
appears (`ClusterDeploymentConfig`, `OperatorOps`, and `StretchedCluster`),
because what it states reaches a cluster only through the expansion, and the
expansion records it in the key.

---

## 9. Controller Design

### 9.1 Location

| Component            | Path                                                                    |
|----------------------|-------------------------------------------------------------------------|
| Base file            | `images.yaml` at the repository root                                    |
| Types and parsing    | `operator/internal/images/list.go` (Appendix A)                         |
| Matching             | `operator/internal/images/match.go`                                     |
| Resolver             | `operator/internal/images/resolver.go`                                  |
| Generated names      | `operator/internal/images/names.go`                                     |
| Generated spec table | `operator/internal/images/zz_generated.spec.go`, from the field markers |
| ConfigMap reconciler | `operator/internal/controllers/imagelist/imagelist_controller.go`       |
| Seal tool            | `operator/cmd/simplyblock-seal-images`, `internal/images/seal`          |
| Served-API questions | `atlas-lib/kube/served` (§7)                                            |
| Inspection command   | `operator/cmd/images.go`, the `images` subcommand of `/manager` (§6.6)  |

The base file sits at the repository root, not beside the package that parses
it. It lists the images of every component in the repository and of ultra, not
only the operator's. The operator image is built with the repository root as its
context, and the seal job and the documentation read the file from there. Only
the tests of `operator/internal/images` reach across the module boundary for it,
through one helper that holds the relative path.

The seal tool is a Go command that imports `operator/internal/images`, so the
tag resolution, the checks, and the matching are the resolver's own code. The
registry client lives in `operator/internal/images/seal`, which the manager
binary does not import, so the operator never reaches a registry. The tool
reads registry credentials from the Docker configuration that `docker login`
writes.

### 9.2 Reconciliation Trigger

`ImageListReconciler` runs once at startup, which is when it compares the
previous release's `defaults.yaml` with its own (§8.3). It watches both
ConfigMaps, filtered by name and namespace. It also requeues every two minutes,
the cache window of the served API versions, so `resolved.yaml` follows a
cluster that gains or loses a group version an entry depends on. It watches
`StorageCluster` creation and deletion too, which changes the `clusters` map of
`resolved.yaml` and whether a per-cluster key is in use, and every kind in the
`SpecSource` table (§6.4), filtered to spec changes, which changes the `objects`
map. It watches `StorageNode` filtered to changes of `status.spdkImage` and
`status.spdkProxyImage`, which clear or set pending (§8.5). The Deployments and
the DaemonSet of `simplyblock` and `node-agent` are not watched: pending for
them follows their rollout within the two-minute requeue.

The controllers that deploy images learn of a change through the resolver. Each
watches both ConfigMaps with a mapping to the objects it owns, so a change
enqueues them, and each reconcile resolves its images anew. The watch passes an
update that changes `overrides.yaml` or a per-cluster key, and the creation or
deletion of a ConfigMap that holds either, which is how the installation's first
overrides arrive and how deleting `simplyblock-image-overrides` returns every
cluster to the release defaults (§8.2). The operator's own writes of
`defaults.yaml` and `resolved.yaml` enqueue nothing.
The mapping of a controller that reconciles per `StorageCluster` enqueues only
the cluster a changed per-cluster key names, and every cluster when
`overrides.yaml` changes.

### 9.3 Concurrency

The resolver is safe for concurrent use. It reads `overrides.yaml` and the
per-cluster keys from the informer cache, never from the API server per call, so
a reconcile never waits on a request to resolve an image. `ImageListReconciler`
runs at a concurrency of one, since one object is reconciled.

### 9.4 RBAC

No new rules. The operator's ClusterRole already grants `create`, `get`, `list`,
`patch`, `update`, and `watch` on `configmaps`.

---

## 10. Configuration

| Setting                                | Where                                   | Default                        | Description                                                                                                           |
|----------------------------------------|-----------------------------------------|--------------------------------|-----------------------------------------------------------------------------------------------------------------------|
| `overrides.yaml`                       | `simplyblock-image-overrides` ConfigMap | empty                          | Image overrides by entry name. Reconfigurable at runtime (§8.5)                                                       |
| `images.overrides`                     | Chart values                            | `{}`                           | Rendered into `overrides.yaml` (§8.6)                                                                                 |
| `<namespace>.<cluster>-overrides.yaml` | `simplyblock-image-overrides` ConfigMap | absent                         | Image overrides for one `StorageCluster`, by entry name. Reconfigurable at runtime (§8.7)                             |
| `images.clusterOverrides`              | Chart values                            | `{}`                           | Keyed by `<namespace>/<cluster>`, each rendered into that cluster's key (§8.6)                                        |
| `SB_IMAGE_MIRROR_REGISTRY`             | Operator environment                    | unset                          | Mirror registry the resolver rewrites to (§6.1). Ignored under a channel declared with `mirror: false` (§4.3)         |
| `SB_IMAGE_CHANNEL`                     | Operator environment                    | `Upstream`                     | `OpenShiftCertified` in the certified bundle's CSV, unset everywhere else (§4.3)                                      |
| `SB_IMAGE_LIST`                        | Operator environment                    | `/etc/simplyblock/images.yaml` | Path of the image list: the sealed file, or the base file. `make run` sets it to `images.yaml` at the repository root |

`SB_NUMA_PLUGIN_IMAGE`, `SIMPLYBLOCK_REBALANCER_IMAGE`, and the CSI plugin image
derived from `SB_OPERATOR_IMAGE` become entries of the list, and the two an
installation sets explicitly become overrides on the way (§14).
`SB_OPERATOR_IMAGE` and `SB_NODEPROBE_IMAGE` stay, because the operator image,
which node probes run too, is not in the list (§3.2).

---

## 11. Failure Modes and Fallback

| Failure                                                                         | Detection                                             | Behavior                                                                                                                                     |
|---------------------------------------------------------------------------------|-------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------|
| A release image carries the base file instead of the sealed file                | Startup, release version and no `release` in the file | The operator logs and reports it and resolves from the base file. Images named by tag are pulled by tag                                      |
| No file at `SB_IMAGE_LIST`                                                      | Startup                                               | The operator exits, because an image without its list is a broken build                                                                      |
| The sealed file does not parse                                                  | Startup                                               | The operator exits, because a release image with a broken list is a broken release                                                           |
| `SB_IMAGE_CHANNEL` names a channel the file does not declare                    | Startup                                               | The operator exits, because the bundle that set it is broken, and resolving without the channel would deploy images the bundle does not list |
| `SB_IMAGE_MIRROR_REGISTRY` is set under a channel declared with `mirror: false` | Startup                                               | The variable is ignored, with a log line and an `ImageMirrorIgnored` warning event. The node's mirror set serves the images (§4.3)           |
| Served API versions cannot be read                                              | `Resolve` returns the error                           | The reconcile fails and requeues. No image is guessed                                                                                        |
| `overrides.yaml` is invalid                                                     | Parsing per entry (§8.4)                              | The invalid entry is ignored, with an event. The release default applies                                                                     |
| `simplyblock-images` is deleted                                                 | Watch                                                 | Recreated, and each document key is rewritten at its document's next reconcile (§8.2)                                                        |
| `simplyblock-image-overrides` is deleted                                        | Watch                                                 | No override applies. The release defaults return (§8.2)                                                                                      |
| `defaults.yaml` or `resolved.yaml` is edited                                    | Watch                                                 | Reverted                                                                                                                                     |
| An override names a `rollout: Upgrade` entry                                    | Resolution                                            | Recorded as pending (§8.5). Nothing restarts                                                                                                 |
| A caller does not check `ErrRejected`                                           | `Resolve` returns it                                  | The reconcile fails and requeues with the error in its condition. The component is not deployed (§6.5)                                       |
| A deployment document's images differ from a cluster key it does not own        | Expansion (§8.8)                                      | Nothing written, with an event on the document and the conflict in its status. The key applies                                               |
| The operator crashes during the upgrade comparison                              | Next startup (§8.3)                                   | The comparison repeats. Only events can be lost                                                                                              |
| A per-cluster key names no existing `StorageCluster`                            | Watch of the ConfigMaps and of `StorageCluster`       | Kept and unused, with an event. Applies when the cluster exists (§8.7)                                                                       |
| A per-cluster key names an `Installation` entry                                 | Parsing per entry (§8.4)                              | Ignored, with an event. The installation's resolution applies                                                                                |

---

## 12. Observability

The operator emits no event and exports no metric about images today. Both
tables are new.

### Kubernetes Events

An event about an override lands on `simplyblock-image-overrides`, the object an
administrator edits, so the outcome of an edit is where the edit was made. Every
other event lands on `simplyblock-images`, which outlives every workload whose
image it records. `ImageOverrideConflict` lands on the deployment document whose
images were refused, since that document is what has to change.

An operator upgrade reports a moved default once, with `ImageDefaultChanged`.
`ImageChanged` and `ImageChangePending` report every other change while one
release runs: an override, a served group version, or a spec image.

| Event                                                                                                                                                                                 | Type    | Reason                  |
|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|---------|-------------------------|
| An override was ignored because it names no entry, does not parse, names an entry rejected on this cluster, names an `Installation` entry in a per-cluster key, or the key is invalid | Warning | ImageOverrideIgnored    |
| A per-cluster key names a `StorageCluster` that does not exist                                                                                                                        | Warning | ImageOverrideUnused     |
| An override names an image without a digest, which a mirror that maps digests cannot serve                                                                                            | Warning | ImageOverrideUnpinned   |
| An entry's image changed within one release and the workloads that run it are rolling                                                                                                 | Normal  | ImageChanged            |
| An entry's image changed within one release and waits for the upgrade operation, because it is `rollout: Upgrade`                                                                     | Normal  | ImageChangePending      |
| The operator runs a release version with the base file instead of the sealed file and pulls images named by tag by their tag                                                          | Warning | ImageListUnsealed       |
| `defaults.yaml` or `resolved.yaml` was edited and has been rewritten                                                                                                                  | Normal  | ImageResolutionRestored |
| An operator upgrade moved an entry's default, naming the old and new image and whether the workloads roll, wait for the upgrade operation, or keep an override                        | Normal  | ImageDefaultChanged     |
| A deployment document's images conflict with a cluster key another owner wrote                                                                                                        | Warning | ImageOverrideConflict   |
| `SB_IMAGE_MIRROR_REGISTRY` is set under a channel declared with `mirror: false`, and is ignored                                                                                       | Warning | ImageMirrorIgnored      |
| The first start of Phase 3 kept a node or cluster image field that differs from the deployment document, or moved nothing because the nodes disagree                                  | Warning | ImageFieldKept          |

### Prometheus Metrics

| Metric                                       | Labels                                       | Description                                                                                                                                                                                                                                                                                                          |
|----------------------------------------------|----------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `simplyblock_images_info`                    | `name`, `cluster`, `object`, `image`, `from` | One series per entry, value 1, naming the resolved image and where it came from. `from` is the `Source` value. A rejected entry has an empty `image`. `cluster` is `<namespace>/<name>` for a per-cluster resolution and empty otherwise. `object` is `<Kind>/<namespace>/<name>` for an image an object's spec sets |
| `simplyblock_images_overrides_ignored_count` | none                                         | The number of overrides currently ignored                                                                                                                                                                                                                                                                            |
| `simplyblock_images_pending_state`           | `name`, `cluster`                            | 1 while a `rollout: Upgrade` entry waits for the upgrade operation, per cluster for a per-cluster override                                                                                                                                                                                                           |
| `simplyblock_images_sealed_state`            | none                                         | 1 when the resolver reads a sealed file, 0 when it reads the base file                                                                                                                                                                                                                                               |

`simplyblock_images_overrides_ignored_count` above zero is the alert for an override
an administrator believes is in force and is not. `simplyblock_images_sealed_state` at
zero on a release is the alert for an operator that pulls by tag and fails on
the first air-gapped node. `simplyblock_images_pending_state` that stays at one is an
upgrade nobody started.

---

## 13. Testing Strategy

The full scenario matrix, coverage status, and hand-off test concepts are in
[`tests/test-plan-image-list.md`](../tests/test-plan-image-list.md).

- **Unit:** the base file's validation with the exhaustive tie check, matching
  across every distribution and served state, rejection, the precedence chain
  with spec images and per-cluster keys, the generated `SpecSource` table
  against the field markers, override validation entry by entry, the seal tool's
  tag resolution and checks against a fixture registry, and the generated names
  against the file. `Inspect` against `All`, and each subcommand's output and
  exit status. The `served` package's answers against a fake discovery client
  and a static RESTMapper, its cache, and a scan that no discovery call remains
  outside it.
- **Integration:** the ConfigMap reconciler against `envtest`: creation,
  recreation, reverted edits, the watch that rolls a sidecar, the pending state
  of a `rollout: Upgrade` entry, a per-cluster key that moves one of two
  clusters and leaves the other unchanged, the upgrade comparison per cluster,
  and a deployment document writing, owning, and conflicting over a key.
- **Pipeline:** the seal job on a release candidate, asserting the sealed file
  is the last layer and every entry is a multi-architecture digest.
- **E2E:** an air-gapped install from `images.txt` alone on vanilla Kubernetes,
  the certified bundle mirrored with `oc-mirror` on a disconnected OpenShift
  cluster, and a Helm installation on OKD that pulls nothing from a Red Hat
  registry.

The risk concentrates in §4.3 and §8.5. A tie the check misses picks an image by
map order, and a `rollout: Upgrade` entry that rolls restarts the storage plane.

---

## 14. Migration Strategy

Phase 0 moves the questions of §7.1 to `atlas-lib/kube/served`, call site by
call site, and deletes each helper it replaces. The tests of each call site stay
and pass unchanged, which is the evidence that the move changed no answer. The
atlas-lib README gains the package in its index.

Phase 1 moves every default into the base file and changes no image a cluster
runs:

1. The sidecar constants of `sidecars.go`, the entries of
   `prerequisites/related-images.yaml`, and the images behind the environment
   variables of §10 become entries. Each entry is the value the
   cluster runs today, with its digest added, or with its tag where simplyblock
   builds the image. There are two exceptions. The four Red Hat sidecars become
   `channel: OpenShiftCertified` alternatives, so OKD and a Helm installation on
   OpenShift return to the upstream sidecars, and the certified bundle's CSV
   sets `SB_IMAGE_CHANNEL`. And `objectstore-gateway` gains a default, so
   `ObjectStore.spec.image` becomes optional (§4.2). Every entry simplyblock
   builds or re-hosts gets its `repositories`. `build-operator` copies the base
   file from the repository root to `/etc/simplyblock/images.yaml` in the
   operator image.
2. Each caller replaces its constant or `os.Getenv` with `Resolve`. Every spec
   image field the API carries today gets its `+simplyblock:image` marker, so
   the generator of §6.4 passes from the first commit.
3. `SB_NUMA_PLUGIN_IMAGE` and `SIMPLYBLOCK_REBALANCER_IMAGE` keep working until
   Phase 3. Where one is set,
   the resolver reads it as the override of its entry (`From: Override`), at the
   level `overrides.yaml` takes later, so the precedence of the Overview holds
   in every phase. The CSI plugin image derived from `SB_OPERATOR_IMAGE` becomes
   the `spdkcsi` entry, which resolves to the same image.
5. The `ultra` entry sits below `StorageCluster.status.defaultSpdkImage` until
   Phase 3 (§8.7), so a storage node runs the image it ran before.
4. `related-images.yaml` and its tests are deleted once the prerequisites read
   the list. The snapshot controller's entry rejects OpenShift, where
   `Prerequisite.Present` already finds `VolumeSnapshot` served and the operator
   installs nothing, so the rejection states a rule the cluster already follows.

Phase 2 replaces the Makefile's hand-written `relatedImages` and the chart's
`image.*` defaults with output generated from the sealed file, and deletes
`release-images.env`, whose pins the base file's tags take over (§4.2).

Phase 3 adds the two ConfigMaps. A cluster upgraded into Phase 3 has neither.
The operator creates `simplyblock-images`, and, when one of the two
environment variables is set, `simplyblock-image-overrides` with what they set
(§8.2), which is the state the cluster ran in before. From then on the resolver
no longer reads them, and the chart renders `images.overrides` in their place,
with the legacy chart values translated into it (§8.6).

Phase 3 moves the `ultra` entry above `status.defaultSpdkImage` (§8.7). A
cluster whose nodes run the control plane's default then desires the list's
image where the two differ, which is pending until the cluster's upgrade
operation (§8.5). Nothing restarts.

Phase 3 also changes the expansion of a deployment document: its image slots go
into the cluster's key instead of every node's spec and the cluster's (§8.8). A
cluster deployed before is moved once, at the first start of Phase 3. Only the
expansion writes the node fields, and anything else that set one did so to debug
a node:

- Where the cluster's deployment document still exists, its slots go into the
  cluster's key with `writtenBy` naming it. A node or cluster field equal to the
  document's image is cleared. A field that differs stays, with an
  `ImageFieldKept` warning event on the node, and keeps deciding for that node.
- Where the document is gone and every node states one image, that image goes
  into the key without `writtenBy` and the fields are cleared. Where the nodes
  disagree, nothing moves, and the event names the nodes.

The key states the image the fields stated, so the resolution of every node is
unchanged and nothing restarts.

Phase 4 signs the release. It waits for the unified release workflow, which
lives in a separate repository and drives the independent builds of every
component, the operator, `ultra`, and the control plane among them. That
workflow is the one run that sees every image of a release, so it signs them all
and the seal job's output with one identity:

- **Key-based signatures.** A keyless signature from a GitHub Actions run names
  the workflow by a URI in its certificate, and OpenShift's `ClusterImagePolicy`
  matches a keyless certificate by e-mail address only (`PolicyFulcioSubject`
  carries `oidcIssuer` and `signedEmail`), as does the `containers/image`
  verification CRI-O runs. A key-based signature is verified by a `publicKey`
  root of trust on OpenShift, and by Kyverno and the sigstore policy controller
  elsewhere.
- **The key in a key service.** The private key never leaves the key service.
  The workflow reaches it through GitHub's OIDC token and a cloud role that
  admits only the release workflow on a release tag, so no other run can sign.
  The public key is published with the release.
- **What is signed.** Every image simplyblock builds, every third-party image it
  re-hosts, and the sealed operator image, which carries the sealed file as a
  signed attestation. A re-hosted image's signature states that simplyblock
  published that copy.
- **What the list generates.** A `ClusterImagePolicy` for OpenShift and a
  Kyverno policy for other distributions, scoped to the images of the release,
  as further forms of §5.4. A mirror keeps a signature only when its copy
  carries it, which `oc-mirror` and `cosign copy` do.

---

## 15. Open Questions

| #   | Question                                                                                                                                                                                                                                                                                                                                                                                                                                               | Owner    |
|-----|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|
| 1   | ~~**`ultra` and `spdk-proxy` against the control plane's default**~~ **Resolved.** The list's entry joins the chain above the control plane's default, which then no longer decides (§8.7).                                                                                                                                                                                                                                                            | Resolved |
| 2   | ~~**One ConfigMap or two**~~ **Resolved.** Two ConfigMaps: `simplyblock-images`, written by the operator, and `simplyblock-image-overrides`, written by the installation (§8.1).                                                                                                                                                                                                                                                                       | Resolved |
| 3   | ~~**The mirror rewrite under a channel**~~ **Resolved.** The channel declares it: `OpenShiftCertified` carries `mirror: false`, so no image resolved under it is rewritten, and the node's `ImageDigestMirrorSet` serves them (§4.3)                                                                                                                                                                                                                   | Resolved |
| 4   | ~~**The `nodeAgent` and `talosctl` slots of a deployment document**~~ **Resolved.** The expansion writes them into the cluster's key with the SPDK slots (§8.8).                                                                                                                                                                                                                                                                                       | Resolved |
| 5   | ~~**Nodes a deployment document created before Phase 3**~~ **Resolved.** Phase 3 moves the node fields into the cluster's key once, and keeps a field that differs from the document (§14).                                                                                                                                                                                                                                                            | Resolved |
| 6   | ~~**Digests on the certified registry**~~ **Resolved.** The publish keeps the digest, verified on the 26.4.0-beta7 images (§5.1).                                                                                                                                                                                                                                                                                                                      | Resolved |
| 7   | ~~**The seal and the certification publish**~~ **Resolved.** The current order stays: every image is certified after the release, and the seal does not check channel repositories (§5.3). The combined release workflow can revisit the order.                                                                                                                                                                                                        | Resolved |
| 8   | ~~**Re-hosted third-party images**~~ **Resolved.** Every third-party image an OpenShift installation runs is rebuilt on UBI from a fork of its upstream repository and certified, so every entry under `OpenShiftCertified` carries `repositories` or a Red Hat `channel` alternative (§4.4, §5.5).                                                                                                                                                    | Resolved |
| 9   | ~~**Signing the images simplyblock builds**~~ **Resolved.** The release signs, with a key held in a key service, since OpenShift cannot match a keyless GitHub Actions identity. Signing, the signed sealed file, and the generated policies are Phase 4, blocked by the unified release workflow (§14)                                                                                                                                                | Resolved |
| 10  | ~~**`tag@digest` in `relatedImages`**~~ **Resolved.** `pullByTag` is removed. The FoundationDB image, the only one pulled by tag, is pulled by digest: `baseImage` ends in `@sha256` and `tag` holds the digest's hex part (§5.4).                                                                                                                                                                                                                     | Resolved |
| 11  | **Default image of `talosctl`.** It has no operator-side default today. Which image the list names for it, and where it is built or re-hosted, is undecided, so it has no entry and its field is exempt (§4.2). `spdk-proxy` has its entry, defaulting to the ControlPlane's image.                                                                                                                                                                    | Open     |
| 12  | **Third-party images an OpenShift installation runs.** Besides the FoundationDB images, the certified channel names thirteen third-party images. OpenShift brings its own monitoring and may install cert-manager from the catalog, and `local-path-provisioner` and `busybox` may not run there at all. Which of the thirteen are rebuilt and certified, and which are dropped from the channel or come from a catalog operator, is undecided (§5.5). | Open     |
| 13  | **The node agent in the upgrade walk.** The storage-node DaemonSet rolls a new `node-agent` image as soon as it resolves, although the entry is `rollout: Upgrade`. Applying it between each node's shutdown and restart instead needs the walk to plan nodes whose agent is out of date, which `selection: OutOfDate` does not, and every other template change to keep rolling ([`design-release-upgrade.md`](design-release-upgrade.md) §5.4).      | Open     |

---

## Appendix A: `images/list.go`

The parsed form of the base file and of the sealed file. It is not a CRD and
carries no kubebuilder markers.

```go
// Package images is the list of every image the operator deploys, and the
// resolver controllers ask for one.
package images

import (
	"errors"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/simplyblock/atlas/inventory"
)

// Name names one entry of the list. The constants are generated from the base
// file (names.go).
type Name string

// Rollout says whether a change to an entry's image may restart what runs it.
type Rollout string

const (
	// RolloutAuto rolls the workloads that run the entry when its image changes.
	RolloutAuto Rollout = "Auto"
	// RolloutUpgrade restarts nothing. The change waits for the upgrade
	// operation of design-release-upgrade.md §5.
	RolloutUpgrade Rollout = "Upgrade"
)

// ErrRejected is returned by Resolve and ResolveForCluster when the matching
// alternative rejects the entry on this cluster: the component is not deployed.
var ErrRejected = errors.New("the image list rejects this component on this cluster")

// ClusterScoped names an entry of ScopeStorageCluster. Its constants are
// generated as Name's are, and only ResolveForCluster takes one. A constant
// converts to Name, which keys the SpecSource table and the records.
type ClusterScoped Name

// Scope says whether one StorageCluster can run an entry's image apart from
// the others.
type Scope string

const (
	// ScopeInstallation is an entry run by workloads that serve every cluster.
	ScopeInstallation Scope = "Installation"
	// ScopeStorageCluster is an entry run by workloads of one StorageCluster,
	// which a per-cluster key can override (§8.7).
	ScopeStorageCluster Scope = "StorageCluster"
)

// List is the base file, or the sealed file a release carries.
type List struct {
	// Version is the file format's version.
	Version int `json:"version"`

	// Release is the release tag the seal job wrote. Empty in the base file,
	// which is how the resolver tells the two apart.
	Release string `json:"release,omitempty"`

	// Channels declares every channel other than ChannelUpstream.
	Channels map[Channel]ChannelSpec `json:"channels,omitempty"`

	// Images maps every entry's name to the entry.
	Images map[Name]Entry `json:"images"`
}

// ChannelSpec is one certification program's channel.
type ChannelSpec struct {
	// Environment is the distribution the program certifies for. The
	// completeness check and the bundle's relatedImages read the channel on
	// this distribution only (§4.4, §5.4).
	Environment inventory.Distribution `json:"environment"`

	// Registries are the registries an installation on the channel pulls
	// every image from, and an installation on ChannelUpstream none from
	// (§4.4).
	Registries []string `json:"registries"`

	// Mirror is whether SB_IMAGE_MIRROR_REGISTRY rewrites the images
	// resolved under this channel. Nil is true. False leaves mirroring to the
	// node, as an ImageDigestMirrorSet does (§4.3).
	Mirror *bool `json:"mirror,omitempty"`
}

// Entry is one component's image and its alternatives.
type Entry struct {
	// Image is the default image: repo:tag@digest, or repo:tag, which the
	// seal resolves (§5.1). The tag may hold ${release} or ${version}.
	Image string `json:"image"`

	// Development is the image a development build, running the base file,
	// deploys where Image applies and no channel moves it: on
	// registry.simplyblock.ai, without a placeholder (§4.2).
	Development string `json:"development,omitempty"`

	// Alternatives replace Image where their matchers hold (§4.3).
	Alternatives []Alternative `json:"alternatives,omitempty"`

	// Rollout defaults to RolloutAuto.
	Rollout Rollout `json:"rollout,omitempty"`

	// Mirror is whether SB_IMAGE_MIRROR_REGISTRY rewrites the image. Nil is true.
	Mirror *bool `json:"mirror,omitempty"`

	// Environment, when set, deploys the entry only on that distribution.
	Environment inventory.Distribution `json:"environment,omitempty"`

	// Scope defaults to ScopeInstallation.
	Scope Scope `json:"scope,omitempty"`

	// Repositories names, per channel, the repository every release image of
	// the entry is pulled from on that channel, with its digest kept (§4.3).
	Repositories map[Channel]string `json:"repositories,omitempty"`
}

// Channel is the catalog the operator was installed from, as SB_IMAGE_CHANNEL
// states it. Every value other than ChannelUpstream is declared in the file.
type Channel string

const (
	// ChannelUpstream is every installation from no certification program,
	// and the value of an unset SB_IMAGE_CHANNEL.
	ChannelUpstream Channel = "Upstream"
	// ChannelOpenShiftCertified is the certified OpenShift catalog.
	ChannelOpenShiftCertified Channel = "OpenShiftCertified"
)

// Alternative is an image that replaces an entry's default where every matcher
// it names holds. At least one matcher is set.
type Alternative struct {
	// Environment holds on that distribution.
	Environment inventory.Distribution `json:"environment,omitempty"`

	// Channel holds where the operator was installed from that channel.
	Channel Channel `json:"channel,omitempty"`

	// APIVersion holds where this group version is the newest the cluster
	// serves among those the entry names for its group.
	APIVersion string `json:"apiVersion,omitempty"`

	// Resources narrows APIVersion: the version holds only where the cluster
	// serves every resource named, by its plural, at that version. Every
	// alternative naming the same apiVersion names the same resources.
	Resources []string `json:"resources,omitempty"`

	// Image is written as the entry's Image is. Empty when Reject is set.
	Image string `json:"image,omitempty"`

	// Reject, when true, keeps the component off the clusters where this
	// alternative wins (§4.3). It excludes Image and Mirror.
	Reject bool `json:"reject,omitempty"`

	// Mirror overrides the entry's Mirror for this alternative. Nil inherits.
	Mirror *bool `json:"mirror,omitempty"`
}
```

```go
// Resolutions is what Resolver.All returns, and what resolved.yaml records:
// every image in use on the cluster.
type Resolutions struct {
	// Release is the operator release that resolved.
	Release string `json:"release"`

	// Images is the installation's resolution of every entry deployed here.
	Images map[Name]Resolution `json:"images"`

	// Clusters lists, per StorageCluster as "<namespace>/<name>", the entries
	// whose resolution differs from the installation's.
	Clusters map[string]map[ClusterScoped]Resolution `json:"clusters,omitempty"`

	// Objects lists, per object as "<Kind>/<namespace>/<name>", the entries
	// its spec sets an image for.
	Objects map[string]map[Name]Resolution `json:"objects,omitempty"`
}

// Source says where a resolved image came from.
type Source string

const (
	// SourceSpec is an image the spec of the reconciled object sets (§6.4).
	SourceSpec Source = "Spec"
	// SourceClusterOverride is the StorageCluster's own overrides key (§8.7).
	SourceClusterOverride Source = "ClusterOverride"
	// SourceOverride is overrides.yaml.
	SourceOverride Source = "Override"
	// SourceControlPlane is the control plane's image, which DefaultFrom makes
	// the default of node-agent (§6.4).
	SourceControlPlane Source = "ControlPlane"
	// SourceAlternative is the winning alternative, named in Match.
	SourceAlternative Source = "Alternative"
	// SourceDefault is the entry's image.
	SourceDefault Source = "Default"
)

// Resolution is one entry's resolved image, as Resolve returns it and as
// resolved.yaml records it.
type Resolution struct {
	// Image is the reference to put in a pod spec, rewritten to the mirror.
	// Empty when Rejected is set.
	Image string `json:"image,omitempty"`

	// Unmirrored is Image before the mirror rewrite.
	Unmirrored string `json:"unmirrored,omitempty"`

	// Digest is the manifest list's digest. Empty for an image named by tag
	// alone, in the base file or in an override.
	Digest string `json:"digest,omitempty"`

	// From says where Image came from.
	From Source `json:"from"`

	// Match names the winning alternative's matchers when From is
	// SourceAlternative, such as "environment=OpenShift".
	Match string `json:"match,omitempty"`

	// Rollout is the entry's rollout policy.
	Rollout Rollout `json:"rollout,omitempty"`

	// Rejected is set in defaults.yaml and resolved.yaml only. Resolve returns
	// ErrRejected.
	Rejected bool `json:"rejected,omitempty"`

	// Pending is set in resolved.yaml only, by ImageListReconciler (§8.5).
	Pending bool `json:"pending,omitempty"`
}

// Option adjusts one resolution.
type Option func(*resolveOptions)

// For names the object being reconciled. An image its spec sets for the entry,
// read through the kind's SpecSource, wins over every other source (§6.4).
func For(obj client.Object) Option

// DefaultFrom names the ControlPlane whose image replaces the list's default
// for node-agent, below every field, key, and override (§6.4).
func DefaultFrom(cp client.Object) Option

// SameImage reports whether two resolutions name one image: by digest where
// both carry one, by reference otherwise.
func (r Resolution) SameImage(other Resolution) bool

// SamePullReference reports whether a pod template that runs r needs no change
// to run other: the repository, with its registry, and the digest are equal,
// and a tag beside a digest is ignored. Without a digest the references are
// compared whole (§6.2).
func (r Resolution) SamePullReference(other Resolution) bool

// Query layers objects and overrides that are not live over the live sources,
// for Inspect (§6.6), and selects what Inspect returns.
type Query struct {
	// Objects replace the live object of the same kind, namespace, and name,
	// or add one that does not exist. Each is of a kind the SpecSource table
	// declares.
	Objects []client.Object

	// Overrides replace the entries they name in overrides.yaml.
	Overrides map[Name]string

	// ClusterOverrides replace the entries they name in a cluster's key.
	ClusterOverrides map[client.ObjectKey]map[ClusterScoped]string

	// Cluster, when set, limits the result to that StorageCluster's
	// resolutions, with the installation's for the entries it shares.
	Cluster *client.ObjectKey

	// Object, when set, limits the result to the images that object's spec
	// sets, as "<Kind>/<namespace>/<name>".
	Object string
}

// String returns Image.
func (r Resolution) String() string
```

```go
// Defaults is what defaults.yaml records: the release's defaults with the
// alternatives matched for this cluster, and no override or spec image.
type Defaults struct {
	// Release is the operator release that wrote the record, which an upgraded
	// operator compares with its own (§8.3).
	Release string `json:"release"`

	// Environment is the distribution the alternatives were matched against.
	Environment inventory.Distribution `json:"environment"`

	// Channel is the channel the alternatives were matched against.
	Channel Channel `json:"channel,omitempty"`

	// Images is every entry deployed on this environment.
	Images map[Name]Resolution `json:"images"`
}

// Overrides is the format of overrides.yaml and of every per-cluster key.
type Overrides struct {
	// WrittenBy names the deployment document that owns a per-cluster key, as
	// "ClusterDeploymentConfig/<namespace>/<name>" (§8.8). Empty for a key the
	// installation writes, and unused in overrides.yaml.
	WrittenBy string `json:"writtenBy,omitempty"`

	// Images maps an entry's name to the image that replaces it.
	Images map[Name]string `json:"images"`
}
```
