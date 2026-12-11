<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH SPDX-License-Identifier:
  Apache-2.0
-->

# Test Plan: The Image List

Related design: [`designs/design-image-list.md`](../designs/design-image-list.md)

Scope: the operator's image list, its resolver, the served-API package of
atlas-lib it asks, the seal tool, the `simplyblock-images` and
`simplyblock-image-overrides` ConfigMaps, and the release pipeline steps of this
repository. Registries are dependencies, faked at the boundary with a local
registry or fixture manifests.

Scenario IDs are permanent: `U-` unit (no cluster: pure functions, fake
`client.Client`, fixture files), `I-` integration (reconcile loop against
`envtest`), `P-` pipeline (the seal job and publication against a local
registry), `E-` end-to-end (live cluster), `M-` manual. Types are `Positive`,
`Negative`, `Boundary`, and `Regression`. The `Test` column names the
implementing function, or `—` when the scenario is not yet covered. Every `—`
also appears in §8.

**Axes selected:** distribution (Vanilla, OpenShift, EKS, Talos), installation
channel (`Upstream`, `OpenShiftCertified`, a fixture second channel), served API
state (none, one version, several versions, changing at runtime), build kind
(release with the sealed file, release or development with the base file),
network (connected, air-gapped), operator namespace (the default `simplyblock`,
a custom one), and `StorageCluster` count (one, two in one namespace, two of one
name in two namespaces), which the per-cluster keys of design §8.7 read.

**Axes excluded:** cluster topology (node count), because no decision of the
design reads it: an image resolves the same on one node and on fifty.
Cross-cluster, because every Kubernetes cluster resolves its own list and
nothing is shared between them.

---

## 1. Unit Tests

All rows run without a cluster, against fixture base files, a fixture registry,
and a resolver built with a fixed distribution and a fake set of served
versions. Numbering runs continuously across the groups below.

### Base-File Validation (design §4.4)

File: `operator/internal/images/list_test.go`

| #        | Scenario                                                                     | Type     | Test                                               |
|----------|------------------------------------------------------------------------------|----------|----------------------------------------------------|
| U-01     | The repository's base file passes every validation rule                      | Positive | `TestTheBaseFilePassesEveryRule`                   |
| ~~U-02~~ | Superseded by U-153: an image may name a tag the seal resolves (design §4.2) | Negative | —                                                  |
| ~~U-03~~ | Superseded by U-153: an alternative's image may name a tag the seal resolves | Negative | —                                                  |
| ~~U-04~~ | Superseded by U-153: no entry is built by a named job (design §5.1)          | Negative | —                                                  |
| ~~U-05~~ | Superseded by U-153: no entry names a build job (design §5.1)                | Negative | —                                                  |
| U-06     | An alternative naming no matcher is rejected                                 | Negative | `TestAnAlternativeWithoutAMatcherIsRefused`        |
| U-07     | Two alternatives of one entry naming the same matchers are rejected          | Negative | `TestTwoAlternativesWithTheSameMatchersAreRefused` |
| U-08     | An entry with no alternatives is valid                                       | Boundary | `TestAnEntryWithoutAlternativesIsValid`            |
| U-09     | An unknown field in an entry is rejected rather than ignored                 | Negative | `TestAnUnknownFieldIsRefused`                      |
| U-10     | A file whose `version` is not 1 is rejected                                  | Negative | `TestAVersionOtherThanOneIsRefused`                |

### Exhaustive Tie Check (design §4.4)

File: `operator/internal/images/list_test.go`

| #    | Scenario                                                                                                                                         | Type     | Test                                                                               |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------|----------|------------------------------------------------------------------------------------|
| U-11 | Every entry of the repository's base file resolves to one image for every distribution and every served state of the versions it names           | Positive | `TestTheBaseFilePassesEveryRule`                                                   |
| U-12 | An `environment: OpenShift` alternative and an `apiVersion: v1` alternative of one entry tie on OpenShift serving `v1`, and the check names both | Negative | `TestATieIsRefusedAndNamesBothAlternatives`                                        |
| U-13 | The same pair plus an alternative naming both matchers resolves without a tie                                                                    | Positive | `TestAMoreSpecificAlternativeBreaksTheTie`                                         |
| U-14 | The check enumerates the state "no version served" for every group the entry names                                                               | Boundary | `TestTheTieCheckEnumeratesEveryCombination`                                        |
| U-15 | The check enumerates every `inventory.Distribution` value, including one added to atlas-lib after the file was written                           | Boundary | `TestDistributionsListsEveryConstant`, `TestTheTieCheckEnumeratesEveryCombination` |

### Matching (design §4.3)

File: `operator/internal/images/match_test.go`

| #    | Scenario                                                                                                  | Type     | Test                                                                                                    |
|------|-----------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------------------------------------------|
| U-16 | No alternative matches: the entry's `image` applies                                                       | Positive | `TestNoAlternativeMatches`                                                                              |
| U-17 | Only an `environment` alternative matches: its image applies                                              | Positive | `TestOnlyAnEnvironmentAlternativeMatches`                                                               |
| U-18 | Only an `apiVersion` alternative matches: its image applies                                               | Positive | `TestOnlyAnAPIVersionAlternativeMatches`                                                                |
| U-19 | An alternative naming both matchers beats an alternative naming one when both match                       | Positive | `TestTwoMatchersBeatOne`                                                                                |
| U-20 | An alternative naming both matchers where only one holds does not match                                   | Negative | `TestAnAlternativeWhereOnlyOneMatcherHoldsDoesNotMatch`                                                 |
| U-21 | The snapshotter of design §4.3 resolves to the image its table states, for all seven rows                 | Positive | `TestTheSnapshotterTable`                                                                               |
| U-22 | An `apiVersion` alternative on a cluster that serves a different version of the same group does not match | Negative | `TestAnotherVersionOfTheGroupDoesNotMatch`                                                              |
| U-23 | An entry with a top-level `environment` is not deployed on another distribution (`All` omits it)          | Negative | `TestAllListsEveryDeployedEntryAndEverySpecImage`, `TestAnEntryForOneEnvironmentIsNotDeployedElsewhere` |

### Resources of an apiVersion Matcher (design §4.3, §7)

Files: `operator/internal/images/match_resources_test.go`, `operator/internal/images/snapshot_agreement_test.go`, `operator/internal/controllers/driver/discovery_resources_test.go`, `atlas-lib/kube/served/newest_serving_test.go`

| #     | Scenario                                                                                                                           | Type       | Test                                                                                                                                                               |
|-------|------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-185 | An `apiVersion` alternative naming `resources` holds where the version serves every one of them                                    | Positive   | `TestAVersionServingEveryNamedResourceHolds`                                                                                                                       |
| U-186 | A version serving only some of the named resources does not hold, and the entry's image applies                                    | Regression | `TestAVersionServingOnlySomeNamedResourcesDoesNotHold`                                                                                                             |
| U-187 | A partial newest version gives way to an older version the entry names that serves every resource                                  | Boundary   | `TestAnIncompleteNewestVersionFallsBackToACompleteOlderOne`                                                                                                        |
| U-188 | `resources` without an `apiVersion` is refused by validation                                                                       | Negative   | `TestResourcesWithoutAnAPIVersionAreRefused`                                                                                                                       |
| U-189 | Two alternatives naming one `apiVersion` with different `resources` are refused by validation                                      | Negative   | `TestOneAPIVersionNamingDifferentResourcesIsRefused`                                                                                                               |
| U-190 | The resolver refuses a list naming `resources` without a way to ask about them, and asks when it has one                           | Negative   | `TestTheResolverAsksAboutNamedResources`                                                                                                                           |
| U-191 | The shipped `csi-snapshotter` and `snapshot-controller` resolve to one external-snapshotter release in every served state          | Positive   | `TestTheSnapshotterAndTheSnapshotControllerAgreeOnTheGroupSnapshotAPI`                                                                                             |
| U-192 | `volumegroupsnapshotclasses` alone at `v1` moves neither snapshot entry off its default                                            | Regression | `TestAGroupSnapshotVersionServingOnlyTheClassMovesNeitherEntry`                                                                                                    |
| U-193 | Every group snapshot alternative of the shipped list names the resources the driver's gate asks about                              | Positive   | `TestTheSnapshotAlternativesNameTheDriversResources`                                                                                                               |
| U-194 | The driver's group snapshot gate reads the newest version serving all three resources, and none for the class alone                | Regression | `TestAVersionServingEveryGroupSnapshotResourceIsTheVersion`, `TestAVersionServingOnlyTheClassIsNotServed`                                                          |
| U-195 | `served.NewestVersionServing` passes over a partial version, equals `NewestVersion` without resources, and is cached as one answer | Positive   | `TestNewestVersionServingPassesOverAPartialVersion`, `TestNewestVersionServingWithoutResourcesIsNewestVersion`, `TestCachedNewestVersionServingAsksOncePerVersion` |

### Storage Node Images at Add (design §4.2, §8.7)

File: `operator/internal/controllers/node/images_add_test.go`

| #     | Scenario                                                                                                                                        | Type       | Test                                                          |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------------------------|
| U-196 | A storage node is added on the resolved `ultra` and `spdk-proxy`, never empty for the control plane to fill                                     | Regression | `TestANodeIsAddedOnTheResolvedImages`                         |
| U-197 | With a resolver, a node's desired images never fall back to the control plane's reported defaults, and the proxy takes the ControlPlane's image | Negative   | `TestTheDesiredImagesNeverFallBackToTheControlPlanesDefaults` |
| U-198 | `spdk-proxy` is pending where a node without a proxy image of its own reports another proxy image, and not where every such node runs it        | Positive   | `TestASPDKProxyTheNodesDoNotRunIsPending`                     |
| U-199 | The proxy takes the image of the ControlPlane in the operator's namespace for a cluster in another namespace                                    | Regression | `TestTheProxyFollowsTheControlPlaneOfTheOperatorsNamespace`   |
| U-200 | Without a ControlPlane image, the proxy fails rather than resolving to the list's own entry                                                     | Negative   | `TestTheProxyNeverFallsToTheListsOwnEntry`                    |
| U-201 | The ControlPlane singleton wakes every storage node, and another ControlPlane wakes none                                                        | Positive   | `TestTheControlPlaneSingletonWakesEveryNode`                  |
| U-202 | The upgrade gate waits until each node's desired proxy is the recorded `spdk-proxy`                                                             | Regression | `TestTheStoragePlaneWaitsForTheListsProxy`                    |
| U-203 | A cluster stating its own SPDK or proxy image makes neither `ultra` nor `spdk-proxy` pending                                                    | Regression | `TestAClusterStatingItsOwnImagesIsNotObserved`                |
| U-204 | An image alternative a rejection always shadows is refused by validation                                                                        | Negative   | `TestAnImageARejectionAlwaysShadowsIsRefused`                 |

### Development References (design §4.2)

File: `operator/internal/images/development_test.go`

| #     | Scenario                                                                                                                         | Type     | Test                                                           |
|-------|----------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------|
| U-205 | A development build, running the base file, takes an entry's development reference, and an entry without one keeps its own image | Positive | `TestADevelopmentBuildTakesTheDevelopmentReference`            |
| U-206 | A sealed file never takes the development reference                                                                              | Negative | `TestASealedFileNeverTakesTheDevelopmentReference`             |
| U-207 | An override decides above the development reference                                                                              | Positive | `TestAnOverrideBeatsTheDevelopmentReference`                   |
| U-208 | A development reference off `registry.simplyblock.ai`, or holding a placeholder, is refused by validation                        | Negative | `TestADevelopmentReferenceOutsideTheInternalRegistryIsRefused` |
| U-209 | A declared channel's repository keeps the entry in a development build                                                           | Boundary | `TestADeclaredChannelKeepsItsRepositoryInADevelopmentBuild`    |

### The Control Plane Image Pending (design §8.5)

Files: `operator/internal/controllers/imagelist/pending_controlplane_test.go`, `operator/internal/controllers/imagelist/setup_test.go`

| #     | Scenario                                                                                                                                                                   | Type       | Test                                                              |
|-------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------------------------|
| U-210 | `simplyblock` is pending on the ControlPlane's own resolution where its spec names an image its Deployments do not run, and the installation's default never decides there | Regression | `TestTheControlPlaneSpecsImageDecidesWhetherSimplyblockIsPending` |
| U-211 | Without a spec image, the installation's `simplyblock` is pending where the Deployments run another image                                                                  | Positive   | `TestTheInstallationsSimplyblockIsPendingWithoutASpecImage`       |
| U-212 | A ControlPlane whose Deployments are still rolling is not observed                                                                                                         | Boundary   | `TestAControlPlaneRolloutInProgressIsNotObserved`                 |
| U-213 | A pass records the ControlPlane's pending image under `objects` and emits `ImageChangePending` naming it once                                                              | Positive   | `TestAPassRecordsTheControlPlanesPendingImage`                    |
| U-214 | The control plane's Deployments wake the reconciler, and other Deployments do not                                                                                          | Positive   | `TestTheDeploymentWatchPassesTheControlPlanesDeployments`         |

### The Control Plane Runs Its Resolved Image (design §6.4, §8.5)

Files: `operator/internal/controllers/controlplane/image_record_test.go`, `operator/internal/upgrade/releases/rollout_test.go`

| #     | Scenario                                                                                                                                                                                                 | Type       | Test                                                                                                         |
|-------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------------------------------------------------------|
| U-215 | A `ControlPlane` naming no image runs the resolved `simplyblock` and records it in `status.image`                                                                                                        | Positive   | `TestAControlPlaneWithoutAnImageRunsTheResolvedImage`                                                        |
| U-216 | A later resolution, an override or a new default, does not move the recorded image                                                                                                                       | Negative   | `TestALaterResolutionDoesNotMoveTheRecordedImage`                                                            |
| U-217 | An `Upgrade` naming no image moves the control plane onto the resolved image and leaves a spec naming none as it is                                                                                      | Positive   | `TestAnUpgradeWithoutAnImageMovesToTheResolvedImage`                                                         |
| U-218 | `node-agent` and `spdk-proxy` follow the image the control plane runs                                                                                                                                    | Positive   | `TestTheStorageNodeImagesFollowTheRecordedImage`                                                             |
| U-219 | The release upgrade compares a pinned `ControlPlane` with the image it runs, and moves one following the list to what the target release's operator records for it, through an `Upgrade` naming no image | Regression | `TestAPinnedControlPlaneComparesItsRunningImage`, `TestAControlPlaneFollowingTheListMovesToItsRecordedImage` |
| U-220 | An `Upgrade` naming no image is admitted, and preflight records its target, which every later step uses                                                                                                  | Regression | `TestAnUpgradeNamingNoImageIsAdmitted`, `TestAnUpgradeKeepsTheTargetPreflightRecorded`                       |
| U-221 | The release upgrade unpins a pinned `ControlPlane` once the operator records what runs, and the webhook admits the rollout Job for that field alone                                                      | Positive   | `TestAPinnedControlPlaneIsUnpinnedOnceItsImageIsRecorded`, `TestTheUpgradeJobMayUnpinTheControlPlaneImage`   |

### Resolver Precedence (design §6.1, §6.2, §6.4)

File: `operator/internal/images/resolver_test.go`

| #        | Scenario                                                                                                        | Type     | Test                                                                                                              |
|----------|-----------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------------------------------------------------------------------|
| ~~U-24~~ | Superseded by U-158: the base file is a file in the image, not embedded (design §6.1)                           | Positive | —                                                                                                                 |
| ~~U-25~~ | Superseded by U-158: the sealed file replaces the base file at one path                                         | Positive | —                                                                                                                 |
| U-26     | An override in `overrides.yaml` applies over the sealed file's image                                            | Positive | `TestAnOverrideAppliesOverTheRelease`                                                                             |
| U-27     | An override applies on every distribution and every served state, bypassing alternatives                        | Positive | `TestAnOverrideBypassesEveryAlternative`                                                                          |
| ~~U-28~~ | Superseded by U-159: a placeholder resolves to the development tag                                              | Boundary | —                                                                                                                 |
| U-29     | An entry without an `apiVersion` alternative resolves without asking for served versions (fake call count zero) | Negative | `TestServedVersionsAreAskedOnlyForAnEntryThatNamesOne`, `TestServedVersionsAreAskedOnlyWhenAnAlternativeNamesOne` |
| U-30     | Served versions that cannot be read fail `Resolve` for an entry that needs them, and only for that entry        | Negative | `TestAServedErrorIsReturned`, `TestServedVersionsAreAskedOnlyForAnEntryThatNamesOne`                              |
| U-31     | Served versions are asked once within the cache window, and again after it                                      | Boundary | —                                                                                                                 |
| U-32     | With `For(driver)`, the image `spec.sidecarImages.provisioner` sets wins over an override, and `From` is `Spec` | Positive | `TestASpecImageWinsOverAnOverride`                                                                                |

### Mirror Rewrite (design §6.1)

File: `operator/internal/images/resolver_test.go`

| #    | Scenario                                                                             | Type     | Test                                                            |
|------|--------------------------------------------------------------------------------------|----------|-----------------------------------------------------------------|
| U-33 | `SB_IMAGE_MIRROR_REGISTRY` set: the image is rewritten and keeps its digest          | Positive | `TestMirrorKeepsEverythingAfterTheHost`, `TestTheMirrorRewrite` |
| U-34 | An entry with `mirror: false` is not rewritten                                       | Negative | `TestTheMirrorRewrite`                                          |
| U-35 | An alternative with `mirror: false` under an entry with the default is not rewritten | Negative | `TestTheMirrorRewrite`                                          |
| U-36 | An override is rewritten too, unless its entry says `mirror: false`                  | Positive | `TestTheMirrorRewrite`                                          |
| U-37 | `SB_IMAGE_MIRROR_REGISTRY` unset: no image is rewritten                              | Boundary | `TestTheMirrorRewrite`                                          |

### Generated Names (design §6.3)

File: `operator/internal/images/names_test.go`

| #    | Scenario                                                                 | Type     | Test                        |
|------|--------------------------------------------------------------------------|----------|-----------------------------|
| U-38 | Every entry of the base file has a constant, and every constant an entry | Positive | `TestNamesMatchTheBaseFile` |
| U-39 | A constant no caller uses fails the check                                | Negative | —                           |

### Override Validation (design §8.4)

File: `operator/internal/images/overrides_test.go`

| #    | Scenario                                                                                          | Type     | Test                                              |
|------|---------------------------------------------------------------------------------------------------|----------|---------------------------------------------------|
| U-40 | A valid override with a digest is applied, with no warning                                        | Positive | `TestAnOverrideAppliesOverTheRelease`             |
| U-41 | A valid override without a digest is applied, with an `ImageOverrideUnpinned` warning             | Positive | `TestAnOverrideWithoutADigestAppliesWithAWarning` |
| U-42 | An override naming no entry is ignored, with an `ImageOverrideIgnored` warning                    | Negative | `TestInvalidOverridesAreIgnoredOneByOne`          |
| U-43 | An override whose reference does not parse is ignored, and the release default applies            | Negative | `TestInvalidOverridesAreIgnoredOneByOne`          |
| U-44 | `overrides.yaml` that is not valid YAML ignores every override, and every release default applies | Negative | `TestAnOverridesKeyThatIsNotYAMLAppliesNothing`   |
| U-45 | An empty `images` map applies nothing                                                             | Boundary | `TestAnOverridesKeyThatIsNotYAMLAppliesNothing`   |
| U-46 | One invalid override among valid ones leaves the valid ones applied                               | Negative | `TestInvalidOverridesAreIgnoredOneByOne`          |

### Seal Tool (design §5.2, §5.3)

File: `operator/internal/images/seal/seal_test.go`

| #        | Scenario                                                                                                                | Type     | Test                                            |
|----------|-------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------|
| ~~U-47~~ | Superseded by U-154: the seal resolves tags, no fragment exists (design §5.1)                                           | Positive | —                                               |
| ~~U-48~~ | Superseded by U-155: a tag that does not resolve stops the seal                                                         | Negative | —                                               |
| ~~U-49~~ | Obsolete: no fragments exist (design §5.1)                                                                              | Negative | —                                               |
| ~~U-50~~ | Obsolete: no fragments exist (design §5.1)                                                                              | Negative | —                                               |
| ~~U-51~~ | Superseded by U-156: an image given with a digest the registry lacks stops the seal                                     | Negative | —                                               |
| U-52     | A digest that is a single-platform manifest, not a manifest list, stops the seal                                        | Negative | `TestASinglePlatformImageStopsTheSeal`          |
| U-53     | A manifest list covering only `linux/amd64` stops the seal                                                              | Boundary | `TestAManifestListMissingAPlatformStopsTheSeal` |
| U-54     | `images.txt` lists every image of every alternative, every channel repository, and the operator image, as `repo@digest` | Positive | `TestTheMirrorListHoldsEveryImage`              |

### Publication (design §5.4)

File: `operator/internal/images/publish_test.go`

| #    | Scenario                                                                                                                                                     | Type     | Test                                                                                                    |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------------------------------------------|
| U-55 | The CSV's `relatedImages` generated from a sealed file name every image that can resolve on OpenShift, across every served state                             | Positive | `TestTheCertifiedRelatedImages`, `TestTheUpstreamRelatedImages`, `TestTheCommandPrintsTheRelatedImages` |
| U-56 | The chart's image defaults generated from a sealed file match the sealed file's entries                                                                      | Positive | `helm-charts/scripts/test-stamp-release-version.sh`                                                     |
| U-57 | `images.txt` lists every image of every entry, including an EKS-only entry and the snapshot controller's default, and the CSV's `relatedImages` list neither | Boundary | `TestTheMirrorListHoldsEveryImage`, `TestTheCertifiedRelatedImages`                                     |

### Served-API Questions (design §7.1, §7.2)

File: `atlas-lib/kube/served/served_test.go`, against the fake discovery client
and a static RESTMapper.

| #    | Scenario                                                                                                                                    | Type     | Test                                                    |
|------|---------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------|
| U-58 | `Groups` lists every group the server registers, and `GroupServed` reports true for one of them and false for an absent one                 | Positive | `TestGroupsAndGroupServed`                              |
| U-59 | `GroupServed` returns the discovery error of an unreachable server rather than false                                                        | Negative | `TestGroupServedReturnsTheDiscoveryError`               |
| U-60 | `GroupVersionServed` reports true for a served group version, and false without an error on a NotFound                                      | Positive | `TestGroupVersionServed`                                |
| U-61 | `GroupVersionServed` returns an error other than NotFound (a 503), wrapped with the group version, rather than false                        | Negative | `TestGroupVersionServedReturnsAnErrorOtherThanNotFound` |
| U-62 | `ResourceServed` reports true when the group version lists the resource                                                                     | Positive | `TestResourceServed`                                    |
| U-63 | `ResourceServed` reports false for `manifestworks` on a server whose `work.open-cluster-management.io/v1` lists only `appliedmanifestworks` | Negative | `TestResourceServed`                                    |
| U-64 | `ResourceServed` reports false without an error when the group version is not served                                                        | Negative | `TestResourceServed`                                    |
| U-65 | `NewestVersion` over `v1`, `v1beta2`, `v1beta1` returns `v1` when the server serves `v1beta2` and `v1`                                      | Positive | `TestNewestVersion`                                     |
| U-66 | `NewestVersion` returns the empty string without an error when the server serves none of the versions                                       | Boundary | `TestNewestVersionServingNone`                          |
| U-67 | `NewestVersion` returns the error of the first version rather than an older served version (`v1` fails with a 503, `v1beta2` served)        | Negative | `TestNewestVersionStopsAtTheFirstError`                 |
| U-68 | `NewestVersion` with no versions returns the empty string, and the fake discovery client records no call                                    | Boundary | `TestNewestVersionWithNoVersions`                       |
| U-69 | `KindServed` reports true for a kind the mapper maps at its version, and false without an error on a NoMatch                                | Positive | `TestKindServed`                                        |
| U-70 | `KindServed` returns a mapper error other than NoMatch                                                                                      | Negative | `TestKindServedReturnsAMapperError`                     |
| U-71 | `KindMapping` returns the mapping of the first served version, carrying its version and its scope                                           | Positive | `TestKindMapping`                                       |
| U-72 | `KindMapping` returns nil without an error when the mapper maps none of the versions                                                        | Negative | `TestKindMappingServingNone`                            |
| U-73 | Every discovery function returns the error of a canceled context, and the fake discovery client records no call                             | Negative | `TestACanceledContextIsReturnedWithoutACall`            |

### Served-API Cache (design §7.3)

File: `atlas-lib/kube/served/cache_test.go`, with an injected clock.

| #    | Scenario                                                                                                                                                                              | Type     | Test                                       |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-74 | A second question within the TTL is answered without a discovery call                                                                                                                 | Positive | `TestCacheAnswersWithinTheTTLWithoutACall` |
| U-75 | A question exactly at the TTL is asked again                                                                                                                                          | Boundary | `TestCacheAsksAgainAtTheTTL`               |
| U-76 | An error is not cached, and the next question asks again                                                                                                                              | Negative | `TestCacheDoesNotCacheAnError`             |
| U-77 | Two different questions are cached under separate keys: `GroupVersionServed` for `snapshot.storage.k8s.io/v1` answers nothing about `NewestVersion` of `groupsnapshot.storage.k8s.io` | Negative | `TestCacheKeysEveryQuestionApart`          |
| U-78 | Concurrent questions under the race detector return one answer per key and make one discovery call per TTL window                                                                     | Positive | `TestCacheUnderConcurrentQuestions`        |

### Callers After the Move (design §7.4)

File: the existing test file of each call site, and `atlas-lib/kube/served/scan_test.go`.

| #    | Scenario                                                                                                                                                            | Type       | Test                                                                                                                                             |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------------------------------------------------------------------------------------------|
| U-79 | The existing tests of every call site in design §7.4 pass after the move with their assertions unchanged                                                            | Regression | `TestServerHasManifestWork`, `TestServerHasGroup`, `TestTheNewestServedGroupSnapshotVersionIsReported`, `TestTheAnswerIsCachedAndThenAskedAgain` |
| U-80 | No package in the operator or in atlas-lib outside `kube/served` calls `ServerGroups` or `ServerResourcesForGroupVersion` (a source scan)                           | Negative   | `TestNoDiscoveryQuestionOutsideThisPackage`                                                                                                      |
| U-81 | The resolver's `apiVersion` matcher and the driver's group snapshot version read one shared `served.Cache`, so a question both ask is one discovery call per window | Positive   | —                                                                                                                                                |

### Per-Cluster Overrides (design §6.1, §6.3, §6.4, §8.7)

File: `operator/internal/images/overrides_test.go`, except U-92, which renders
the chart with `helm template`.

| #    | Scenario                                                                                                                                                                                                                                           | Type     | Test                                                                                 |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------------------------------------------------|
| U-82 | `ResolveForCluster` returns the image of the cluster's key over the image in `overrides.yaml`                                                                                                                                                      | Positive | `TestAClusterKeyDecidesForItsClusterAlone`                                           |
| U-83 | `ResolveForCluster` for a cluster without a key returns the image in `overrides.yaml`, and the sealed file's without one                                                                                                                           | Positive | `TestAClusterKeyDecidesForItsClusterAlone`                                           |
| U-84 | A key for `storage/production` leaves the resolution of `storage/staging` unchanged                                                                                                                                                                | Negative | `TestAClusterKeyDecidesForItsClusterAlone`                                           |
| U-85 | Two clusters named `production` in the namespaces `a` and `b` resolve independently, each from its own key                                                                                                                                         | Negative | `TestClustersOfOneNameInTwoNamespacesAreIndependent`                                 |
| U-86 | The key `a.b.c-overrides.yaml` parses as namespace `a` and cluster `b.c`, and `x-overrides.yaml`, which has no dot, and `a.-overrides.yaml`, which has an empty name, are ignored with `ImageOverrideIgnored`                                      | Boundary | `TestClusterKeyNames`, `TestMisnamedKeysAreReported`                                 |
| U-87 | The key `a.x-overrides-overrides.yaml` parses as cluster `x-overrides`                                                                                                                                                                             | Boundary | `TestClusterKeyNames`                                                                |
| U-88 | A cluster key naming `csi-provisioner`, an `Installation` entry, is ignored with `ImageOverrideIgnored`, and the installation's image applies                                                                                                      | Negative | `TestAClusterKeyNamingAnInstallationEntryIsIgnored`                                  |
| U-89 | A `StorageCluster`'s own `spec.storageNodes.spdkImage` wins over its cluster key (`ResolveForCluster` with `For(cluster)`)                                                                                                                         | Positive | `TestAStorageClustersOwnFieldBeatsItsKey`                                            |
| U-90 | `names.go` declares `ultra`, `node-agent`, `rebalancer`, and `spdk-proxy` as `ClusterScoped`, and `talosctl` once it has an entry (design §15, question 11), and every other entry as `Name`, and `Name(images.Ultra)` keys the `SpecSource` table | Positive | `TestNamesAreTypedByScope`, `TestTheTableKeysEveryScopeByName`                       |
| U-91 | `All` lists a cluster under `clusters` only for the entries its key changes, and omits a cluster whose key repeats the installation's images                                                                                                       | Boundary | `TestAllListsAClusterOnlyForWhatItsKeyChanges`, `TestClustersListsKeysNotSpecImages` |
| U-92 | `images.clusterOverrides` keyed by `storage/production` renders the key `storage.production-overrides.yaml` with the same entries                                                                                                                  | Positive | —                                                                                    |

### Rejection (design §4.3, §4.4, §6.1, §6.2, §6.5)

File: `operator/internal/images/match_test.go` and `resolver_test.go`

| #     | Scenario                                                                                                                                                                                                | Type     | Test                                                                                           |
|-------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------------------------------------------------------------------------------------------------|
| U-93  | `Resolve` of the snapshot controller returns `ErrRejected` on OpenShift and its default image on Vanilla, EKS, and Talos                                                                                | Positive | `TestARejectedEntryIsRecordedAsRejected`, `TestARejection`, `TestResolveReturnsErrRejected`    |
| U-94  | An override in `overrides.yaml` for the snapshot controller does not deploy it on OpenShift: `Resolve` still returns `ErrRejected`, and `ImageOverrideIgnored` is emitted                               | Negative | `TestResolveReturnsErrRejected`                                                                |
| U-95  | The same override applies on Vanilla, where nothing rejects the entry                                                                                                                                   | Positive | —                                                                                              |
| U-96  | A rejecting alternative that holds wins over an image alternative naming more matchers                                                                                                                  | Boundary | `TestARejectionBeatsAMoreSpecificImage`                                                        |
| U-97  | A rejecting alternative and an image-carrying alternative of equal specificity that both hold are no tie: the rejection wins, and the image applies where the rejection does not hold                   | Boundary | `TestARejectionBesideAnImageOfEqualSpecificityIsNoTie`                                         |
| U-98  | The base-file check refuses an alternative carrying both `image` and `reject: true`, one carrying neither, and a rejecting one setting `mirror`                                                         | Negative | `TestImageRejectAndMirrorExcludeEachOther`                                                     |
| U-99  | The base-file check refuses an entry rejected in every combination of distribution and served state                                                                                                     | Boundary | `TestAnEntryRejectedEverywhereIsRefused`                                                       |
| U-100 | The prerequisites reconciler applies no snapshot-controller manifest on OpenShift, even with `VolumeSnapshot` not served (fake RESTMapper with no mapping), and applies it on Vanilla in the same state | Negative | `TestARejectedPrerequisiteIsReportedRejected`, `TestARejectedSnapshotControllerIsNotInstalled` |
| U-101 | A caller that does not check `ErrRejected` fails its reconcile with the error, and creates no object for the component                                                                                  | Negative | —                                                                                              |

### The Resolution (design §6.2)

File: `operator/internal/images/resolution_test.go`

| #         | Scenario                                                                                                                                                                                                   | Type     | Test                                |
|-----------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------|
| U-102     | `From` and `Match` name each source: `Default`, `Alternative` with `channel=OpenShiftCertified`, `Override`, `ClusterOverride`, and `Spec`                                                                 | Positive | —                                   |
| U-103     | With `SB_IMAGE_MIRROR_REGISTRY` set, `Image` names the mirror and `Unmirrored` the source, and without it the two are equal                                                                                | Positive | `TestTheMirrorRewrite`              |
| U-104     | An entry with `mirror: false` has `Image` equal to `Unmirrored` with the mirror set                                                                                                                        | Negative | `TestTheMirrorRewrite`              |
| ~~U-105~~ | Superseded by U-171: `pullByTag` is removed, and the FoundationDB image carries its digest in `imageConfigs` (design §5.4)                                                                                 | Positive | —                                   |
| U-106     | A built entry without a sealed file, and an override without a digest, have an empty `Digest`                                                                                                              | Boundary | `TestTheDigestOfAResolution`        |
| U-107     | `SameImage` is true for `repo:tag@sha256:a` and `repo@sha256:a`, false for two digests of one tag, and compares references where either digest is empty                                                    | Boundary | `TestSameImageAndSamePullReference` |
| U-108     | With `For(obj)` and an empty field, the resolution is the one without `For`, and with a field, `Image` and `Unmirrored` are the field unmirrored, `Digest` is parsed from it, and `Rollout` is the entry's | Positive | `TestASpecImageIsDeployedAsWritten` |
| U-109     | `Resolve` never returns a resolution with `Rejected` or `Pending` set                                                                                                                                      | Negative | `TestResolveReturnsErrRejected`     |

### Spec Images (design §6.4)

File: `operator/internal/images/spec_test.go`

| #         | Scenario                                                                                                                                                                                                      | Type     | Test                                              |
|-----------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------|
| U-110     | `ResolveForCluster` of `ultra` with `For(node), For(cluster)` returns the node's `spec.config.spdkImage` when both set one, the cluster's when only the cluster does, and the cluster's key when neither does | Positive | `TestTheFirstObjectSettingTheEntryWins`           |
| U-111     | `For` with an object of a kind the `SpecSource` table does not declare fails `Resolve`                                                                                                                        | Negative | `TestForWithAnUndeclaredKindFails`                |
| U-112     | A fixture entry rejected on OpenShift whose `SpecSource` field is set still returns `ErrRejected` with `For(obj)` on OpenShift                                                                                | Negative | `TestARejectionHoldsAgainstASpecImage`            |
| ~~U-113~~ | Superseded by U-163: the generator refuses a marker naming no entry (design §6.4)                                                                                                                             | Negative | —                                                 |
| ~~U-114~~ | Superseded by U-164: the generator refuses an unmarked `Spec` image field                                                                                                                                     | Negative | —                                                 |
| ~~U-115~~ | Superseded by U-166: the generated table matches the markers                                                                                                                                                  | Positive | —                                                 |
| U-116     | `All` lists under `objects` exactly the objects whose spec sets an image, keyed `<Kind>/<namespace>/<name>`, with the same `Resolution` `Resolve` returns for them                                            | Positive | `TestAllListsEveryDeployedEntryAndEverySpecImage` |

### Upgrade Comparison and Deployment Documents (design §8.3, §8.8)

File: `operator/internal/images/compare_test.go` and `spec_test.go`

| #         | Scenario                                                                                                             | Type     | Test                                                                                         |
|-----------|----------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------------------------------|
| U-117     | The comparison reports an entry as moved when its digest differs, and not when only the reference's form differs     | Boundary | `TestTheComparisonOfTwoReleasesDefaults`                                                     |
| U-118     | The comparison reports an entry present only in the new release as added, and one present only in the old as removed | Positive | `TestTheComparisonOfTwoReleasesDefaults`                                                     |
| ~~U-119~~ | Superseded by U-165: `+simplyblock:image=-` exempts a field                                                          | Boundary | —                                                                                            |
| U-120     | `writtenBy` in a per-cluster key changes no resolution, and in `overrides.yaml` it is ignored                        | Negative | `TestTheInstallationsKeyDecidesBeforeADocumentsKey`, `TestWrittenByInOverridesYAMLIsIgnored` |

### Spec Entries and the Field Table (design §4.2, §4.4, §5.3, §5.4, §6.4)

File: `operator/internal/images/spec_test.go` and `list_test.go`

| #         | Scenario                                                                                                                                                                                                                                                                                                  | Type     | Test                                                                                                                                   |
|-----------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------------------------------------------------------------------------|
| U-121     | Each field of the design §6.4 table resolves its entry with `From: Spec`, one row per field                                                                                                                                                                                                               | Positive | `TestEveryFieldOfTheTableResolvesItsEntry`                                                                                             |
| ~~U-122~~ | Superseded by U-167: `objectstore-gateway` has a default (design §4.2)                                                                                                                                                                                                                                    | Positive | —                                                                                                                                      |
| ~~U-123~~ | Obsolete: no entry is of `source: spec` (design §4.2)                                                                                                                                                                                                                                                     | Negative | —                                                                                                                                      |
| ~~U-124~~ | Obsolete: no entry is of `source: spec` (design §4.2)                                                                                                                                                                                                                                                     | Boundary | —                                                                                                                                      |
| U-125     | `node-agent` with `For(cluster)` and `DefaultFrom(controlPlane)` returns the cluster's `spec.storageNodes.image`, else the cluster's keys, else `overrides.yaml`, else the local control plane's image or the managed control plane's `storageNodeImage` with `From: ControlPlane`, else the list's entry | Positive | `TestImageFallsToTheListWhenTheManagedControlPlaneNamesNoStorageNodeImage`, `TestTheNodeAgentFollowsTheControlPlaneBelowEveryOverride` |
| U-126     | A key for `node-agent` under a local control plane decides over the control plane's image                                                                                                                                                                                                                 | Negative | `TestTheNodeAgentFollowsTheControlPlaneBelowEveryOverride`                                                                             |
| U-127     | `rebalancer` and `talosctl` resolve per cluster: a key for one cluster leaves the other's resolution unchanged                                                                                                                                                                                            | Negative | —                                                                                                                                      |

### Environment Variables Before Phase 3 (design §14)

File: `operator/internal/images/resolver_test.go`

| #     | Scenario                                                                                                    | Type     | Test                                                                                                                      |
|-------|-------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------------------------------------------------------------|
| U-128 | `SB_NUMA_PLUGIN_IMAGE` set: `Resolve` returns it with `From: Override`, and a spec image still wins over it | Positive | `TestAnEnvironmentOverride`                                                                                               |
| U-129 | The variable unset or empty: the release's image applies                                                    | Boundary | `TestAnEnvironmentOverride`                                                                                               |
| U-130 | With `simplyblock-image-overrides` present, the variable is not read: `overrides.yaml` decides alone        | Negative | `TestTheEnvironmentOverridesApplyOnlyWithoutTheConfigMap`, `TestEnvironmentIssuesAreReportedOnlyWhileTheVariablesAreRead` |

### Inspection (design §6.6)

File: `operator/internal/images/inspect_test.go` and `operator/cmd/images_test.go`

| #         | Scenario                                                                                                                                                      | Type     | Test                                             |
|-----------|---------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------------|
| U-131     | `Inspect` with an empty query returns what `All` returns                                                                                                      | Positive | `TestInspectWithAnEmptyQueryIsAll`               |
| U-132     | A query object replaces the live object of its name, and its spec image appears with `From: Spec`                                                             | Positive | `TestAQueryObjectReplacesOrAddsOne`              |
| U-133     | A query object that does not exist live is added, and one of a kind the `SpecSource` table does not declare fails `Inspect`                                   | Negative | `TestAQueryObjectReplacesOrAddsOne`              |
| U-134     | A query override applies with `From: Override`, a query cluster override with `From: ClusterOverride` for its cluster alone                                   | Positive | —                                                |
| U-135     | A query override that names no entry, does not parse, or names an entry rejected on this cluster is reported as ignored, never as applied                     | Negative | `TestAQueryOverride`                             |
| U-136     | `Inspect` writes nothing: the fake client records no create, update, or patch, and emits no event                                                             | Negative | `TestInspectWritesNothing`                       |
| U-137     | `Cluster` limits the result to one `StorageCluster`, and `Object` to one object's spec images, and an unknown cluster or object returns an empty result       | Boundary | —                                                |
| ~~U-138~~ | Obsolete: no entry is of `source: spec` (design §4.2)                                                                                                         | Boundary | —                                                |
| U-139     | `images check` exits non-zero when §8.4 ignores any override and zero otherwise, and `--file` checks a file without reading `simplyblock-image-overrides`     | Positive | —                                                |
| U-140     | `images list --environment OpenShift --served groupsnapshot.storage.k8s.io/v1` runs without a cluster client and prints the defaults that environment matches | Positive | `TestImagesListResolvesAStatedEnvironment`       |
| U-141     | `images resolve --object-file -` reads a manifest from standard input and resolves with it as a query object                                                  | Positive | `TestImagesResolveReadsObjectsFromStandardInput` |

### Channels and Their Repositories (design §4.2, §4.3, §4.4, §6.1, §6.6, §11)

File: `operator/internal/images/match_test.go`, `list_test.go`, and
`resolver_test.go`

| #     | Scenario                                                                                                                                                                 | Type     | Test                                                    |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------|
| U-142 | With `SB_IMAGE_CHANNEL=OpenShiftCertified` on OpenShift, `csi-provisioner` resolves to Red Hat's build with `Match` `channel=OpenShiftCertified`                         | Positive | `TestEachSourceIsNamed`                                 |
| U-143 | On OpenShift on `Upstream`, as a Helm installation or OKD, `csi-provisioner` resolves to the upstream image on `quay.io`                                                 | Negative | `TestTheRepositoryIsNotAppliedOnUpstreamOrToAnOverride` |
| U-144 | Under `OpenShiftCertified`, `spdkcsi` resolves to `registry.connect.redhat.com/simplyblock/csi-driver` with the digest the seal resolved                                 | Positive | `TestTheChannelsRepository`                             |
| U-145 | Under `OpenShiftCertified`, `repositories` moves the winning `apiVersion` alternative of the snapshotter, not the default, and keeps that alternative's digest           | Positive | `TestTheChannelsRepository`                             |
| U-146 | `repositories` is not applied on `Upstream`, nor to an override or a spec image under a declared channel                                                                 | Negative | `TestTheRepositoryIsNotAppliedOnUpstreamOrToAnOverride` |
| U-147 | An image a `channel` alternative chose is not moved by `repositories`                                                                                                    | Boundary | `TestTheChannelsRepository`                             |
| U-148 | The completeness check fails on a fixture entry deployed under `OpenShiftCertified` with neither a `channel` alternative nor `repositories`, and passes a rejected entry | Negative | `TestCompletenessUnderADeclaredChannel`                 |
| U-149 | The completeness check fails on a fixture entry that resolves to `registry.redhat.io` on `Upstream`                                                                      | Negative | `TestNoUpstreamImageOnACertifiedRegistry`               |
| U-150 | The tie check enumerates `Upstream` and every declared channel on every distribution, fifty-four combinations for the snapshotter                                        | Boundary | `TestTheTieCheckEnumeratesEveryCombination`             |
| U-151 | `SB_IMAGE_CHANNEL` unset or empty is `Upstream`, and a value the file does not declare stops the operator at startup                                                     | Boundary | `TestTheChannel`                                        |
| U-152 | `images list --environment OpenShift --channel OpenShiftCertified` prints only images on the two Red Hat registries                                                      | Positive | `TestImagesListUnderTheCertifiedChannel`                |

### Tags, Placeholders, and the File in the Image (design §4.2, §5.1–§5.4, §6.1, §11)

File: `operator/internal/images/list_test.go`, `resolver_test.go`, and
`operator/internal/images/seal/seal_test.go`

| #     | Scenario                                                                                                                                                                                    | Type     | Test                                                                    |
|-------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------------------------|
| U-153 | The base-file check accepts `repo:tag` and `repo:tag@digest`, and rejects an image without a tag, a placeholder outside the tag, and a placeholder other than `${release}` and `${version}` | Negative | `TestTheReferenceRules`                                                 |
| U-154 | The seal resolves every `repo:tag` to the manifest-list digest the fixture registry holds, writes `repo:tag@digest`, keeps an image given with a digest, and sets `release`                 | Positive | `TestTheSealResolvesEveryTag`                                           |
| U-155 | A tag the registry does not hold stops the seal, naming the entry                                                                                                                           | Negative | `TestATagTheRegistryLacksStopsTheSeal`                                  |
| U-156 | An image given with a digest the registry does not hold stops the seal                                                                                                                      | Negative | `TestADigestTheRegistryLacksStopsTheSeal`                               |
| U-157 | For the release tag `v26.4.0`, `${release}` is `v26.4.0` and `${version}` is `26.4.0`. For the hotfix tag `v26.4.0-1`, `${version}` is `26.4.0.1`                                           | Boundary | `TestTheSealResolvesEveryTag`, `TestAHotfixTagNamesTheVersionWithADot`  |
| U-158 | The resolver reads the file at `SB_IMAGE_LIST`: a file with `release` is sealed, and one without is the base file                                                                           | Positive | `TestTheResolverReadsTheFileAtTheListPath`                              |
| U-159 | With the base file, a placeholder resolves to the binary's development tag, and an image named by tag alone resolves with an empty `Digest`                                                 | Boundary | `TestPlaceholdersInTheBaseFileFollowTheOperatorImage`                   |
| U-160 | No file at `SB_IMAGE_LIST` stops the operator at startup                                                                                                                                    | Negative | `TestNoFileAtTheListPathStopsTheResolver`                               |
| U-161 | Each related image is `repo@digest` with the `name` `<entry>-<tag>`                                                                                                                         | Positive | `TestTheCertifiedRelatedImages`, `TestTheCommandPrintsTheRelatedImages` |

### Generated Spec Table (design §6.4)

File: `operator/hack/fieldmarkers/fieldmarkers_test.go`

| #     | Scenario                                                                                                                                                                                                                              | Type     | Test                                       |
|-------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-162 | The generator writes one `SpecSource` per kind with a marked field, including the fields of embedded structs, and a marker naming two entries returns the field for both                                                              | Positive | `TestTheImageTableReachesEveryMarkedField` |
| U-163 | A marker naming an entry the base file does not have fails generation                                                                                                                                                                 | Negative | `TestAMarkerNamingNoEntryFails`            |
| U-164 | The generator fails on a fixture `Spec` field ending in `image` that carries no marker, and ignores a `Status` field ending in `Image`                                                                                                | Negative | `TestAnUnmarkedSpecImageFieldFails`        |
| U-165 | `+simplyblock:image=-` exempts `DeploymentImages` on `ClusterDeploymentConfig`, `OperatorOps`, and `StretchedCluster`, and `ControlPlaneOps.spec.upgrade.image`, and the generator still fails on another unmarked `Spec` image field | Boundary | `TestTheCommittedImageTableMatchesTheAPI`  |
| U-166 | The generated file matches the repository's markers                                                                                                                                                                                   | Positive | `TestTheCommittedImageTableMatchesTheAPI`  |
| U-167 | `objectstore-gateway` resolves to the list's default without `For` and with a store whose `spec.image` is empty, and to `spec.image` with `From: Spec` when it is set                                                                 | Positive | `TestTheObjectStoreGatewayDefault`         |

### Channel Declarations (design §4.1, §4.3, §4.4)

File: `operator/internal/images/list_test.go` and `match_test.go`

| #     | Scenario                                                                                                                                                                           | Type     | Test                                       |
|-------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-168 | A `channel` matcher or a `repositories` key that is neither `Upstream` nor declared under `channels` is rejected                                                                   | Negative | `TestUndeclaredChannelsAreRefused`         |
| U-169 | With a fixture second channel declaring its own registry, an entry with a repository for it passes completeness, and one resolving to `registry.connect.redhat.com` under it fails | Negative | `TestASecondChannelChecksItsOwnRegistries` |
| U-170 | An alternative naming `channel: Upstream` matches an installation without `SB_IMAGE_CHANNEL` and none under `OpenShiftCertified`                                                   | Boundary | `TestTwoMatchersBeatOne`                   |

### The FoundationDB Image, the SPDK Chain, and Channel Mirroring (design §4.3, §4.4, §5.4, §8.7, §11)

File: `operator/internal/controllers/controlplane/fdbimage_test.go`,
`operator/internal/controllers/controlplane/images_test.go`,
`operator/internal/images/list_test.go`, and `resolver_test.go`

| #     | Scenario                                                                                                                                                                                                                                                     | Type     | Test                                                                                              |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------------------------------------|
| U-171 | The `FoundationDBCluster` the control plane writes carries an `imageConfigs` entry with the mirrored repository plus `@sha256` as `baseImage`, the database version as `version`, and the digest's hex part as `tag`, whose `Image()` is `repo@sha256:<hex>` | Positive | `TestTheDatabaseIsPulledByTheMonitorsDigest`                                                      |
| U-172 | The validation fails when the tag of `fdb-kubernetes-monitor` differs from the FoundationDB version the control plane writes                                                                                                                                 | Negative | `TestTheFoundationDBMonitorTagIsTheDatabaseVersion`, `TestTheMonitorTagIsTheDatabaseVersion`      |
| U-173 | From Phase 3, `ultra` resolves to the list's image when `status.defaultSpdkImage` names another, and to a per-cluster key above both                                                                                                                         | Boundary | `TestTheListsUltraComesBeforeTheControlPlanesDefault`, `TestTheStoragePlaneWaitsForTheListsUltra` |
| U-174 | With a resolution without a digest (a base-file image named by tag, or an override without a digest), the `imageConfigs` entry has the bare repository as `baseImage` and the image's tag as `tag`, and `Image()` is `repo:<tag>`                            | Boundary | `TestADatabaseImageWithoutADigestIsPulledByItsTag`                                                |
| U-175 | With `SB_IMAGE_MIRROR_REGISTRY` set under `OpenShiftCertified`, no image is rewritten: a Red Hat sidecar alternative, an image `repositories` moved, an override, and a per-cluster key all have `Image` equal to `Unmirrored`                               | Negative | `TestAChannelWithoutMirrorIgnoresTheMirror`                                                       |
| U-176 | With `SB_IMAGE_MIRROR_REGISTRY` set on `Upstream`, the same entries are rewritten                                                                                                                                                                            | Positive | `TestTheMirrorRewrite`                                                                            |
| U-177 | `SB_IMAGE_MIRROR_REGISTRY` set under a channel with `mirror: false` starts the operator with an `ImageMirrorIgnored` warning, and a channel without `mirror` rewrites as `Upstream` does                                                                     | Boundary | `TestAChannelWithoutMirrorIgnoresTheMirror`                                                       |


### Version Matching, Channel Scope, Pull References, and the Node Agent's Default (design §4.3, §4.4, §5.4, §6.2, §6.4, §8.6, §8.7)

File: `operator/internal/images/match_test.go`, `list_test.go`,
`resolution_test.go`, `spec_test.go`, and `resolver_test.go`;
`operator/internal/controllers/controlplane/fdbimage_test.go`; and, for U-184,
the chart rendered with `helm template`.

| #         | Scenario                                                                                                                                                                                                     | Type     | Test                                                                                                                                                                                                                                                                                 |
|-----------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-178     | With `v1beta2` and `v1` both served, the snapshotter's `apiVersion v1` alternative matches, `apiVersion v1beta2` does not, and the tie check reports no tie                                                  | Positive | `TestTheNewestServedVersionMatches`, `TestTheTieCheckEnumeratesEveryCombination`                                                                                                                                                                                                     |
| U-179     | The completeness check reads a declared channel on its `environment` only: an EKS-only entry without `repositories` passes under `OpenShiftCertified`, and an entry deployed on OpenShift without them fails | Boundary | `TestCompletenessReadsTheChannelsEnvironmentOnly`                                                                                                                                                                                                                                    |
| U-180     | `SamePullReference` is true for `repo:tag@sha256:a` and `repo@sha256:a`, and false for the same digest in another repository or on another registry, where `SameImage` is true                               | Boundary | `TestSameImageAndSamePullReference`                                                                                                                                                                                                                                                  |
| U-181     | `DefaultFrom` applies only where no field, key, or override names `node-agent`, and a resolution from it carries `From: ControlPlane`                                                                        | Positive | `TestTheNodeAgentFollowsTheControlPlaneBelowEveryOverride`                                                                                                                                                                                                                           |
| U-182     | During a FoundationDB version change, the `FoundationDBCluster` keeps the previous release's pinned config for the running version beside the new release's, and carries no config with a bare repository    | Positive | `TestAVersionChangeKeepsTheRunningVersionsPinnedImage`, `TestOnTheSameVersionOnlyTheNewReleasesImageIsKept`, `TestAVersionlessConfigOfAnEarlierReleaseIsKeptForTheRunningVersion`, `TestTheReconcilerKeepsTheRunningVersionsImage`, `TestTheInstallStepKeepsTheRunningVersionsImage` |
| ~~U-183~~ | Superseded by U-173: from Phase 3 the list's `ultra` decides above `status.defaultSpdkImage`                                                                                                                 | Negative | —                                                                                                                                                                                                                                                                                    |
| U-184     | A non-default `image.rebalancer` renders into `overrides.yaml` as the `rebalancer` override, and `images.overrides` naming `rebalancer` wins over it                                                         | Positive | —                                                                                                                                                                                                                                                                                    |

---

## 2. Integration Tests

The ConfigMap reconciler and one deploying controller (`SimplyblockDriver`) run
against `envtest`, with a resolver built from fixture files.

The reconciler's tests are in
`operator/internal/controllers/imagelist/imagelist_controller_test.go` and
`setup_test.go`.

### ConfigMap Lifecycle (design §8.1, §8.2)

| #    | Scenario                                                                                                                                                   | Type     | Test                                                                                                           |
|------|------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------------------------------------------------|
| I-01 | No ConfigMaps: the operator creates `simplyblock-images` with `resolved.yaml` resolved, and creates no `simplyblock-image-overrides`                       | Positive | `TestTheOperatorCreatesItsConfigMapAndNotTheOverrides`, `TestTheReconcilerRunsAtStartupAndFollowsTheOverrides` |
| I-02 | An existing `simplyblock-image-overrides`: the operator writes `resolved.yaml` into `simplyblock-images` and leaves the overrides ConfigMap byte-identical | Negative | `TestTheInstallationsConfigMapIsLeftAsWritten`                                                                 |
| I-03 | `simplyblock-images` is deleted: it is recreated, and a document's key returns at the document's next reconcile                                            | Positive | —                                                                                                              |
| I-04 | `resolved.yaml` or `defaults.yaml` is edited: it is rewritten, with an `ImageResolutionRestored` event                                                     | Negative | `TestAnEditedRecordIsRestored`                                                                                 |
| I-05 | The operator runs in a custom namespace: both ConfigMaps are read there and `simplyblock-images` is created there, and those in `simplyblock` are ignored  | Positive | `TestOnlyTheOperatorsNamespaceIsRead`                                                                          |
| I-06 | A served group version appears: `resolved.yaml` follows within one cache window                                                                            | Positive | —                                                                                                              |

### Changes and Rollouts (design §8.5)

| #    | Scenario                                                                                                                                           | Type     | Test                                                                                    |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------------------------------------------|
| I-07 | An override for `csi-provisioner` updates the controller StatefulSet's container image, with an `ImageChanged` event                               | Positive | —                                                                                       |
| I-08 | An override for an entry no workload runs on this cluster changes no workload                                                                      | Negative | —                                                                                       |
| I-09 | An override for `ultra` changes no workload, records `pending: true`, and emits `ImageChangePending`                                               | Negative | `TestAPendingEntryIsRecordedReportedAndCounted`, `TestAnUltraTheNodesDoNotRunIsPending` |
| I-10 | Removing an override returns the workload to the release default                                                                                   | Positive | —                                                                                       |
| I-11 | An override equal to the release default changes no workload and emits no event                                                                    | Boundary | —                                                                                       |
| I-12 | A `SimplyblockDriver` with `spec.sidecarImages.provisioner` keeps its image when an override for `csi-provisioner` is set                          | Negative | —                                                                                       |
| I-27 | An override that names the running image in another form (`repo@sha256:a` for `repo:tag@sha256:a`) changes no workload and emits no `ImageChanged` | Boundary | —                                                                                       |
| I-28 | `pending` for an override of `ultra` stays true while the storage nodes report the old digest, and clears once they report the new one             | Positive | `TestAnUltraTheNodesDoNotRunIsPending`                                                  |

### Startup (design §11)

| #    | Scenario                                                                                                                          | Type     | Test                                                                                    |
|------|-----------------------------------------------------------------------------------------------------------------------------------|----------|-----------------------------------------------------------------------------------------|
| I-13 | A release version whose image carries the base file starts, pulls images named by tag by their tag, and emits `ImageListUnsealed` | Negative | `TestAReleaseOnTheBaseFileWarns`, `TestPlaceholdersInTheBaseFileFollowTheOperatorImage` |
| I-14 | A sealed file that does not parse stops the operator at startup                                                                   | Negative | —                                                                                       |
| I-15 | A development version whose image carries the base file starts without the warning                                                | Boundary | —                                                                                       |

### Metrics (design §12)

| #    | Scenario                                                                                                  | Type     | Test                                            |
|------|-----------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------|
| I-16 | `simplyblock_images_info` carries one series per deployed entry, with `from` set correctly                | Positive | `TestTheImagesInfoMetric`                       |
| I-17 | `simplyblock_images_overrides_ignored_count` counts the ignored overrides, and returns to zero when fixed | Positive | `TestIgnoredOverridesAreReportedOnce`           |
| I-18 | `simplyblock_images_sealed_state` reads 1 with a sealed file and 0 without                                | Positive | —                                               |
| I-19 | `simplyblock_images_pending_state` reads 1 for a pending `rollout: Upgrade` entry and 0 otherwise         | Positive | `TestAPendingEntryIsRecordedReportedAndCounted` |

### Per-Cluster Overrides (design §8.5, §8.7, §9.2)

| #    | Scenario                                                                                                                                                                 | Type     | Test                                                   |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------------------------|
| I-20 | A cluster key that changes `ultra` records it as pending under `clusters` for that cluster alone, and the other cluster's `StorageNode` objects keep their desired image | Positive | `TestAClusterKeysPendingIsRecordedForThatClusterAlone` |
| I-21 | A key for a cluster that does not exist emits `ImageOverrideUnused`, and applies once that `StorageCluster` is created                                                   | Negative | —                                                      |
| I-22 | Deleting a `StorageCluster` leaves its key unchanged, removes the cluster from `clusters` in `resolved.yaml`, and emits `ImageOverrideUnused`                            | Negative | —                                                      |
| I-23 | A change to a cluster key enqueues that cluster's objects alone, and a change to `overrides.yaml` enqueues every cluster's (enqueue count)                               | Boundary | —                                                      |
| I-24 | `simplyblock_images_info` and `simplyblock_images_pending_state` carry the `cluster` label for a per-cluster resolution, and an empty one for the installation's         | Positive | —                                                      |

### Rejection in `simplyblock-images` (design §8.1, §8.4)

| #    | Scenario                                                                                                                                                                                  | Type     | Test                                  |
|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------|
| I-25 | On OpenShift, `resolved.yaml` records the snapshot controller as `rejected: true` with the rejecting alternative in `from`, and `simplyblock_images_info` carries an empty `image` for it | Positive | —                                     |
| I-26 | Adding an override for the snapshot controller on OpenShift leaves `resolved.yaml` unchanged, emits `ImageOverrideIgnored`, and creates no Deployment                                     | Negative | `TestIgnoredOverridesAreReportedOnce` |

### Spec Images in `simplyblock-images` (design §6.4, §8.1, §9.2)

| #    | Scenario                                                                                                                                                                             | Type     | Test                                 |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|--------------------------------------|
| I-29 | Setting `spec.sidecarImages.provisioner` on the `SimplyblockDriver` adds it under `objects` in `resolved.yaml` with `from: Spec`, and the controller StatefulSet runs the same image | Positive | —                                    |
| I-30 | Clearing the field removes the object from `objects`, and deleting the object does too                                                                                               | Negative | `TestSpecImagesAreRecordedPerObject` |
| I-31 | Restarting the operator writes `resolved.yaml` byte-identical, with no reconcile of the deploying controllers in between                                                             | Boundary | `TestARestartRewritesNothing`        |
| I-32 | Two `SimplyblockDriver` objects of one name in two namespaces are recorded under two keys                                                                                            | Negative | `TestSpecImagesAreRecordedPerObject` |

### Upgrade Comparison (design §8.3)

| #    | Scenario                                                                                                                                                                                              | Type     | Test                             |
|------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------|
| I-33 | `defaults.yaml` from release A, operator of release B moving `csi-provisioner`: the controller StatefulSet rolls, `ImageDefaultChanged` names both images, and `defaults.yaml` then carries release B | Positive | —                                |
| I-34 | Release B moving `ultra`: nothing restarts, the entry is pending, and `ImageDefaultChanged` says it waits for the upgrade operation                                                                   | Positive | —                                |
| I-35 | Release B moving `csi-provisioner` while `overrides.yaml` overrides it: no workload changes, and `ImageDefaultChanged` says the default moved under the override                                      | Negative | —                                |
| I-36 | A restart on the same release emits no `ImageDefaultChanged` and leaves `defaults.yaml` byte-identical                                                                                                | Negative | `TestARestartRewritesNothing`    |
| I-37 | A failed write of `defaults.yaml` after the comparison: the next start repeats it, and the moved workload rolls once                                                                                  | Boundary | —                                |
| I-38 | No `defaults.yaml` (a first install, or an upgrade into Phase 3): no comparison, no `ImageDefaultChanged`, and the key is written                                                                     | Boundary | `TestAFirstStartComparesNothing` |

### Deployment Documents (design §8.8)

File: `operator/internal/controllers/deployment/expansion_images_test.go`, against `envtest`.

| #    | Scenario                                                                                                                                                                                                                                                                                                                                                                                           | Type     | Test |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| I-39 | A document with the `spdk`, `spdkProxy`, `nodeAgent`, and `talosctl` slots creates the cluster's key in `simplyblock-images` with `ultra`, `spdk-proxy`, `node-agent`, `talosctl`, and `writtenBy`, leaves every created node's `spec.config.spdkImage` and `spdkProxyImage` and the cluster's `spec.storageNodes.image` and `talosctlImage` empty, and sets the slots' pull policies on the nodes | Positive | —    |
| I-40 | `resolved.yaml` records the cluster's `ultra` under `clusters` with `from: ClusterOverride`                                                                                                                                                                                                                                                                                                        | Positive | —    |
| I-41 | The same document expanded again, with a changed `spdk` slot, rewrites its own key, and the change is pending until the upgrade operation                                                                                                                                                                                                                                                          | Positive | —    |
| I-42 | The installation's key in `simplyblock-image-overrides` with another `ultra` and no `writtenBy`: the expansion writes nothing, emits `ImageOverrideConflict` on the document, and reports the conflict in its status                                                                                                                                                                               | Negative | —    |
| I-43 | The installation's key in `simplyblock-image-overrides` with the document's own images: nothing written and no conflict                                                                                                                                                                                                                                                                            | Boundary | —    |
| I-44 | A growth document whose `spdk` slot differs from the key the first document wrote: conflict, and no node of the growth gets a per-node image                                                                                                                                                                                                                                                       | Negative | —    |
| I-45 | A document stating no slot writes no key                                                                                                                                                                                                                                                                                                                                                           | Negative | —    |
| I-46 | Deleting the document leaves the key and the images the cluster runs unchanged                                                                                                                                                                                                                                                                                                                     | Negative | —    |

### Phase 3 and Watch Filters (design §8.2, §8.3, §8.5, §9.2)

| #    | Scenario                                                                                                                                                                                 | Type     | Test                                                                                         |
|------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------------------------------|
| I-47 | Upgrading into Phase 3 with `SB_NUMA_PLUGIN_IMAGE` set: the created `simplyblock-image-overrides` names that image in `overrides.yaml`, and the NUMA plugin keeps running it             | Positive | `TestTheEnvironmentVariablesMoveIntoTheOverridesConfigMap`                                   |
| I-48 | A `rollout: Auto` entry in the middle of its rollout is never recorded as pending                                                                                                        | Negative | `TestAnAutoEntryIsNeverPending`, `TestTheNodeAgentIsNeverPending`                            |
| I-49 | Release B moves `ultra`, cluster `a` has a key for it and cluster `b` has none: `b` becomes pending, `a` is unchanged, and one `ImageDefaultChanged` names both clusters and their cases | Positive | —                                                                                            |
| I-50 | The operator's write of `resolved.yaml` or `defaults.yaml` enqueues no object of a deploying controller (enqueue count zero)                                                             | Negative | —                                                                                            |
| I-51 | `images resolve` with no flags, run against the cluster, prints `resolved.yaml` as `simplyblock-images` holds it                                                                         | Positive | —                                                                                            |
| I-52 | An `ObjectStore` without `spec.image` is admitted by the CRD, and its gateway Deployment runs the list's `objectstore-gateway` image                                                     | Positive | `TestAGatewayWithoutAnImageRunsTheListsDefault`, `TestAnObjectStoreWithoutAnImageIsAdmitted` |

### Two ConfigMaps and the Phase 3 Move (design §8.1, §8.2, §8.7, §14)

| #    | Scenario                                                                                                                                                                        | Type     | Test                                        |
|------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------|
| I-53 | `simplyblock-image-overrides` is deleted: no override applies, the release defaults return, and the operator does not recreate it                                               | Negative | `TestTheMigrationRunsOnceAndDeletionSticks` |
| I-54 | The installation's key and a document's key for one cluster name different `ultra` images: the installation's decides, and `resolved.yaml` records it                           | Boundary | —                                           |
| I-55 | First start of Phase 3 with the cluster's document present: its slots go into the key with `writtenBy`, node and cluster fields equal to them are cleared, and no node restarts | Positive | —                                           |
| I-56 | As I-55 with one node's `spdkImage` set to another image: that field stays and keeps deciding for the node, with `ImageFieldKept` on it                                         | Negative | —                                           |
| I-57 | First start of Phase 3 with the document gone and every node on one image: the image goes into the key without `writtenBy`, and the fields are cleared                          | Positive | —                                           |
| I-58 | As I-57 with the nodes on two images: nothing moves, and `ImageFieldKept` names the nodes                                                                                       | Negative | —                                           |


### Override ConfigMap Events, Rollout Convergence, and Moved References (design §6.2, §8.5, §9.2)

| #        | Scenario                                                                                                                                                                                      | Type     | Test |
|----------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| I-59     | Creating `simplyblock-image-overrides` with an override for `csi-provisioner` where none existed enqueues the driver and updates its StatefulSet, and deleting it returns the release default | Positive | —    |
| ~~I-60~~ | Withdrawn: `node-agent` is not recorded as pending, since its DaemonSet rolls a new image itself (design §8.5)                                                                                | Boundary | —    |
| I-61     | An override moved from `quay.io/x@sha256:a` to `mirror.example.com/x@sha256:a` rolls the workload and emits `ImageChanged`                                                                    | Positive | —    |

---

## 3. Pipeline Tests

The seal job and the publication steps run against a local registry holding
fixture images, as the release workflow would.

### Seal and Release (design §5)

| #        | Scenario                                                                                                                                              | Type     | Test |
|----------|-------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| P-01     | The sealed operator image is the build image plus one layer holding `/etc/simplyblock/images.yaml`                                                    | Positive | —    |
| P-02     | The binary in the sealed image is byte-identical to the one in the build image                                                                        | Positive | —    |
| ~~P-03~~ | Superseded by P-09: no build job writes a fragment (design §5.1)                                                                                      | Negative | —    |
| ~~P-04~~ | Superseded by P-10: the seal resolves tags, so a rerun reseals (design §5.1)                                                                          | Negative | —    |
| P-05     | `make bundle` writes `relatedImages` from the sealed file and from nothing else                                                                       | Positive | —    |
| P-06     | The OLM bundle carries neither `simplyblock-images` nor `simplyblock-image-overrides`                                                                 | Negative | —    |
| P-07     | The certified bundle's `relatedImages` list the four `ose-csi-*` images and every other image on `registry.connect.redhat.com`, and none on `quay.io` | Positive | —    |
| ~~P-08~~ | Withdrawn: the seal does not check channel repositories, because the component images are certified after the release (design §5.3)                   | Negative | —    |
| P-09     | A release tag one build failed to push stops the seal before anything is published                                                                    | Negative | —    |
| P-10     | A rerun of a release reseals with the digests the rerun pushed, and the sealed file names the images the release ships                                | Positive | —    |
| P-11     | The release asset `images.yaml` is byte-identical to `/etc/simplyblock/images.yaml` in the sealed operator image                                      | Positive | —    |
| P-12     | The image `build-operator` pushes carries the base file at `/etc/simplyblock/images.yaml`, and the sealed layer replaces it                           | Positive | —    |

---

## 4. E2E Tests

Live clusters, installed from a release candidate.

### Air-Gapped Installation (design §2, §5.4)

| #    | Scenario                                                                                                                                               | Type     | Test |
|------|--------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-01 | Vanilla Kubernetes with no registry access except a mirror filled from `images.txt`: every workload starts                                             | Positive | —    |
| E-02 | Disconnected OpenShift with the certified bundle mirrored by `oc-mirror`: every workload starts from the mirror, and no image is pulled from `quay.io` | Positive | —    |
| E-03 | The same OpenShift cluster with one image missing from the mirror: the workload reports `ImagePullBackOff`, and `simplyblock-images` names the image   | Negative | —    |
| E-04 | An operator upgrade moves every sidecar without an override, and keeps the overridden one                                                              | Positive | —    |
| E-05 | An operator upgrade that changes `ultra` restarts no storage node until the upgrade operation runs                                                     | Negative | —    |
| E-06 | OKD with a Helm installation: the driver starts, and no pod names an image on `registry.redhat.io` or `registry.connect.redhat.com`                    | Negative | —    |
| E-07 | OpenShift with a Helm installation whose pull secret holds no Red Hat credential: the driver starts on the upstream sidecars                           | Negative | —    |
| E-08 | Disconnected OpenShift: the FoundationDB processes run `repo@sha256:…` from the mirror through the `ImageDigestMirrorSet`                              | Positive | —    |

---

## 5. Manual Scenarios and Test Concepts

### M-01: Helm Upgrade Beside the Operator's ConfigMap

**Design reference:** design §8.1, §8.6

**What to verify:** `helm upgrade` and `helm rollback` change only
`simplyblock-image-overrides`, and leave `simplyblock-images` alone.

**Test concept:**
1. Install the chart with one override in `images.overrides`.
2. Wait for the operator to write `resolved.yaml`.
3. Run `helm upgrade` with a changed override, then `helm rollback`.
4. After each, assert `overrides.yaml` matches the release's values, and
   `simplyblock-images` still holds a current `resolved.yaml`.

---

## 6. Axis Coverage

| Axis                 | Values covered                                                                                                                                                                        | IDs                                                              | Not covered                                              |
|----------------------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------------------------------------------------------------|----------------------------------------------------------|
| Distribution         | Vanilla, OpenShift, EKS, every value (exhaustive)                                                                                                                                     | U-11, U-15, U-17, U-21, U-23, U-93, U-100, E-01, E-02            | Talos and EKS end to end                                 |
| Channel              | `Upstream`, `OpenShiftCertified`, a fixture second channel                                                                                                                            | U-142, U-143, U-150, U-151, U-169, U-170, P-07, E-02, E-06, E-07 | —                                                        |
| Served API state     | none, one version, several versions, other version, resource missing from a served version, changing                                                                                  | U-14, U-18, U-22, U-31, U-63, U-65, U-66, U-75, I-06             | a version removed while the operator runs                |
| Build kind           | release sealed, release with the base file, development                                                                                                                               | U-158, U-159, U-160, I-13, I-15, P-12                            | —                                                        |
| Network              | connected, air-gapped                                                                                                                                                                 | I-07, E-01, E-02, E-03, E-08                                     | air-gapped without `SB_IMAGE_MIRROR_REGISTRY` on vanilla |
| Operator namespace   | default, custom                                                                                                                                                                       | I-01, I-05                                                       | —                                                        |
| StorageCluster count | one, two in one namespace, two of one name in two namespaces                                                                                                                          | U-82, U-84, U-85, I-20                                           | —                                                        |
| Precedence layer     | object field, installation's per-cluster key, document's per-cluster key, override, environment variable before Phase 3, sealed file, base file, control plane's default, query layer | U-158, U-26, U-32, U-82, U-110, U-128, U-134, U-173, I-12, I-54  | —                                                        |
| Detection            | discovery, RESTMapper                                                                                                                                                                 | U-58 … U-68, U-69 … U-72                                         | —                                                        |
| Rollout              | `Auto`, `Upgrade`                                                                                                                                                                     | I-07, I-09, I-48, E-04, E-05                                     | —                                                        |

---

## 7. Coverage Summary

| Class       | Scenarios | Covered | Not covered                                                                                                                               |
|-------------|-----------|---------|-------------------------------------------------------------------------------------------------------------------------------------------|
| Unit        | 221       | 187     | U-31, U-39, U-81, U-92, U-95, U-101, U-102, U-127, U-134, U-137, U-139, U-184                                                             |
| Integration | 61        | 21      | I-03, I-06 … I-08, I-10 … I-12, I-14, I-15, I-18, I-21 … I-25, I-27, I-29, I-33 … I-35, I-37, I-39 … I-46, I-49 … I-51, I-54 … I-59, I-61 |
| Pipeline    | 12        | 0       | P-01 … P-12                                                                                                                               |
| E2E         | 8         | 0       | E-01 … E-08                                                                                                                               |
| Manual      | 1         | 0       | M-01                                                                                                                                      |

---

## 8. What Is Not Yet Covered

| #                                                                                                                                         | Gap                                                   | Reason                                                                                                                                                                                 |                                                                                                                |
|-------------------------------------------------------------------------------------------------------------------------------------------|-------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------|
| U-31, U-39, U-81, U-92, U-95, U-101, U-102, U-127, U-134, U-137, U-139, U-184                                                             | Every unit scenario not yet implemented               | Phases 1 to 3 hold them: the seal and publication (Phase 2), the image ConfigMaps, per-cluster keys, and the upgrade comparison (Phase 3), and the cases that need a live upgrade path |                                                                                                                |
| I-03, I-06 … I-08, I-10 … I-12, I-14, I-15, I-18, I-21 … I-25, I-27, I-29, I-33 … I-35, I-37, I-39 … I-46, I-49 … I-51, I-54 … I-59, I-61 | Every integration scenario not yet implemented        | The image ConfigMaps and their reconciler come with Phase 3, and the startup tests need the manager run                                                                                | `TestTheOperatorCreatesItsConfigMapAndNotTheOverrides`, `TestTheReconcilerRunsAtStartupAndFollowsTheOverrides` |
| P-01 … P-12                                                                                                                               | Every pipeline scenario                               | The seal job does not exist. Needs a workflow test harness with a local registry                                                                                                       |                                                                                                                |
| E-01 … E-08                                                                                                                               | Every end-to-end scenario                             | Needs a release candidate and air-gapped lab clusters                                                                                                                                  |                                                                                                                |
| M-01                                                                                                                                      | Helm upgrade beside the operator's ConfigMap          | Needs a Helm installation on a lab cluster                                                                                                                                             |                                                                                                                |
| —                                                                                                                                         | Signing and signature verification (design Phase 4)   | Blocked by the unified release workflow. Scenarios follow with it                                                                                                                      |                                                                                                                |
| —                                                                                                                                         | Talos and EKS end to end                              | Their resolution differs only in which alternatives match, which U-11 enumerates                                                                                                       |                                                                                                                |
| —                                                                                                                                         | A served version removed while the operator runs      | Removing a CRD version a workload depends on is outside what the design handles                                                                                                        |                                                                                                                |
| —                                                                                                                                         | Air-gapped vanilla cluster without the mirror rewrite | Needs a cluster-wide registry redirect (containerd mirror) in the lab                                                                                                                  |                                                                                                                |
