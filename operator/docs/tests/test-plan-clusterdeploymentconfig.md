<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Test Plan: ClusterDeploymentConfig and OperatorOps

Related design: [`designs/crd-redesign/design-clusterdeploymentconfig.md`](../designs/crd-redesign/design-clusterdeploymentconfig.md)

Scope is the operator, its webhooks, and the Kubernetes surface this repository
builds. The control plane (`sbcli`) is a dependency, faked at the boundary: what
a row asserts is the operator's response to an answer, never the control plane's
own behavior.

Scenario IDs are permanent and are never reused or renumbered. A `—` in the
`Test` column means nothing implements the scenario yet, and every such row
reappears in §6 with its reason.

Both kinds are new, so every row is a specification rather than a gap against
shipped behavior. Nothing here has a shipped spelling to name.

| Class       | Prefix | Harness                                                                |
|-------------|--------|------------------------------------------------------------------------|
| Unit        | `U-`   | No cluster: pure functions, a fake `client.Client`, and a mock backend |
| Integration | `I-`   | Full reconcile loop against `envtest` and a mock backend               |
| E2E         | `E-`   | Live simplyblock deployment, real workers with real devices            |
| Manual      | `M-`   | Needs failure injection or orchestration not automated yet             |

---

## 1. Unit Tests

Pure functions and single reconcile calls against a fake client. Expansion is a
pure function of a document plus the cluster's current state, which is why most
of this document's behavior lands here.

### Draft Validation (design §4.1)

File: `operator/internal/controllers/deployment/clusterdeploymentconfig_validate_test.go`

| #    | Scenario                                                                     | Type     | Test |
|------|------------------------------------------------------------------------------|----------|------|
| U-01 | A valid draft: `AwaitingApproval` emitted, phase stays `Draft`               | Positive | —    |
| U-02 | A draft naming a worker that does not exist: `WorkerNotFound`, still `Draft` | Negative | —    |
| U-03 | A draft naming a device no node advertises: `DeviceNotFound`, still `Draft`  | Negative | —    |
| U-04 | A draft is never expanded, whatever it contains                              | Negative | —    |
| U-05 | Validation writes what it found to `status.message` and nothing else         | Positive | —    |
| U-06 | One worker in two groups of one node set: rejected as ambiguous              | Negative | —    |
| U-07 | One worker in two node sets: rejected for the same reason                    | Negative | —    |
| U-08 | A node set with no groups: rejected by `MinItems`                            | Boundary | —    |
| U-09 | A group with no workers: rejected by `MinItems`                              | Boundary | —    |
| U-10 | `AwaitingApproval` is emitted once, not on every reconcile                   | Boundary | —    |
| U-11 | A draft that becomes valid after an edit: the event is emitted then          | Positive | —    |

### Expansion (design §4.2, §6)

File: `operator/internal/controllers/deployment/clusterdeploymentconfig_expand_test.go`

| #        | Scenario                                                                                                  | Type     | Test                                                                                         |
|----------|-----------------------------------------------------------------------------------------------------------|----------|----------------------------------------------------------------------------------------------|
| U-12     | One group of two workers, one socket, one node per socket: two `StorageNode` objects                      | Positive | —                                                                                            |
| U-13     | The same on a two-socket layout: four objects, slots 0 and 1 per worker                                   | Positive | —                                                                                            |
| U-14     | `nodesPerSocket` of 2 on two sockets: four slots per worker                                               | Boundary | —                                                                                            |
| U-15     | Each node carries its group's device selection                                                            | Positive | —                                                                                            |
| U-16     | Each node carries the cluster block's sizing in `spec.config.sizing`                                      | Positive | —                                                                                            |
| U-17     | Each node carries `spec.nodeSet` naming the set it was declared in                                        | Positive | —                                                                                            |
| U-18     | Each node carries a controller reference to the `StorageCluster`, not to the config                       | Positive | —                                                                                            |
| ~~U-19~~ | Two node sets with different sizing. Withdrawn: sizing is the cluster's, and a set has none to differ in  | —        | —                                                                                            |
| U-20     | Re-entering `CreatingNodes` with every node present: nothing is created                                   | Negative | —                                                                                            |
| U-21     | Re-entering with half the nodes present: only the missing slots are created                               | Positive | —                                                                                            |
| U-22     | `status.clusterRef` and `status.nodeRefs` record what was produced                                        | Positive | —                                                                                            |
| U-23     | The expansion finishes without waiting for a node to be provisioned                                       | Positive | —                                                                                            |
| U-24     | A cluster whose creation fails: the phase becomes `Failed` with the reason                                | Negative | —                                                                                            |
| U-25     | `AwaitingCluster` holds until `status.uuid` is set                                                        | Negative | —                                                                                            |
| U-26     | A step's deadline expires: `StepDeadlineExceeded`, phase does not advance                                 | Boundary | —                                                                                            |
| U-231    | A document reaching `Expanded` carries no step                                                            | Positive | `TestAnExpandedDocumentCarriesNoStep`                                                        |
| U-185    | The template's `nodeProvisioningBudget` reaches the cluster the expansion creates                         | Positive | `TestTheProvisioningBudgetReachesTheCreatedCluster`                                          |
| U-186    | A template stating no budget leaves the field unset, so the cluster's default decides it                  | Negative | `TestAnUnstatedProvisioningBudgetIsNotInvented`                                              |
| U-223    | `CreatingNodes` maps every group's `failureDomain` into the cluster's `status.failureDomains`             | Positive | `TestCreatingNodesMapsTheDocumentsFailureDomains`                                            |
| U-224    | A growth document adds its new labels and keeps every index already assigned                              | Positive | `TestAGrowthDocumentExtendsTheClustersMapping`                                               |
| U-225    | New labels are indexed in name order, from the lowest free index                                          | Positive | `TestFailureDomainLabelsAreIndexedInNameOrder`                                               |
| U-226    | A numeric label claims its own index when it is free, and the next free one when it is not                | Boundary | `TestANumericLabelClaimsItsOwnIndex`, `TestANumericLabelWhoseIndexIsTakenGetsTheNextFreeOne` |
| U-227    | A document declaring no failure domain writes no mapping                                                  | Negative | `TestADocumentWithoutFailureDomainsMapsNothing`                                              |
| U-228    | A document whose labels exceed the 256 a cluster maps: refused at validation with `TooManyFailureDomains` | Negative | `TestADocumentWithMoreFailureDomainsThanTheMappingHoldsIsRefused`                            |
| U-229    | A document with exactly 256 labels: accepted                                                              | Boundary | `TestADocumentFillingTheMappingExactlyIsAccepted`                                            |
| U-230    | A growth document is counted against the labels its cluster has already mapped                            | Boundary | `TestAGrowthDocumentIsCountedAgainstTheClustersMapping`                                      |

### Create-Only Semantics (design §6)

| #    | Scenario                                                                        | Type     | Test |
|------|---------------------------------------------------------------------------------|----------|------|
| U-27 | No existing cluster, no `clusterRef`: the cluster and all nodes are created     | Positive | —    |
| U-28 | An existing cluster, no `clusterRef`: refused with `ClusterExists`, `Failed`    | Negative | —    |
| U-29 | An existing cluster named by `clusterRef`: only missing nodes are added         | Positive | —    |
| U-30 | No existing cluster but `clusterRef` set: refused with `ClusterNotFound`        | Negative | —    |
| U-31 | A second config adding a rack to an existing cluster: only the rack is created  | Positive | —    |
| U-32 | A node set omitted from a later config: nothing is drained or removed           | Negative | —    |
| U-33 | A device removed from a group in a later config: the existing node is untouched | Negative | —    |
| U-34 | A later config whose group changes a device list: no node is rewritten          | Negative | —    |

### Approval (design §5)

| #     | Scenario                                                                        | Type       | Test                                                |
|-------|---------------------------------------------------------------------------------|------------|-----------------------------------------------------|
| U-35  | `spec.approved` false: expansion is never entered                               | Negative   | —                                                   |
| U-36  | `spec.approved` set true: expansion begins on the next reconcile                | Positive   | —                                                   |
| U-37  | The `ready-to-deploy` label is written on an approved config                    | Positive   | —                                                   |
| U-38  | The `ready-to-deploy` label is read from nowhere: setting it alone does nothing | Negative   | —                                                   |
| U-39  | Expansion is held while the `ControlPlane` is not `Ready`                       | Negative   | —                                                   |
| U-40  | The `ControlPlane` becomes `Ready`: the held expansion proceeds unattended      | Positive   | —                                                   |
| U-41  | No `ControlPlane` at all: held with a clear reason, not failed                  | Negative   | —                                                   |
| U-178 | A `Degraded` control plane answers, so the expansion proceeds                   | Regression | `TestADegradedControlPlaneDoesNotHoldTheDeployment` |
| U-179 | An `Available` control plane proceeds                                           | Positive   | `TestAnAvailableControlPlaneProceeds`               |
| U-180 | An `Unavailable` control plane holds, with a reason                             | Negative   | `TestAnUnavailableControlPlaneHolds`                |
| U-181 | A control plane still being installed, or reporting no phase, holds             | Boundary   | `TestAControlPlaneStillBeingBuiltHolds`             |
| U-182 | A run naming workers inspects those and no others                               | Positive   | `TestOnlyTheNamedWorkersAreInspected`               |
| U-183 | A named worker that does not exist is announced, not silently dropped           | Regression | `TestANamedWorkerThatDoesNotExistIsAnnounced`       |
| U-184 | Naming no worker keeps nothing, and the caller skips the filter                 | Boundary   | `TestNamingNoWorkerKeepsNothing`                    |

### Deletion (design §4.3)

| #    | Scenario                                                                | Type     | Test |
|------|-------------------------------------------------------------------------|----------|------|
| U-42 | Deleting an `Expanded` config: the cluster and its nodes are untouched  | Negative | —    |
| U-43 | Deleting a `Draft`: nothing was created, nothing is removed             | Negative | —    |
| U-44 | The config carries no finalizer, so deletion is immediate               | Boundary | —    |
| U-45 | No object created by the expansion has an owner reference to the config | Negative | —    |

### Discovery (design §8)

File: `operator/internal/controllers/deployment/operatorops_discover_test.go`

| #        | Scenario                                                                                                     | Type     | Test |
|----------|--------------------------------------------------------------------------------------------------------------|----------|------|
| U-46     | Three workers with identical devices: one group of three                                                     | Positive | —    |
| U-47     | Two workers with differing devices: two groups                                                               | Positive | —    |
| U-48     | No schedulable worker: an empty draft with a message saying so                                               | Boundary | —    |
| U-49     | One worker: one group of one                                                                                 | Boundary | —    |
| U-50     | A `nodeSelector` that matches a subset: only those workers are inspected                                     | Positive | —    |
| U-51     | A worker whose devices cannot be read: `DeviceInspectionFailed`, the run continues                           | Negative | —    |
| U-52     | Nodes carrying `topology.kubernetes.io/zone`: its value seeds `failureDomain` verbatim                       | Positive | —    |
| U-53     | Nodes carrying no topology label: `failureDomain` is left unset, not guessed                                 | Negative | —    |
| U-54     | An OpenShift cluster: `spec.environment` is `OpenShift`                                                      | Positive | —    |
| U-55     | An unrecognized distribution: `spec.environment` is `Vanilla`                                                | Boundary | —    |
| U-56     | No `StorageCluster` in the namespace: a create-shaped draft with no `clusterRef`                             | Positive | —    |
| ~~U-57~~ | A reachable control plane with an existing cluster. Withdrawn: discovery makes no backend call (design §8.1) | —        | —    |
| U-58     | The output always has `spec.approved` false                                                                  | Positive | —    |
| U-59     | A second run writes a second document, never editing the first                                               | Negative | —    |
| U-60     | `spec.discover.configName` set: that name is used                                                            | Positive | —    |
| U-61     | `configName` unset: a generated name that cannot collide with the first run                                  | Boundary | —    |
| U-62     | Discovery changes nothing: no cluster, no node, no control-plane write                                       | Negative | —    |

### The Stated Intent of a Run (design §8.1)

Files: `operator/internal/controllers/deployment/operatorops_intent_test.go`,
`operator/config/crd/bases/discover_mode_test.go`

`spec.discover.mode` is what tells a run for a second cluster from a growth run
that left its `clusterRef` out. `U-774` is the admission rule, and `U-772` is
what a run does that got past it.

| #     | Scenario                                                                                | Type     | Test                                                               |
|-------|-----------------------------------------------------------------------------------------|----------|--------------------------------------------------------------------|
| U-770 | `mode: New` beside an existing cluster: no `NewClusterBesideExisting` warning           | Positive | `TestARunThatStatesANewClusterCarriesNoWarningBesideAnExistingOne` |
| U-771 | No `mode` beside an existing cluster: the warning names `spec.discover.mode New`        | Positive | `TestTheWarningNamesTheModeThatAnswersIt`                          |
| U-772 | `Grow` without `clusterRef`, or `New` with one, reaching the run: nothing is drafted    | Negative | `TestAModeThatContradictsTheClusterRefDraftsNothing`               |
| U-773 | `mode: New` without `clusterRef`: the draft is the one an unstated mode gets            | Boundary | `TestAStatedModeThatHoldsDraftsAsBefore`                           |
| U-774 | Admission: no mode is admitted with or without `clusterRef`, and each mode with its own | Negative | `TestADiscoveryModeIsHeldAgainstItsClusterRef`                     |

### The Automatic First Run (design §8.4)

File: `operator/internal/controllers/deployment/bootstrap_test.go`

The run these rows cover is the one nobody asks for. Probing puts a Job on every
worker, so the guard is most of the behavior: `U-168` to `U-172` are the states
that decline, and each of them is enough on its own.

| #     | Scenario                                                                              | Type       | Test                                            |
|-------|---------------------------------------------------------------------------------------|------------|-------------------------------------------------|
| U-167 | An install with nothing in it: one `Discover` run, narrowing nothing                  | Positive   | `TestAFreshInstallRaisesOneDiscoveryRun`        |
| U-168 | A previous result of any of the three kinds: declined, and it says which              | Negative   | `TestAPreviousResultDeclinesTheRun`             |
| U-169 | A restart after the first run: nothing further is raised                              | Negative   | `TestARestartRaisesNothingFurther`              |
| U-170 | An object already carrying that name: left as it is, not replaced                     | Boundary   | `TestAnObjectByThatNameIsNotReplaced`           |
| U-171 | A cluster with no node to inspect: no run                                             | Negative   | `TestAClusterWithNothingToInspectRaisesNoRun`   |
| U-172 | A fleet whose every worker is cordoned: no run                                        | Negative   | `TestACordonedFleetRaisesNoRun`                 |
| U-173 | One usable worker: enough to raise it                                                 | Boundary   | `TestAWorkerIsEnoughToRaiseTheRun`              |
| U-174 | The run waives a partition table, so a fleet that has held data is not reported empty | Positive   | `TestTheInitialRunWaivesAPartitionTable`        |
| U-175 | One replica asks, because the three reads are not idempotent                          | Positive   | `TestTheCheckIsLeaderElected`                   |
| U-176 | The operator's own webhook not serving yet: the create is waited out, not lost        | Regression | `TestTheRunOutlastsAWebhookThatIsNotServingYet` |
| U-177 | A webhook that answered and refused: not retried, because waiting changes nothing     | Negative   | `TestARejectedRunIsNotRetried`                  |

`U-176` is the row a fresh install turns on. An `OperatorOps` is validated by a
webhook this same operator serves, so the create races the webhook server the
manager is still starting, and `Start` is not a loop: the single attempt lost the
draft for the lifetime of the installation, and an administrator found an empty
namespace where the fleet's disks should have been (2026-09-20). `U-177` is what
keeps the remedy from becoming a write repeated until the deadline against a
webhook that already gave its answer.

### OperatorOps Lifecycle (design §7)

File: `operator/internal/controllers/deployment/operatorops_controller_unit_test.go`

| #    | Scenario                                                                      | Type     | Test |
|------|-------------------------------------------------------------------------------|----------|------|
| U-63 | The spec carries no target reference, and none is required                    | Positive | —    |
| U-64 | An unknown action: terminal failure with the action in the message            | Negative | —    |
| U-72 | A step value the running code does not declare: `ErrUnknownState`, `Failed`   | Negative | —    |
| U-74 | `spec.discover` absent for `action: Discover`: accepted, since it is optional | Boundary | —    |
| U-75 | Every declared state appears in the step `Enum` and in the CEL rule           | Boundary | —    |

`U-65` through `U-71` and `U-73` covered an `Upgrade` action that design §7.1
removed. Their IDs are retired rather than reused.

### Device Selection and the Discovery Filter (design §3.1, §8.1)

Files: `operator/internal/controllers/deployment/clusterdeploymentconfig_expand_test.go`
and `operator/internal/controllers/deployment/operatorops_discover_test.go`. The
three rows about the Jobs the operator pins to a node are tested where those
Jobs are built: `operator/internal/volumemigration/job_test.go` and
`operator/internal/controller/storagenode_latency_job_test.go`

| #        | Scenario                                                                                                    | Type     | Test |
|----------|-------------------------------------------------------------------------------------------------------------|----------|------|
| U-76     | A group's `devices.nvme`: the node's `deviceNames` carries exactly those addresses                          | Positive | —    |
| U-77     | A group's `devices.block`: the node's `deviceNames` carries exactly those names                             | Positive | —    |
| ~~U-78~~ | A group naming both classes. Withdrawn: the selection rule rejects it, and `I-40` is where that is asserted | —        | —    |
| U-79     | A group whose `devices` is absent: the node inherits no device fields                                       | Boundary | —    |
| U-80     | A `deviceFilter` allow list: only those addresses reach the draft                                           | Positive | —    |
| U-81     | A `deviceFilter` deny list: the denied address reaches no group of the draft                                | Negative | —    |
| U-82     | A `deviceFilter` model and size range: only matching devices reach the draft                                | Positive | —    |
| U-83     | A `deviceFilter` matching nothing: an empty draft with a message saying so                                  | Boundary | —    |
| U-84     | `deviceFilter` absent: every advertised device reaches the draft, boot device too                           | Boundary | —    |
| U-85     | The draft carries the resolved list and no filter anywhere in its spec                                      | Negative | —    |

`U-85` is the row that keeps design §8.1's rule true, since a discovery run that
copied its own filter into the document would make the document mean something
different on hardware that changed.

### Approval Webhook (design §5.1, §5.2)

File: `operator/internal/webhook/clusterdeploymentconfig_validator_test.go`

The handler is a pure function of an admission request and a lister, so every
decision it makes is a unit test. Only its wiring needs `envtest`, which is
`I-24` onward.

| #     | Scenario                                                                                                | Type     | Test                                                  |
|-------|---------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------|
| U-86  | Creating a draft naming a worker that does not exist: admitted                                          | Positive | —                                                     |
| U-87  | Creating a draft naming a device no node advertises: admitted                                           | Positive | —                                                     |
| U-88  | Editing an unapproved draft into a worse state: admitted                                                | Positive | —                                                     |
| U-89  | Approving a document whose workers all exist: admitted                                                  | Positive | —                                                     |
| U-90  | Approving a document naming a worker that does not exist: denied, naming the worker                     | Negative | —                                                     |
| U-91  | Approving a document naming an unavailable device: admitted, since devices are not an admission check   | Boundary | —                                                     |
| U-92  | Approving with `clusterRef` set to a cluster that does not exist: denied                                | Negative | —                                                     |
| U-93  | Approving with no `clusterRef` while the named cluster exists: denied                                   | Negative | —                                                     |
| U-94  | Approving while another approved config already owns the cluster: denied                                | Negative | —                                                     |
| U-95  | Editing an approved document: denied, naming the field and pointing at `clusterRef`                     | Negative | —                                                     |
| U-96  | Withdrawing approval: denied                                                                            | Negative | —                                                     |
| U-97  | Editing only `metadata` on an approved document: admitted                                               | Boundary | —                                                     |
| U-98  | A draft created by the operator's own service account: admitted on the same path                        | Boundary | —                                                     |
| U-99  | An approving edit by the operator's own service account: validated, not exempted                        | Negative | —                                                     |
| U-100 | A request whose object does not decode: `Errored`, not `Allowed`                                        | Negative | —                                                     |
| U-164 | Approving a document whose fleet is below its scheme's minimum: denied, naming the scheme and the count | Negative | `TestApprovingADocumentTooSmallForItsStripeIsRefused` |
| U-165 | Approving a document stating a scheme the control plane refuses: denied                                 | Negative | `TestApprovingAnUnsupportedSchemeIsRefused`           |
| U-166 | Approving a growth document: the cluster's existing nodes count toward the minimum                      | Positive | `TestApprovingAGrowthDocumentCountsTheClustersNodes`  |

`U-164` is the last refusal there is. The control plane accepts a cluster whose
fleet is too small for its stripe, activates it, and serves from it, so an
approval admitted here is a deployment nothing else refuses.

`U-98` and `U-99` are the pair that keeps design §5.2's rule true: discovery
writes drafts and needs no exemption, and an exemption for approvals would be a
hole in the gate rather than a convenience.

### Environment, Mixing, and Re-Discovery (design §3.1, §6, §8.1)

Files: `operator/internal/controllers/deployment/clusterdeploymentconfig_expand_test.go`
and `operator/internal/controllers/deployment/operatorops_discover_test.go`

| #         | Scenario                                                                                                                                                             | Type       | Test                                                              |
|-----------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------------------------|
| U-116     | `environment: OpenShift`: every node gets the three flags that distribution implies                                                                                  | Positive   | —                                                                 |
| U-117     | `environment: Vanilla`: every node gets that distribution's flags, not OpenShift's                                                                                   | Positive   | —                                                                 |
| U-118     | `environment` absent: no distribution flag is stamped, and none is invented                                                                                          | Boundary   | —                                                                 |
| U-119     | A node edited after expansion to flip one flag: nothing re-stamps it                                                                                                 | Negative   | —                                                                 |
| ~~U-120~~ | A group naming both, expanded with `MixedDeviceClasses`. Withdrawn: a mixed document is rejected rather than advised against                                         | —          | —                                                                 |
| ~~U-121~~ | A group naming both: one `deviceNames` list carrying addresses and paths. Withdrawn with `U-120`                                                                     | —          | —                                                                 |
| ~~U-122~~ | `MixedDeviceClasses` holds nothing. Withdrawn: the event is gone, and `DeviceClassMismatch` (`U-143`) replaces it                                                    | —          | —                                                                 |
| U-123     | Discovery against a cluster this operator deployed: claimed workers are not candidates                                                                               | Negative   | —                                                                 |
| U-124     | The same run: an unclaimed worker beside claimed ones is a candidate                                                                                                 | Positive   | —                                                                 |
| U-125     | The same run: a device an existing node owns is not a candidate                                                                                                      | Negative   | —                                                                 |
| U-126     | The same run writes a growth document, with `clusterRef` set and only new node sets                                                                                  | Positive   | —                                                                 |
| U-127     | Every worker and device already claimed: an empty draft, not a duplicate of the first                                                                                | Boundary   | —                                                                 |
| U-128     | `spec.environment` from node labels alone                                                                                                                            | Positive   | —                                                                 |
| U-129     | `spec.environment` from a service only that distribution registers                                                                                                   | Positive   | —                                                                 |
| U-130     | Conflicting evidence: one distribution is concluded and the reason is in the message                                                                                 | Boundary   | —                                                                 |
| U-131     | Two runs against one Kubernetes cluster: the same `spec.environment` both times                                                                                      | Positive   | —                                                                 |
| U-187     | `hostOS.distro: ubuntu`: the cluster gets `ubuntuHost` set                                                                                                           | Positive   | `TestTheHostOSResolvesIntoUbuntuHost`                             |
| U-188     | `hostOS.distro: rocky`: the cluster gets `ubuntuHost` unset, not absent                                                                                              | Negative   | `TestTheHostOSResolvesIntoUbuntuHost`                             |
| U-189     | `hostOS.distro: debian`: the family is Debian and `ubuntuHost` is still false                                                                                        | Negative   | `TestTheHostOSResolvesIntoUbuntuHost`                             |
| U-190     | `hostOS` absent: `ubuntuHost` is left alone and the cluster's own default decides                                                                                    | Boundary   | `TestADocumentWithNoHostOSLeavesUbuntuHostUnset`                  |
| U-191     | A fleet whose workers all report one distribution: the draft states it                                                                                               | Positive   | `TestHostOSForStatesWhatEveryWorkerAgreesOn`                      |
| U-192     | A fleet running two distributions: the draft states none and the event names which worker runs what                                                                  | Negative   | `TestHostOSForRefusesToStateOneForAFleetThatDisagrees`            |
| U-193     | A fleet whose `os-release` no probe could read: the draft states none and says so                                                                                    | Boundary   | `TestHostOSForRefusesToStateOneNobodyRead`                        |
| U-194     | A report carrying a distro and no family: the run concludes the family from the distro                                                                               | Positive   | `TestHostOSForStatesTheFamilyItCanConcludeWhenTheProbeDidNot`     |
| U-195     | A distribution with no package manager: the distro is stated and the family is not                                                                                   | Boundary   | `TestHostOSForStatesNoFamilyForAHostThatHasNone`                  |
| U-196     | `spec.cluster.tolerations`: the cluster's storage nodes tolerate what the document states                                                                            | Positive   | `TestTheDocumentsTolerationsReachTheStorageNodes`                 |
| U-197     | A growth document: no tolerations are stated, because the cluster it names already carries its own                                                                   | Boundary   | `TestAGrowthDocumentStatesNoTolerations`                          |
| U-198     | `spec.discover.tolerations`: every probe Job tolerates what the run states                                                                                           | Positive   | `TestDiscoverProbesTolerateWhatTheRunWasToldTo`                   |
| U-199     | The same run's draft states those tolerations for the cluster it proposes                                                                                            | Positive   | `TestTheDraftCarriesTheTolerationsTheRunProbedWith`               |
| U-200     | A growth run with tolerations: the draft describes no cluster, so there is nowhere to state them                                                                     | Boundary   | `TestAGrowthDraftCarriesNoTolerations`                            |
| U-201     | A migration validation Job on a tainted node: it tolerates what the cluster's storage nodes tolerate                                                                 | Positive   | `TestJobPlacementCarriesTheClustersTolerations`                   |
| U-239     | A Vanilla document states the kubelet and CPU topology flags, and they replace the environment's                                                                     | Positive   | `TestAVanillaDocumentStatesItsNodeFlags`                          |
| U-240     | A document stating neither flag leaves both to its environment: Talos, kubelet off and topology unset                                                                | Boundary   | `TestUnstatedNodeFlagsAreTheEnvironments`                         |
| U-241     | A non-Vanilla document stating either flag is refused by the schema, and the same document as Vanilla is not                                                         | Negative   | `TestTheKubeletAndTopologyFlagsNeedAVanillaEnvironment`           |
| U-237     | A worker whose taint the run tolerates is inspected (regression 2026-10-24-discovery-ignores-tolerations)                                                            | Regression | `TestDiscoverInspectsAWorkerWhoseTaintTheRunTolerates`            |
| U-238     | A worker with a tolerated and an untolerated taint is declined, and the event names the untolerated one                                                              | Regression | `TestDiscoverDeclinesAWorkerWithATaintTheRunDoesNotTolerate`      |
| U-242     | Workers on one subnet for each zone are all drafted (regression 2026-11-11-discovery-multi-az-management-subnets)                                                    | Regression | `TestWorkersManagedOnTheirNodeAddressesAreKeptAcrossSubnets`      |
| U-243     | A worker whose interface was ranked, on no network the cluster reaches the others on, is refused by name                                                             | Negative   | `TestARankedWorkerOffEveryNetworkTheClusterReachesIsRefused`      |
| U-244     | `enableFailureDomains` false reads no topology, so a fleet in several zones is one group with no failure domain                                                      | Positive   | `TestFailureDomainsDisabledGroupsTheFleetAsOne`                   |
| U-245     | `enableFailureDomains` false states an explicit false on the draft, not an unset value                                                                               | Positive   | `TestFailureDomainsDisabledWritesFalseOnTheDraft`                 |
| U-246     | `enableFailureDomains` true reads the topology and proposes the mode on                                                                                              | Positive   | `TestFailureDomainsForcedOnReadsTheTopology`                      |
| U-247     | `enableFailureDomains` true on too few domains writes the mode on with a note the control plane will refuse to activate                                              | Boundary   | `TestFailureDomainsForcedOnWithoutEnoughDomainsIsNoted`           |
| U-535     | Compact cluster: control-plane nodes are inspected with the field unset (regression 2026-11-19-compact-cluster-finds-no-worker)                                      | Regression | `TestDiscoverUsesTheControlPlaneOfACompactCluster`                |
| U-536     | An explicit `enableControlPlaneNodes: false` keeps a compact cluster's control-plane nodes out                                                                       | Negative   | `TestDiscoverHonorsAnExplicitNoOnACompactCluster`                 |
| U-537     | One dedicated worker makes the cluster not compact, and its control-plane nodes stay out                                                                             | Negative   | `TestDiscoverKeepsTheControlPlaneOutBesideADedicatedWorker`       |
| U-538     | Compactness is judged on every node, not on the ones a `nodeSelector` picked                                                                                         | Boundary   | `TestDiscoverJudgesCompactnessOnTheWholeCluster`                  |
| U-650     | A tainted control-plane node in a run that includes control-plane nodes is inspected (regression 2026-12-15-control-plane-taint-defeats-enable-control-plane-nodes)  | Regression | `TestDiscoverIncludesATaintedControlPlaneNodeItWasToldToInclude`  |
| U-651     | Including control-plane nodes tolerates their own taint only: one with another untolerated taint is declined, naming it                                              | Negative   | `TestDiscoverDeclinesAControlPlaneNodeForAnotherTaint`            |
| U-652     | The control-plane taint on a node without the control-plane role is not tolerated                                                                                    | Negative   | `TestDiscoverDoesNotTolerateTheControlPlaneTaintOnAWorker`        |
| U-653     | A tainted control-plane node in a run that excludes them is declined for its role, not its taint                                                                     | Regression | `TestDiscoverDeclinesATaintedControlPlaneNodeForItsRole`          |
| U-654     | The draft tolerates the control-plane taint of the control-plane nodes it includes, with a note naming them                                                          | Regression | `TestTheDraftToleratesTheControlPlaneTaintOfTheNodesItIncludes`   |
| U-655     | Untainted control-plane nodes of a compact cluster add no toleration to the draft                                                                                    | Boundary   | `TestTheDraftAddsNoControlPlaneTolerationForUntaintedNodes`       |
| U-656     | A worker under a condition taint is declined as transient, without pointing at the tolerations (regression 2026-12-15-condition-taint-sends-reviewer-to-tolerations) | Regression | `TestDiscoverDeclinesAWorkerUnderAConditionTaintAsTransient`      |
| U-657     | A worker whose `NoExecute` taint the run tolerates is inspected                                                                                                      | Positive   | `TestDiscoverInspectsAWorkerWhoseNoExecuteTaintTheRunTolerates`   |
| U-658     | A `PreferNoSchedule` taint does not keep a worker out of the run                                                                                                     | Boundary   | `TestDiscoverInspectsAWorkerWithAPreferNoScheduleTaint`           |
| U-659     | A worker whose first node moved away gets a new node (#1324)                                                                                                         | Regression | `TestAGrowthDocumentGivesANodeToAWorkerItsFirstNodeMovedAwayFrom` |
| U-660     | A slot whose name is held is created once over three passes                                                                                                          | Boundary   | `TestGrowingOntoAWorkerWhoseNameIsTakenIsIdempotent`              |
| U-661     | A worker whose node was removed gets a new node (#1326)                                                                                                              | Regression | `TestAGrowthDocumentGivesANodeToAWorkerWhoseNodeWasRemoved`       |
| U-662     | A removed node is not counted toward the stripe minimum                                                                                                              | Regression | `TestAGrowthDocumentDoesNotCountARemovedNode`                     |
| U-663     | Discovery offers a worker whose only node was removed (#1325)                                                                                                        | Regression | `TestDiscoverOffersAWorkerWhoseOnlyNodeWasRemoved`                |
| U-664     | Discovery skips a worker with a live node beside a removed one                                                                                                       | Boundary   | `TestDiscoverSkipsAWorkerThatHoldsALiveNodeBesideARemovedOne`     |
| U-665     | A document does not rebuild a node of its own that was removed                                                                                                       | Boundary   | `TestADocumentDoesNotRebuildANodeOfItsOwnThatWasRemoved`          |
| U-920     | Growth onto a vacated worker creates one node over three passes while the cache holds no node                                                                        | Regression | `TestGrowthOntoAVacatedWorkerDoesNotDependOnTheCache`             |
| U-921     | A recorded node whose object was deleted is built again                                                                                                              | Regression | `TestADocumentBuildsANodeOfItsRecordAgainWhoseObjectWasDeleted`   |
| U-922     | A document keeps the node it built when another document filled the slot after it                                                                                    | Regression | `TestADocumentKeepsItsOwnNodeWhenAnotherFilledTheSlotAfterIt`     |
| U-923     | A node created under a later name of its slot raises `NodeNameTaken` naming the holder                                                                               | Positive   | `TestANodeNamedAfterATakenNameIsAnnounced`                        |
| U-924     | The later names of a slot fit a label value and differ from each other and from every first name                                                                     | Boundary   | `TestTheLaterNamesOfASlotAreValidAndDistinct`                     |
| U-925     | A document with a removed node on record finishes on the nodes that are left (review of #1327)                                                                       | Regression | `TestADocumentWithARemovedNodeOnRecordStillFinishes`              |
| U-926     | A growth document waits for a node being removed from its worker, and then creates the new one (review of #1327)                                                     | Regression | `TestAGrowthDocumentWaitsForANodeThatIsLeavingTheWorker`          |
| U-927     | A document does not wait for a node of its own that is being removed                                                                                                 | Boundary   | `TestADocumentDoesNotWaitForANodeOfItsOwnThatIsLeaving`           |
| U-928     | A node under a later name of its slot that cannot be read is told to its member                                                                                      | Regression | `TestAMembersNodeUnderALaterNameThatCannotBeReadIsItsOwn`         |
| U-929     | A member that waits for a node to leave its worker holds back the next member                                                                                        | Boundary   | `TestAMemberWaitingForALeavingNodeHoldsBackTheNext`               |
| U-202     | A cluster that states no tolerations: the Job placement carries none, which is what it carried before                                                                | Boundary   | `TestJobPlacementOfAClusterThatTakesNoTaint`                      |
| U-203     | The latency baseline Job: it tolerates what the storage nodes of its cluster tolerate                                                                                | Positive   | `TestTheBaselineJobToleratesWhatTheStorageNodesDo`                |
| U-204     | `spec.cluster.containerResources`: the cluster's storage-node container is sized as the document states                                                              | Positive   | `TestTheDocumentsContainerResourcesReachTheStorageNodes`          |
| U-205     | A document that states no container resources: the cluster states none either, and the default decides                                                               | Boundary   | `TestADocumentWithNoContainerResourcesLeavesTheClustersUnset`     |
| U-206     | `spec.cluster.initContainerResources`: the cluster's init containers are sized as the document states                                                                | Positive   | `TestTheDocumentsInitContainerResourcesReachTheStorageNodes`      |
| U-207     | Sizing the init containers alone: the container that runs for the node's life is left unsized                                                                        | Boundary   | `TestTheDocumentsInitContainerResourcesReachTheStorageNodes`      |
| U-208     | A document that states no init container resources: the cluster states none either                                                                                   | Boundary   | `TestADocumentWithNoInitContainerResourcesLeavesTheClustersUnset` |
| U-209     | `groups[].reservedSystemCPU`: every node of that group holds back the list the group states                                                                          | Positive   | `TestTheGroupsReservedCPUsReachEveryNodeOfIt`                     |
| U-791     | A node is created with a worker label that fits, cut and with a digest for a worker name over 63 bytes                                                               | Boundary   | `TestANodeIsCreatedWithAWorkerLabelThatFits`                      |
| U-210     | A group that states none: the node states none, and the cluster's fleet-wide value decides                                                                           | Boundary   | `TestAGroupWithNoReservedCPUsStatesNone`                          |
| U-211     | `spec.cluster.enableNodeAffinity`: the cluster the document creates carries it                                                                                       | Positive   | `TestNodeAffinityReachesTheCluster`                               |
| U-212     | A document that states none: the cluster states none, since the control plane bakes it in at create                                                                  | Boundary   | `TestADocumentStatingNoNodeAffinityLeavesTheClusterUnset`         |
| U-213     | `spec.cluster.ports`: all three reach the cluster fields they name                                                                                                   | Positive   | `TestTheDocumentsPortsReachTheCluster`                            |
| U-214     | A block stating one port: the schema defaults the other two to the control plane's                                                                                   | Boundary   | `TestThePortsBlockIsDefaultedByTheApiserver`                      |
| U-216     | The expansion spends the block member by member, so an unstated member travels as nothing                                                                            | Boundary   | `TestThePortsBlockIsSpentMemberByMember`                          |
| U-217     | `spec.cluster.openshift`: the cluster the expansion writes carries the block and its pool                                                                            | Positive   | `TestTheDocumentsMachineConfigPoolReachesTheCluster`              |
| U-218     | `environment: OpenShift` with no block: the cluster still carries one, because its presence is the statement                                                         | Boundary   | `TestTheEnvironmentResolvesIntoTheWorkloadFlags`                  |
| U-219     | A non-OpenShift environment: no block reaches the cluster, whatever the template holds                                                                               | Negative   | `TestANonOpenShiftEnvironmentStatesNoBlock`                       |
| U-220     | A document naming the block without naming the distribution: refused by the schema                                                                                   | Negative   | `TestAnOpenShiftBlockNeedsAnOpenShiftEnvironment`                 |
| U-221     | `spec.cluster.backup`: the cluster is created carrying the store the document states                                                                                 | Positive   | `TestTheDocumentsBackupStoreReachesTheCluster`                    |
| U-222     | A document that states none: the cluster is created with no store, which is a cluster whose backups are nobody's yet                                                 | Boundary   | `TestADocumentWithNoBackupStoreCreatesAClusterWithNone`           |
| U-215     | A document with no ports block: all three stay unset                                                                                                                 | Boundary   | `TestADocumentWithNoPortsLeavesTheClustersUnset`                  |
| U-231     | Regression 2026-10-20-job-image-main-fallback: a cluster pinning no rebalancer image runs the operator's release                                                     | Regression | `TestJobImage`                                                    |
| U-232     | `SIMPLYBLOCK_REBALANCER_IMAGE` set on the deployment: a cluster pinning none runs that image                                                                         | Positive   | `TestJobImage`                                                    |
| U-233     | Nothing names a rebalancer image: no Job is created, and the error names the variables to set                                                                        | Negative   | `TestJobImage`                                                    |
| U-234     | Regression 2026-10-20-job-image-main-fallback: an opted-in latency benchmark runs the operator's release, not `:latest`                                              | Regression | `TestGetConfig`                                                   |
| U-235     | Regression 2026-10-20-job-image-main-fallback: settings without an image get the operator's release and keep their other fields                                      | Regression | `TestGetConfig`                                                   |
| U-236     | The latency benchmark stays off unless `enableLatencyBenchmark` is true, although an image always resolves                                                           | Negative   | `TestTheLatencyBenchmarkStaysOptIn`                               |

`U-126` and `U-127` are the pair design §8.1 turns on. Re-running discovery after
an expansion is how a fleet grows, so the run has to produce a document that adds
and one that adds nothing when there is nothing to add.

`U-187` through `U-190` are the four halves of one decision, and the fourth is
the one worth stating: a document that says nothing about the host OS is not a
document saying the host is not Ubuntu. The first leaves the cluster's default
to decide and the second overrides it, and a test that only covered Ubuntu would
not tell them apart.

`U-192` and `U-193` are why the conclusion is allowed to be nothing. One document
becomes one storage-node DaemonSet carrying one host OS, so a fleet that
disagrees has no answer to state, and averaging one out of the majority would
hand every minority worker a flag read off a machine that is not it.

`U-198` through `U-203` are one rule applied in four places: a pod the operator
pins to a node is not excused from that node's taints. The probe, the storage
node, the migration validation Job, and the latency baseline Job all land on
machines a fleet dedicates to storage, and each of them tolerating nothing is a
pod that stays Pending until something times out.

`U-131` is what makes design §12's second question a non-question. Two documents
written against one Kubernetes cluster read the same evidence, so they agree on
the distribution without anybody coordinating.

### Device Validation Before Expansion (design §4.1, §5.1)

File: `operator/internal/controllers/deployment/clusterdeploymentconfig_validate_test.go`

Admission does not look at devices, so these are the only two moments that do.

| #     | Scenario                                                                                | Type     | Test |
|-------|-----------------------------------------------------------------------------------------|----------|------|
| U-132 | A hand-written draft naming an unavailable device: `DeviceNotFound` while still `Draft` | Negative | —    |
| U-133 | `Validating` rejects a device that stopped being available after approval: `Failed`     | Negative | —    |
| U-134 | `Validating` accepts a device the draft validation had already cleared                  | Positive | —    |

`U-132` and `U-133` are the two halves of what replaced the admission-time check.
Design §4.1 tells a reviewer while the document is still editable, and design §5.1
leaves the last word to `Validating`, so a device mistake is caught twice and
never by the webhook.

### Device Availability (design §8.2)

File: `operator/internal/controllers/deployment/operatorops_discover_test.go`

| #     | Scenario                                                                             | Type     | Test |
|-------|--------------------------------------------------------------------------------------|----------|------|
| U-109 | An unmounted, unpartitioned, idle device: reported                                   | Positive | —    |
| U-110 | A mounted device: excluded                                                           | Negative | —    |
| U-111 | A device busy without being mounted, held open or in a device-mapper stack: excluded | Negative | —    |
| U-112 | A device carrying a partition table, `enablePartitionedDevices` unset: excluded      | Negative | —    |
| U-113 | The same device with `enablePartitionedDevices` set: reported                        | Positive | —    |
| U-114 | A mounted device with `enablePartitionedDevices` set: still excluded                 | Boundary | —    |
| U-115 | A group naming a partitioned device: the expansion passes it through unchanged       | Positive | —    |

`U-114` is the row that states which conditions are waivable. Partitions are, and
mounted and busy are not, so a flag that waived them would be a flag for handing
simplyblock a disk another subsystem is writing to.

### Backend Device Classes (design §3.1, §8.1)

File: `operator/internal/controllers/deployment/operatorops_discover_test.go`

| #         | Scenario                                                                                                                             | Type     | Test |
|-----------|--------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| U-101     | `enableLogicalBlockDevices` unset: only NVMe devices reach the draft                                                                 | Boundary | —    |
| ~~U-102~~ | `enableLogicalBlockDevices` true: both classes reach the draft. Withdrawn: the flag selects a class, and `U-135` is what it does now | —        | —    |
| U-103     | A worker with block devices and no NVMe device, flag unset: no devices reported                                                      | Negative | —    |
| U-104     | The same worker with the flag set: its block devices reach `devices.block`                                                           | Positive | —    |
| U-105     | NVMe candidates land in `devices.nvme` and block candidates in `devices.block`                                                       | Positive | —    |
| ~~U-106~~ | A PCI deny list with the flag set. Withdrawn: the combination is rejected, and `I-44` is where that is asserted                      | —        | —    |
| ~~U-107~~ | A `driveSizeRange` with the flag set: it narrows both classes. Withdrawn: one class is scanned, and `U-138` is what it narrows       | —        | —    |
| U-108     | A mounted block device: excluded whatever the class flag says                                                                        | Negative | —    |

`U-108` is the row that keeps the two flags from being read as one thing.
Enabling a class widens which devices are considered, and it never waives the
availability rule that decides which of them are reported.

### The Device Class of a Cluster (design §3.1, §4.2, §5.1, §8.1)

Files: `operator/internal/controllers/deployment/operatorops_discover_test.go`,
`operator/internal/controllers/deployment/clusterdeploymentconfig_expand_test.go`,
and `operator/internal/webhook/clusterdeploymentconfig_validator_test.go`

A cluster is built out of one class of device. What CEL rejects outright is
`I-40` onward; these are the rows for the parts a schema cannot see.

| #     | Scenario                                                                                            | Type     | Test |
|-------|-----------------------------------------------------------------------------------------------------|----------|------|
| U-135 | `enableLogicalBlockDevices` true: only block devices reach the draft, and no NVMe device does       | Positive | —    |
| U-136 | The same run with a `blockDenyList`: the denied path reaches no group of the draft                  | Negative | —    |
| U-137 | The same run with a `blockAllowList`: only those paths reach the draft                              | Positive | —    |
| U-138 | The same run with a `driveSizeRange`: it narrows the block class                                    | Positive | —    |
| U-139 | A worker advertising both kinds with the flag unset: only its NVMe devices reach the draft          | Boundary | —    |
| U-140 | Expanding an all-`nvme` document: the created cluster carries `deviceClass: NVMe`                   | Positive | —    |
| U-141 | Expanding an all-`block` document: the created cluster carries `deviceClass: LogicalBlock`          | Positive | —    |
| U-142 | Expanding against a resolved cluster: its `deviceClass` is read and never rewritten                 | Negative | —    |
| U-143 | A draft naming the class its `clusterRef` cluster is not: `DeviceClassMismatch` in `status.message` | Negative | —    |
| U-144 | A draft naming the class its cluster is: no mismatch is reported                                    | Positive | —    |
| U-145 | Approving a growth document whose class matches the referenced cluster: admitted                    | Positive | —    |
| U-146 | Approving a growth document whose class differs: denied, naming the class each side has             | Negative | —    |
| U-147 | Approving a document that creates its cluster: no comparison is made, since there is no cluster     | Boundary | —    |

`U-142` is the row that keeps the stamp one-way. A growth document adds nodes to
a cluster whose class is already immutable, so an expansion that wrote the field
again would either be a no-op or an error, and only the first of those is correct.

### Cluster-Scoped Sizing (design §3.1, §4.2)

File: `operator/internal/controllers/deployment/clusterdeploymentconfig_expand_test.go`

| #     | Scenario                                                                       | Type     | Test |
|-------|--------------------------------------------------------------------------------|----------|------|
| U-148 | The created cluster carries `spec.cluster.maxSubsystemCount`                   | Positive | —    |
| U-149 | No `StorageNode` the expansion writes carries a `maxSubsystemCount` of its own | Negative | —    |
| U-150 | Every node of every set carries the same `vcpuCount` and `minHugePagesSize`    | Boundary | —    |

`U-149` is the row that keeps the cap where it belongs. A per-node copy could only
repeat the cluster's value, and design §3.1 leaves it out for that reason.

### The Draft's vcpuCount (design §8)

File: `operator/internal/discovery/template_vcpu_test.go`

| #     | Scenario                                                                                                                                                                           | Type       | Test                                              |
|-------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------------|
| U-539 | The draft's vcpuCount is the budget of the whole worker: two nodes on a socket, or nodes on two sockets, each get their share (regression 2026-11-26-discovery-vcpucount-per-node) | Regression | `TestTheDraftVCPUCountIsABudgetForTheWholeWorker` |
| U-540 | One storage node per worker gets 10% of its socket, at least 5, within the spare CPUs, and never below the API's 4                                                                 | Boundary   | `TestTheDraftVCPUCountIsAShareOfTheSocket`        |
| U-541 | A stated vcpuCount is kept as stated                                                                                                                                               | Positive   | `TestAStatedVCPUCountIsKept`                      |

`U-539` follows the control plane's reading of the field. sbcli divides the
figure across the sockets a worker's storage nodes use and then between the
nodes on each socket, so a draft that proposed one node's share left a worker
of two nodes with half of what the draft meant each to have.

### Deployment Images (design §3.1)

File: `operator/internal/controllers/deployment/images_test.go`

| #     | Scenario                                                                        | Type     | Test                                       |
|-------|---------------------------------------------------------------------------------|----------|--------------------------------------------|
| U-151 | `images.nodeAgent` reaches `StorageCluster.spec.storageNodes`, image and policy | Positive | `TestTheNodeAgentImageReachesTheWorkload`  |
| U-152 | `images.spdk` and `images.spdkProxy` reach every node's `spec.config`           | Positive | `TestTheSPDKImagesReachEveryNode`          |
| U-153 | A document stating no images writes no image and no policy anywhere             | Boundary | `TestADocumentWithNoImagesStatesNone`      |
| U-154 | One slot stated: the others are written as unstated rather than as empty        | Boundary | `TestOneStatedSlotLeavesTheOthersUnstated` |

`U-153` and `U-154` are the rows that keep an unstated slot from overriding a
downstream default with an empty string, which is the failure a struct of plain
strings invites and the reason each slot is a pointer.

### Erasure Coding and the Node Minimum (design §4.1, §5.1)

Files: `operator/internal/controllers/deployment/erasurecoding_test.go`,
`operator/internal/erasurecoding/scheme_test.go`,
`operator/internal/discovery/template_stripe_test.go`,
`operator/internal/discovery/template_affinity_test.go`

| #     | Scenario                                                                                                                                                                                                                                                                        | Type       | Test                                                                               |
|-------|---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|------------------------------------------------------------------------------------|
| U-151 | The supported set is the control plane's seven schemes and nothing else                                                                                                                                                                                                         | Positive   | `TestTheSupportedSchemesAreTheControlPlanes`                                       |
| U-152 | The minimum node count is the documented table, scheme by scheme                                                                                                                                                                                                                | Positive   | `TestTheMinimumNodeCountIsTheDocumentedOne`                                        |
| U-153 | An unstated stripe, and a half-stated one, are read as 1+1                                                                                                                                                                                                                      | Boundary   | `TestAnUnstatedStripeIsOnePlusOne`                                                 |
| U-154 | A two-worker draft that states no stripe: `StripeBelowMinimumNodes`, still `Draft`                                                                                                                                                                                              | Negative   | `TestADraftTooSmallForTheDefaultStripeIsReported`                                  |
| U-155 | A draft stating 3+1: `StripeUnsupported`, and no node count derived from it                                                                                                                                                                                                     | Negative   | `TestADraftWhoseSchemeTheControlPlaneRefusesIsReported`                            |
| U-156 | A two-worker draft stating 1+0: no finding, because the minimum is met                                                                                                                                                                                                          | Positive   | `TestADraftStatingNoRedundancyIsAccepted`                                          |
| U-157 | 1+1 reached by two nodes per socket on two workers: `StripeBelowMinimumWorkers`                                                                                                                                                                                                 | Negative   | `TestNodesSharingAWorkerAreNotSpares`                                              |
| U-158 | A growth document: the cluster's existing nodes count toward the minimum                                                                                                                                                                                                        | Positive   | `TestAGrowthDocumentCountsTheNodesTheClusterHas`                                   |
| U-159 | A growth document still short: the message counts what the cluster ends up with                                                                                                                                                                                                 | Negative   | `TestAGrowthDocumentThatStaysBelowTheMinimumIsReported`                            |
| U-160 | A growth document re-naming a worker the cluster already has a node on: the slot counts once                                                                                                                                                                                    | Boundary   | `TestAGrowthDocumentDoesNotCountASlotTwice`                                        |
| U-161 | A discovery draft proposes a scheme its own fleet satisfies, at every fleet size                                                                                                                                                                                                | Positive   | `TestTheProposedSchemeIsOneTheFleetAndTheControlPlaneBothAccept`                   |
| U-539 | The device floors, scheme by scheme: one per node in every topology, the width on a single node, `ndcs+2*npcs` in all and `ndcs+npcs` with `raidDevices`                                                                                                                        | Positive   | `TestMinimumDevicesPerNode`, `TestMinimumDataDevices`, `TestMinimumDataDevicesFor` |
| U-540 | The failure-domain floor is the stripe's data chunks plus one, at least two, scheme by scheme                                                                                                                                                                                   | Positive   | `TestMinimumFailureDomains`                                                        |
| U-541 | A draft whose nodes hand over no data device, whose two-node cluster lacks the spare device unless `raidDevices`, or whose groups declare fewer domains than chunks: `StripeBelowMinimumDevices` or `StripeBelowMinimumFailureDomains`, nodes first, journal device counted out | Negative   | `TestADraftIsHeldToTheDeviceAndFailureDomainFloors`                                |
| U-542 | A growth document counts the devices and domains of the nodes the cluster has, names a node reporting none, and asserts no total while a node is uncounted                                                                                                                      | Boundary   | `TestAGrowthDocumentCountsTheDevicesAndDomainsTheClusterHas`                       |
| U-543 | A single-node draft keeps its device rule and is not held to the domain floor                                                                                                                                                                                                   | Positive   | `TestASingleNodeDraftIsNotHeldToTheFailureDomainFloor`                             |
| U-544 | `spec.cluster.raidDevices` reaches the cluster the document creates, stated or unstated                                                                                                                                                                                         | Positive   | `TestTheRaidDevicesDeclarationReachesTheCluster`                                   |
| U-644 | The device floors count NVMe namespaces from the run's report: two namespaces less a journal pass, a held or partly used controller gives none, no report is a lower bound (regression 2026-12-11-device-floor-counts-controllers)                                              | Regression | `TestTheDeviceFloorCountsNamespacesNotControllers`                                 |
| U-645 | A single-node draft on one controller with four namespaces, one the journal, meets 2+1 (regression 2026-12-11-device-floor-counts-controllers)                                                                                                                                  | Regression | `TestTheSingleNodeFloorCountsNamespaces`                                           |
| U-646 | A growth document counts an existing node's namespaces from the control plane, not from the controller it names (regression 2026-12-11-device-floor-counts-controllers)                                                                                                         | Regression | `TestAGrowthDocumentCountsAnExistingNodesNamespacesFromTheControlPlane`            |
| U-647 | The captured GCP fleet's draft (testdata host-01), approved 1+1 with `enableJournalDevice` as the GCP e2e does, passes the floors (regression 2026-12-11-device-floor-counts-controllers)                                                                                       | Regression | `TestTheCapturedGCPFleetIsApprovedWithAJournalDevice`                              |
| U-648 | The failure-domain floor holds only in failure-domain mode: one zone or two with the mode off or unset is accepted, one zone with the mode on is `FailureDomainLayout` (regression 2026-12-11-failure-domain-floor-without-the-mode)                                            | Regression | `TestTheFailureDomainFloorHoldsOnlyAClusterInFailureDomainMode`                    |
| U-649 | A growth document is held to the domain floor only when the cluster it grows is in failure-domain mode (regression 2026-12-11-failure-domain-floor-without-the-mode)                                                                                                            | Regression | `TestAGrowthDocumentIsHeldToTheDomainFloorOnlyInFailureDomainMode`                 |
| U-162 | A fleet of one or two is proposed 1+0, and the note says what a third worker would allow                                                                                                                                                                                        | Boundary   | `TestAFleetTooSmallForRedundancyIsSaidSo`                                          |
| U-163 | A fleet of four or more is proposed 2+1, with the alternatives named                                                                                                                                                                                                            | Positive   | `TestTheDraftAccountsForTheSchemeItProposed`                                       |
| U-248 | A draft whose stripe is 1+1 sets `enableNodeAffinity` unless the seed states it; other schemes leave it unset unless stated                                                                                                                                                     | Positive   | `TestNodeAffinityIsOnByDefaultForOnePlusOneOnly`                                   |
| U-249 | Nodes still `Pending` or `Provisioning` on a step with a live deadline do not run out the `Activating` deadline, and the activation is asked for when they come online however late (2026-11-25-activation-deadline-counts-node-adds)                                           | Regression | `TestNodesStillBeingProvisionedDoNotRunOutTheActivationDeadline`                   |
| U-250 | A node that is `Failed` still runs out the `Activating` deadline, whatever the others are doing                                                                                                                                                                                 | Negative   | `TestANodeThatFailedStillRunsOutTheActivationDeadline`                             |
| U-251 | The `Activating` deadline is moved only once half of it is spent                                                                                                                                                                                                                | Boundary   | `TestTheActivationDeadlineIsNotRewrittenOnEveryPass`                               |
| U-252 | A node that is `Offline` or `Degraded` runs out the `Activating` deadline as a `Failed` one does                                                                                                                                                                                | Negative   | `TestANodeThatFailedStillRunsOutTheActivationDeadline`                             |
| U-253 | A `Provisioning` node with no step, or a step whose deadline has passed, does not hold the `Activating` deadline                                                                                                                                                                | Negative   | `TestANodeNobodyIsBoundingStillRunsOutTheActivationDeadline`                       |
| U-254 | A document that failed in `Activating` asks for the activation once every node it created is online, and ends `Expanded` (2026-11-25-activation-deadline-counts-node-adds)                                                                                                      | Regression | `TestADocumentThatFailedWaitingForItsNodesActivatesWhenTheyArrive`                 |
| U-255 | A document that failed in an earlier step, or names no cluster or no nodes, stays `Failed` and is not looked at again                                                                                                                                                           | Negative   | `TestADocumentThatFailedElsewhereStaysFailed`                                      |
| U-256 | A document whose nodes have all been removed is not activated late                                                                                                                                                                                                              | Negative   | `TestADocumentWhoseNodesAreAllGoneIsNotActivatedLate`                              |
| U-257 | Only a node in a step of its add (`AwaitingSlot`, `Posting`, `Resolving`, `AwaitingWorker`) holds the `Activating` deadline; one in `CheckingHost`, `CheckingConfig`, `CheckingNetwork`, or `Adopting` runs it out, whatever its own deadline                                   | Boundary   | `TestOnlyTheStepsOfANodeAddHoldTheActivationDeadline`                              |
| U-258 | A document waiting for a node names the node, its step, and the node's own message                                                                                                                                                                                              | Positive   | `TestTheDocumentSaysWhyTheNodeItWaitsOnIsWaiting`                                  |
| U-259 | A document that failed in `Activating` is activated late only within a day of its deadline; after that it is left `Failed` and is not looked at again                                                                                                                           | Boundary   | `TestADocumentThatFailedLongAgoIsNotActivatedLate`                                 |
| U-260 | A document that failed in `Activating` with no deadline recorded is not activated late                                                                                                                                                                                          | Negative   | `TestAFailedDocumentWithNoDeadlineIsNotActivatedLate`                              |
| U-261 | A late activation adds nothing to the expansion-duration histogram                                                                                                                                                                                                              | Negative   | `TestALateActivationIsNotObservedAsAnExpansion`                                    |
| U-262 | Every node `Online` with a `node_add` task `new`, `running`, or `suspended` on the cluster holds the activation and emits `AwaitingNodeAdds`. Once the task leaves the window, the activation is asked for (2026-12-16-activation-during-node-add-tail)                         | Regression | `TestTheDeploymentWaitsWhileANodeAddIsStillRunning`                                |
| U-263 | A task of another type than `node_add` does not hold the activation                                                                                                                                                                                                             | Negative   | `TestATaskOfAnotherTypeDoesNotHoldTheActivation`                                   |
| U-264 | A `node_add` that never finishes runs out the `Activating` deadline, holds the late activation while it is listed, and the activation is asked for once it leaves the window                                                                                                    | Boundary   | `TestANodeAddThatNeverFinishesRunsOutTheActivationDeadline`                        |
| U-650 | An activation the document already asked for is the step done: a node that leaves `Online` and a `node_add` that starts afterward neither take the step back nor raise a second operation                                                                                       | Negative   | `TestAnActivationAlreadyAskedForIsDoneWhateverTheNodesDoSince`                     |
| U-706 | Regression (simplyblock-operator#1313): beside an activation another document raised for the same cluster, a document with a node still provisioning does not finish the step and reports `AwaitingNodes`                                                                       | Regression | `TestADocumentWaitsForItsNodesBesideAnEarlierDocumentsActivation`                  |
| U-707 | Beside an activation another document raised under the cluster's old name, a document whose nodes are all `Online` raises its own request, controlled by it, and reports `ActivationRequested` (simplyblock-operator#1342)                                                      | Regression | `TestADocumentAsksForItsOwnActivationBesideAnotherDocumentsRequest`                |
| U-708 | Beside an activation another document raised, a `node_add` still running on a cluster that is activated (`in_expansion`) does not hold a document whose nodes are all `Online`, and no second operation is raised                                                               | Negative   | `TestADocumentBesideAnEarlierActivationDoesNotWaitOnAnotherDocumentsNodeAdd`       |
| U-732 | Regression (review of #1318): a node on the document's record in phase `Removed` is not waited for in `Activating`, with or without an activation another document raised, and no `AwaitingNodes` names it. Beside one, the document's request is the second                    | Regression | `TestARemovedNodeOnTheDocumentsRecordIsNotWaitedFor`                               |
| U-733 | A `Removed` node beside one still being provisioned does not start the `Activating` deadline running                                                                                                                                                                            | Boundary   | `TestARemovedNodeDoesNotRunOutTheDeadlineOfANodeOnItsWay`                          |
| U-734 | A late activation is asked for with one node `Removed` and the rest `Online`, and not with every node `Removed`                                                                                                                                                                 | Boundary   | `TestARemovedNodeDoesNotHoldBackALateActivation`                                   |
| U-735 | A `Removed` node of an earlier member does not hold back the next member's nodes, and a node that cannot be read yet still does                                                                                                                                                 | Boundary   | `TestARemovedNodeDoesNotHoldBackTheNextMember`                                     |
| U-752 | Regression (review of #1318): a document none of whose nodes is `Online` and one of whose nodes cannot be read keeps waiting in `Activating`, asks for no activation, and emits `AwaitingNodes`                                                                                 | Regression | `TestADocumentWhoseNodesCannotBeReadKeepsWaiting`                                  |
| U-753 | A document that finishes late beside an activation another document raised ends `Expanded`, raises its own request, and its `ActivatedLate` event says the activation was asked for                                                                                             | Positive   | `TestALateFinishBesideAnEarlierActivationAsksForItsOwn`                            |
| U-754 | An activation request under the cluster's name that no document controls does not finish the step for nodes that are not `Online`                                                                                                                                               | Negative   | `TestAnActivationNobodyOwnsIsNotTheDocumentsOwn`                                   |
| U-755 | Regression (second review of #1318): a late activation says the activation was asked for when the request it raised on the same pass cannot be read back yet                                                                                                                    | Regression | `TestALateActivationSaysItAskedBeforeTheCacheHoldsItsRequest`                      |
| U-756 | A late activation of a members document, whose requests are named by member, says the activation was asked for                                                                                                                                                                  | Regression | `TestALateActivationOfMembersSaysItAsked`                                          |
| U-757 | A node that cannot be read holds the member it belongs to and not a member whose own nodes were all removed                                                                                                                                                                     | Regression | `TestAMemberIsNotHeldByAnotherMembersNodeThatCannotBeRead`                         |
| U-758 | A member the document records no node for is neither finished as removed nor activated: it waits and raises `AwaitingNodes`                                                                                                                                                     | Regression | `TestAMemberWithNoNodeOnRecordWaitsAndSaysSo`                                      |
| U-759 | A late activation of a members document, the nodes of one member all removed, says for how many clusters it asked                                                                                                                                                               | Regression | `TestALateActivationOfMembersSaysForHowManyItAsked`                                |
| U-762 | A document with no node on record asks for no activation and waits                                                                                                                                                                                                              | Negative   | `TestADocumentWithNoNodeOnRecordAsksForNoActivation`                               |
| U-780 | The activation request is named `<document>-<cluster>-<hash>-activate` and is controlled by its document                                                                                                                                                                        | Positive   | `TestTheActivationRequestIsNamedForItsDocumentAndCluster`                          |
| U-781 | Regression (simplyblock-operator#1342): beside another document's request, a `node_add` running on a cluster that is not activated holds the document, and no activation is asked for inside the tail of the add                                                                | Regression | `TestADocumentBesideAnotherRequestWaitsForTheNodeAddsOfAClusterNotServingYet`      |
| U-782 | A cluster whose `status.status` is `active`, `degraded`, `read_only`, `in_expansion`, or `in_shrink` is asked for no activation whatever its phase: the step is done with `ActivationNotNeeded`, with a `node_add` running                                                      | Boundary   | `TestADocumentOfAnActivatedClusterAsksForNoActivation`                             |
| U-783 | A cluster with no status, or `unready`, or `in_activation`, is held for a running `node_add` whatever its phase, and the request is raised once the add is through                                                                                                              | Negative   | `TestAClusterNotActivatedIsHeldForANodeAdd`                                        |
| U-784 | A request the document controls under the old name `<cluster>-activate` is the step done, and no second request is raised under the new name                                                                                                                                    | Boundary   | `TestARequestTheDocumentRaisedUnderTheOldNameIsNotRaisedAgain`                     |
| U-785 | An object under the document's request name that the document does not control holds the step with `ActivationRequestTaken`, and nothing is raised                                                                                                                              | Negative   | `TestAnObjectUnderTheDocumentsRequestNameThatIsNotItsOwnHoldsTheStep`              |
| U-786 | A document name too long for the request's name is cut to 253 characters ahead of the hash: the same names give the same name, and names that differ past the cut give two                                                                                                      | Boundary   | `TestALongDocumentNameStillGivesARequestNameOfItsOwn`                              |
| U-787 | Regression (review of #1342): document `a-b` of cluster `c` and document `a` of cluster `b-c` have different request names, and neither is the old name of another cluster                                                                                                      | Regression | `TestARequestNameIsNotSharedByAnotherDocumentOrAnOldName`                          |
| U-823 | Regression (review of #1350): a `suspended` cluster is asked for no activation: the document waits with `AwaitingClusterRecovery`, and ends the step once the cluster is activated, or asks once it is `unready`                                                                | Regression | `TestASuspendedClusterIsLeftToTheControlPlane`                                     |
| U-788 | Regression (review of #1342): a create that finds the request's name taken by an object the document does not control does not finish the step, and emits `ActivationRequestTaken`                                                                                              | Regression | `TestACreateThatFindsTheNameTakenIsNotTakenForTheDocumentsOwn`                     |

`U-157` is the row that makes the minimum mean what it says. The count is of
storage nodes, and a fleet that reaches it by running several nodes on one worker
has bought no independent spare, because every node of a worker fails with it.

`U-161` is the invariant behind the generator rather than a case of it. A run
writes a draft and the draft's own validation refuses a scheme its fleet cannot
carry, so a generator that proposed one would produce documents nobody can
approve.

---

## 2. Integration Tests

Full reconcile loop against a real Kubernetes API server via `envtest`. The
immutability rules are CEL and cannot be exercised any other way.

| #        | Scenario                                                                                                               | Type     | Test                                                          |
|----------|------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------|
| I-01     | An approved config edited: rejected by the immutability rule                                                           | Negative | —                                                             |
| I-02     | An unapproved config edited: accepted                                                                                  | Positive | —                                                             |
| I-03     | `spec.approved` set true, then false: the withdrawal is rejected                                                       | Negative | —                                                             |
| I-04     | `spec.approved` false, then true: accepted                                                                             | Positive | —                                                             |
| I-05     | An approved config edited only in `metadata`: accepted, since the rule is on spec                                      | Boundary | —                                                             |
| I-06     | `spec.nodeSets` omitted: rejected as `Required`                                                                        | Negative | —                                                             |
| I-07     | `spec.nodeSets` empty: rejected by `MinItems`                                                                          | Boundary | —                                                             |
| I-08     | `spec.environment` outside the enum: rejected                                                                          | Negative | —                                                             |
| I-09     | A group with 201 workers: rejected by `MaxItems`                                                                       | Boundary | —                                                             |
| I-10     | A group with duplicate workers: rejected by `listType=set`                                                             | Negative | —                                                             |
| ~~I-11~~ | `spec.nodeSets[].sizing` omitted: rejected as `Required`. Withdrawn: the field is gone, and `I-52` is what replaces it | —        | —                                                             |
| I-12     | `OperatorOps.spec.action` outside the enum: rejected                                                                   | Negative | —                                                             |
| I-13     | `OperatorOps.spec.action` changed after creation: rejected as immutable                                                | Negative | —                                                             |
| I-14     | Short names `cdc` and `oops` resolve to the same lists as the full kinds                                               | Positive | —                                                             |
| I-15     | A full expansion against a real API server: cluster and nodes exist afterward                                          | Positive | —                                                             |
| I-16     | Deleting the config afterward: the cluster and nodes survive                                                           | Positive | —                                                             |
| I-17     | Two configs in two namespaces with the same name: neither reads the other                                              | Negative | —                                                             |
| I-18     | Two configs in one namespace naming one cluster: the second is refused                                                 | Negative | —                                                             |
| I-19     | The controller's role covers every object the expansion creates                                                        | Positive | —                                                             |
| I-20     | A `devices` block with neither `nvme` nor `block`: rejected by the CEL rule                                            | Negative | —                                                             |
| I-21     | A `devices` block with only `nvme`: accepted                                                                           | Boundary | —                                                             |
| I-22     | A `devices` block with duplicate `nvme` entries: rejected by `listType=set`                                            | Negative | —                                                             |
| I-23     | A `devices` block carrying a filter field such as `pcieDenyList`: rejected                                             | Negative | —                                                             |
| I-34     | `devices.nvme` holding a well-formed PCI address: accepted                                                             | Positive | —                                                             |
| I-35     | `devices.nvme` holding a device path: rejected by the item pattern                                                     | Negative | —                                                             |
| I-36     | `devices.nvme` holding a truncated PCI address: rejected by the item pattern                                           | Negative | —                                                             |
| I-37     | `devices.block` holding a path under `/dev`: accepted                                                                  | Positive | —                                                             |
| I-38     | `devices.block` holding a bare device name: rejected by the item pattern                                               | Negative | —                                                             |
| I-39     | `devices.block` holding a path outside `/dev`: rejected by the item pattern                                            | Negative | —                                                             |
| I-24     | The webhook is registered for `create` and `update` on the kind                                                        | Positive | —                                                             |
| I-25     | An approving apply naming a missing worker: rejected by the API server                                                 | Negative | —                                                             |
| I-26     | The same document with the worker created first: accepted                                                              | Positive | —                                                             |
| I-27     | An invalid draft applied unapproved: accepted, and `status.message` reports it                                         | Positive | —                                                             |
| I-28     | An edit to an approved document: rejected, and the stored object is unchanged                                          | Negative | —                                                             |
| I-61     | An edit to a draft nobody approved, of a setting a StorageCluster freezes: accepted                                    | Positive | `TestAnUnapprovedDocumentTakesAnyEdit`                        |
| I-62     | The schema carries no update rule but the one keeping approval one-way                                                 | Negative | `TestTheDeploymentConfigSchemaCarriesNoUpdateRuleButApproval` |
| I-29     | `enableLogicalBlockDevices` outside a boolean: rejected by the schema                                                  | Negative | —                                                             |
| I-30     | A group whose `devices.block` names a path: accepted                                                                   | Positive | —                                                             |
| I-31     | `enablePartitionedDevices` outside a boolean: rejected by the schema                                                   | Negative | —                                                             |
| I-63     | `blockDeviceUnit` on a run without `enableLogicalBlockDevices`: rejected, naming what to set                           | Negative | `TestTheBlockDeviceUnitNeedsTheBlockClass`                    |
| I-64     | `blockDeviceUnit` `Disks` or `Partitions` on a logical block device run: accepted                                      | Positive | `TestTheBlockDeviceUnitNeedsTheBlockClass`                    |
| I-32     | Approving a config naming a mounted device: accepted by the API server, then `Failed` at `Validating`                  | Negative | —                                                             |
| I-33     | Approving a config naming a partitioned device: accepted and expanded                                                  | Positive | —                                                             |
| I-40     | A group naming both `nvme` and `block`: rejected by the selection's CEL rule                                           | Negative | —                                                             |
| I-41     | Two groups of one node set naming different classes: rejected by the spec's CEL rule                                   | Negative | —                                                             |
| I-42     | Two node sets naming different classes: rejected by the same rule                                                      | Negative | —                                                             |
| I-43     | Every group of every node set naming `block`: accepted                                                                 | Positive | —                                                             |
| I-44     | `enableLogicalBlockDevices` with a `pcieDenyList`: rejected by the discover block's CEL rule                           | Negative | `TestTheFiltersOfTheClassNotScannedAreRefused`                |
| I-45     | `blockDenyList` with `enableLogicalBlockDevices` unset: rejected by the same rule                                      | Negative | `TestTheFiltersOfTheClassNotScannedAreRefused`                |
| I-46     | `enableLogicalBlockDevices` with a `blockAllowList`: accepted                                                          | Positive | `TestABlockRunStatesItsClassOnTheDiscoverBlock`               |
| I-47     | The PCI filters with `enableLogicalBlockDevices` unset: accepted                                                       | Positive | —                                                             |
| I-48     | A group's `failureDomain` of `rack-b`: accepted                                                                        | Positive | —                                                             |
| I-49     | A `failureDomain` holding a slash, and one of 64 characters: both rejected by the schema                               | Boundary | —                                                             |
| I-50     | `spec.cluster.maxSubsystemCount` omitted on a creating document: rejected as `Required`                                | Negative | —                                                             |
| I-51     | A node set's `sizing` carrying `maxSubsystemCount`: pruned rather than stored                                          | Boundary | —                                                             |
| I-52     | A node set carrying a `sizing` block at all: pruned rather than stored                                                 | Boundary | —                                                             |
| I-53     | `spec.cluster.vcpuCount` omitted on a creating document: rejected as `Required`                                        | Negative | —                                                             |
| I-54     | `spec.cluster.minHugePagesSize` omitted: accepted, and each node uses the computed minimum                             | Boundary | —                                                             |
| I-55     | A document whose cluster template states a scheme outside the supported seven: rejected by the schema                  | Negative | `TestTheDocumentsSchemaRefusesAnUnsupportedScheme`            |
| I-56     | An image slot stating no `imagePullPolicy`: the stored document reads `Always`                                         | Boundary | `TestTheApiserverStampsAndPolicesTheImageSlots`               |
| I-57     | An `imagePullPolicy` outside the enum: rejected                                                                        | Negative | `TestTheApiserverStampsAndPolicesTheImageSlots`               |
| I-58     | An image from a registry outside the trusted set: rejected by the pattern                                              | Negative | `TestTheApiserverStampsAndPolicesTheImageSlots`               |
| I-59     | `deviceFilter.enableLogicalBlockDevices`, the class inside the filter: rejected as an unknown field                    | Negative | `TestTheDeviceFilterNoLongerCarriesTheClass`                  |
| I-60     | A `journalManager.count` below 3: rejected by the minimum                                                              | Negative | `TestAJournalCountBelowThreeIsRefusedBySchema`                |

---

## 3. End-to-End Tests

A live deployment with real workers carrying real NVMe devices, which is the only
place discovery's central question can be answered.

| #        | Scenario                                                                                              | Type     | Test |
|----------|-------------------------------------------------------------------------------------------------------|----------|------|
| E-01     | Discovery on a fresh cluster: a draft naming every worker and its devices                             | Positive | —    |
| E-02     | A worker booting from NVMe: the boot device is excluded as mounted                                    | Negative | —    |
| E-03     | A reviewer corrects the device list, approves, and the fleet comes up                                 | Positive | —    |
| ~~E-04~~ | Discovery against an existing deployment. Withdrawn with the adoption path (design §8.1)              | —        | —    |
| ~~E-05~~ | Approving that draft adopts the running cluster. Withdrawn: adoption is design-storagecluster.md §4.3 | —        | —    |
| E-06     | A second config adds a rack to the running cluster                                                    | Positive | —    |
| E-07     | Deleting every config: the cluster keeps serving I/O                                                  | Positive | —    |
| E-08     | An expansion of twenty workers: `nodeProvisioningBudget` still bounds the adds                        | Boundary | —    |
| E-11     | Sustained I/O during an expansion that adds nodes: no interruption                                    | Positive | —    |
| E-12     | Discovery with the flag set on a worker with SATA disks: they reach the draft                         | Positive | —    |
| E-13     | A cluster built from logical block devices serves I/O                                                 | Positive | —    |
| E-14     | A partitioned device forced into a group: the node comes up using it                                  | Positive | —    |
| E-15     | A device mounted on the worker: no draft and no expansion ever claims it                              | Negative | —    |
| E-16     | A block-device deployment end to end: the cluster reports `deviceClass: LogicalBlock` and serves I/O  | Positive | —    |

`E-09` and `E-10` covered the same removed action, and their IDs are retired too.

---

## 4. Manual Scenarios

`M-01` was the operator upgrading itself, which design §7.1 removed. Its ID is
retired.

### M-02: Availability, its override, and what a reviewer still has to correct

**Design reference:** §8.2.

**What to verify:** both halves of the availability rule on a real machine. The
inspection is what keeps a device in use out of every draft, and the approval gate
is what catches the devices it lets through that this cluster should not own.

**Test concept:**

1. Prepare a worker that boots from one device, has a second device mounted at a
   path, a third carrying a stale partition table, and a fourth idle and clean.
2. Run discovery with no `deviceFilter`, and confirm the draft lists the fourth
   device and none of the first three.
3. Re-run with `enablePartitionedDevices` set, and confirm the third device now
   appears while the first two still do not.
4. Approve that draft and confirm the node comes up using both devices, which is
   the forced-use path of design §8.2.
5. Repeat step 2 on a worker whose idle device is a scratch disk this cluster
   should not own, and confirm the only thing that stops it being consumed is a
   reviewer deleting the entry before approving.
6. Confirm the worker still boots throughout.

### M-03: A config that names an already-managed cluster

**Design reference:** §6.

**What to verify:** that the refusal is legible rather than a silent no-op, since
this is the mistake an administrator makes when growing a fleet by copying the
first config.

**Test concept:**

1. Expand a config that creates cluster `production`.
2. Copy it, change nothing, and approve the copy.
3. Confirm the second config reaches `Failed` with `ClusterExists`, and that the
   running cluster and its nodes are untouched.
4. Set `clusterRef: production` on a third copy carrying only a new node set, and
   confirm it adds those nodes and nothing else.

---

## 5. Coverage Summary

| Class       | Scenarios | Covered | Not covered | Withdrawn |
|-------------|-----------|---------|-------------|-----------|
| Unit        | 180       | 47      | 133         | 9         |
| Integration | 56        | 3       | 53          | 1         |
| E2E         | 12        | 0       | 12          | 2         |
| Manual      | 2         | 0       | 2           | 0         |
| **Total**   | **250**   | **50**  | **200**     | **12**    |

A withdrawn row is one whose behavior the design removed. Its identifier stays in
the matrix, struck through, because identifiers are never reused. It counts as
neither a scenario nor a gap. Three are the adoption path design §8.1 no longer
has, since discovery reads the cluster it runs in and makes no backend call. Seven
are the mixed-class deployment: a cluster is built out of one class of device
(design §3.1), so the rows that expanded a mixed document, advised against it, or
combined a filter with the class it does not select describe behavior the design
replaced with a rejection. The last two are the node set's sizing, which the same
section moved to the cluster block, leaving a set with no sizing to omit or to
differ in.

The covered column counts the rows that name a test. The rest were written before
the kinds existed and have not been re-audited against what was since built, so an
uncovered row here says that nobody has checked rather than that nothing runs.
Every row is a specification either way, and the plan's value is that it says what
the kinds have to do rather than what somebody remembers deciding.

The distribution is worth reading, though. Seventy per cent of the scenarios
are unit tests, which is higher than any other plan in this repository, and that
is a property of the design rather than an accident: expansion is a pure function
of a document plus the cluster's current state, so almost all of it is provable
against a fake client.

---

## 6. What Is Not Yet Covered

| #             | Gap                                                          | Reason                                                                                                                                                                                 |
|---------------|--------------------------------------------------------------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-01 … U-11   | Draft validation                                             | The kind does not exist                                                                                                                                                                |
| U-12 … U-26   | Expansion                                                    | The kind does not exist. These are the rows to write first, because they are pure and they are what the document is for                                                                |
| U-27 … U-34   | Create-only semantics                                        | The kind does not exist. `U-32` to `U-34` are the rows that keep a typo from becoming a data-loss event (design §6)                                                                    |
| U-35 … U-45   | Approval and deletion                                        | The kind does not exist                                                                                                                                                                |
| U-46 … U-62   | Discovery                                                    | `OperatorOps` does not exist, and there is no discovery code of any kind in the repository                                                                                             |
| U-63 … U-75   | `OperatorOps` lifecycle                                      | The kind does not exist                                                                                                                                                                |
| U-76 … U-85   | Device selection and the discovery filter                    | Neither kind exists. `U-85` is the row that holds design §8.1's rule that a filter is an input and never a stored field                                                                |
| U-86 … U-100  | The approval webhook                                         | Neither the kind nor the webhook exists. `U-98` and `U-99` are the rows that keep discovery unexempted, which design §5.2 requires                                                     |
| U-101 … U-108 | Backend device classes                                       | Neither kind exists. Both members expand into `config.deviceNames`, which design §3.1 settles, so what these rows hold is which class a run scans                                      |
| U-109 … U-115 | Device availability                                          | Neither kind exists. Mount and busy state is the node's own answer, so these rows fake the inventory and `E-15` is what proves the real one                                            |
| U-116 … U-131 | Environment, mixing, and re-discovery                        | Neither kind exists. These are the rows the resolved questions of design §12 turned from undecided into testable                                                                       |
| U-132 … U-134 | Device validation before expansion                           | Neither kind exists. These replace the admission-time device check that design §5.1 hands to discovery                                                                                 |
| U-135 … U-147 | The device class of a cluster                                | Neither kind exists. `U-140` to `U-142` are the rows that hold the stamp one-way, and `U-145` to `U-147` the comparison a schema cannot make                                           |
| U-148 … U-150 | Cluster-scoped sizing                                        | Neither kind exists. `U-149` is the row that keeps `maxSubsystemCount` off the node, which design §3.1 and design-storagenode.md §3.1 both turn on                                     |
| I-01 … I-54   | Every admission rule and the real-API-server expansion       | Needs `envtest`, because CEL and `Required` are enforced by the API server and a fake client applies neither. `I-40` to `I-47` are the two device-class rules, which exist only as CEL |
| E-01 … E-16   | All end-to-end scenarios                                     | Needs a live deployment with real devices. The e2e harness under `test/` is not committed yet                                                                                          |
| E-02          | Distinguishing the boot device                               | Design §8.2 says discovery cannot do this, so the row asserts that it reports rather than chooses. It needs real hardware                                                              |
| M-02, M-03    | Device availability and its override, and a duplicate config | Need a worker with a mounted, a partitioned, and an idle device, and a running cluster                                                                                                 |
| Metrics       | The eight metrics of design §9.2                             | Designed, not built                                                                                                                                                                    |
| Q1            | The `KubernetesEnvironment` to flag mapping                  | Design §12 states it only for `OpenShift`, so `U-117` asserts that `Vanilla` differs from it without asserting what it is                                                              |

### Axis coverage

| Axis               | Value                                  | Scenarios                  |
|--------------------|----------------------------------------|----------------------------|
| Cluster topology   | One worker                             | U-49                       |
|                    | Two or three workers                   | U-12, U-46, U-47           |
|                    | Twenty or more                         | E-08                       |
|                    | None schedulable                       | U-48                       |
| Sockets per worker | One                                    | U-12                       |
|                    | Two                                    | U-13                       |
|                    | Two with two nodes per socket          | U-14                       |
| Deployment shape   | Create a new cluster                   | U-27, E-01, E-03           |
|                    | Add to an existing cluster             | U-29, U-31, E-06, M-03     |
|                    | Refused conflict                       | U-28, U-30, I-18, M-03     |
| Namespace count    | Single                                 | Every scenario except I-17 |
|                    | Multiple                               | I-17                       |
| Approval state     | Draft, valid                           | U-01, U-35                 |
|                    | Draft, invalid                         | U-02, U-03, U-06, U-07     |
|                    | Approved                               | U-36, I-01, I-03           |
|                    | Being approved, valid                  | U-89, I-26                 |
|                    | Being approved, invalid                | U-90, U-92, U-94, I-25     |
| Dependency health  | Control plane ready                    | U-27                       |
|                    | Not ready                              | U-39, U-41                 |
|                    | Becomes ready                          | U-40                       |
| Lifecycle          | Re-expansion after a crash             | U-20, U-21                 |
|                    | Deletion after expansion               | U-42, I-16, E-07           |
| Object scale       | Zero workers                           | U-48                       |
|                    | One group, one worker                  | U-49                       |
|                    | Twenty workers                         | E-08                       |
| Device selection   | PCI addresses (`nvme`)                 | U-76, U-80, I-21, I-34     |
|                    | Block devices (`block`)                | U-77, I-37                 |
|                    | A shape in the wrong member            | I-35, I-38                 |
|                    | A malformed shape                      | I-36, I-39                 |
|                    | Both in one group                      | I-40                       |
|                    | Two groups disagreeing                 | I-41, I-42                 |
|                    | Neither declared                       | U-79, I-20                 |
| Availability       | Idle, unpartitioned                    | U-109, U-115               |
|                    | Mounted                                | U-110, U-114, E-02, E-15   |
|                    | Busy without a mount                   | U-111                      |
|                    | Partitioned, not waived                | U-112                      |
|                    | Partitioned, waived                    | U-113, E-14                |
| Backend class      | NVMe only                              | U-101, U-103, U-140        |
|                    | Logical block only                     | U-104, U-135, U-141, E-13  |
|                    | Both on one worker, NVMe scanned       | U-139                      |
|                    | Both on one worker, block scanned      | U-135, E-12                |
|                    | Disagreeing with the cluster's class   | U-143, U-146               |
| Discovery filter   | Absent                                 | U-84                       |
|                    | Allow, deny, model, size               | U-80, U-81, U-82           |
|                    | The block class's lists                | U-136, U-137, I-46         |
|                    | A list for the class not scanned       | I-44, I-45                 |
|                    | Matches nothing                        | U-83                       |
| Distribution       | OpenShift                              | U-54, U-116                |
|                    | Vanilla or unrecognized                | U-55, U-117                |
|                    | Unset                                  | U-118                      |
| Distribution proof | Node labels                            | U-128                      |
|                    | A cluster-scoped service               | U-129                      |
|                    | Conflicting evidence                   | U-130                      |
| Discovery run      | First, against nothing                 | U-56, E-01                 |
|                    | Against workers a cluster already uses | U-123, U-127               |
|                    | Against a cluster it deployed          | U-123, U-126               |
|                    | Nothing left unclaimed                 | U-127                      |

**The deployment-shape axis is the one this document exists for**, and all four
of its values have rows. The refused-conflict value matters most: design §6
chooses refusal over merging, and `U-28`, `U-30`, and `M-03` are what would catch
a later implementation quietly deciding to merge instead.

**The device-inspection axis is still hardware-only.** Whether a device is
mounted, busy, or partitioned is the node's own answer, so `E-02`, `E-12`, `E-14`,
`E-15`, and `M-02` are the only rows that exercise it. `U-101` to `U-115` run
against a faked inventory and prove a weaker claim: that discovery applies the
rule it was given to the answers it was handed, not that the answers were right.
That gap is the reason design §8.2 puts the reviewer after the inspection rather
than trusting it.
