<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Test Plan: StorageNode and StorageNodeOps

Related design: [`designs/crd-redesign/design-storagenode.md`](../designs/crd-redesign/design-storagenode.md)

Supersedes `test-plan-storagenode-ops.md` and `test-plan-drain-remove.md`, both
removed in the same change. Their scenarios were prose rows without permanent
identifiers, and they are re-expressed here with IDs, keeping the original wording
wherever it survived the rework.

Scope is the operator, its webhooks, and the Kubernetes surface this repository
builds. The control plane (`sbcli`) and SPDK are dependencies, faked at the
boundary: what a row asserts is the operator's response to a control-plane
answer, never the control plane's own behavior.

Scenario IDs are permanent and are never reused or renumbered. A `—` in the
`Test` column means nothing implements the scenario yet, and every such row
reappears in §6 with its reason. A struck-through ID is a scenario that does not
describe the shipped system, kept because review history cites it, and its
`Test` column names the row that replaced it.

Both kinds ship at `v1alpha2` and every row names that spelling: `spec.clusterRef`
for the parent, `spec.config` for the per-node block, `spec.slot` for the socket
ordinal, `spec.nodeRef` for the operation's target, `status.step` for its
position, and PascalCase action values (`Remove`, `Migrate`). The reconcilers live
in `operator/internal/controllers/node/`, and the retired `StorageNodeSet` that
several rows were first written against is gone: the workload objects belong to
the `StorageCluster`, and the node's own object name is derived by the
`ClusterDeploymentConfig` expansion that creates it.

| Class       | Prefix | Harness                                                                          |
|-------------|--------|----------------------------------------------------------------------------------|
| Unit        | `U-`   | No cluster: pure functions, a fake `client.Client`, and a scripted control plane |
| Integration | `I-`   | Full reconcile loop against `envtest` and a mock backend                         |
| E2E         | `E-`   | Live simplyblock cluster, real data path                                         |
| Manual      | `M-`   | Needs failure injection or orchestration not automated yet                       |

---

## 1. Unit Tests

Pure functions and single reconcile calls against a fake client, with the control
plane replaced by the scripted surface in
`operator/internal/controllers/node/fixtures_test.go`, which answers what a case
states and records what was asked of it. No Kubernetes API server is involved.

### Entity: Object Naming (design §3.1)

File: `operator/internal/controllers/deployment/nodename_test.go`

The name is derived from the cluster, the worker, and the slot through atlas-lib's
formula, so it is deterministic and the same three inputs always produce it again.
The rows that described a random identifier are struck: an expansion finds the
node it already created by the worker and slot its spec records, so the name is a
function of those three inputs and of nothing else.

| #        | Scenario                                                             | Type     | Test                                      |
|----------|----------------------------------------------------------------------|----------|-------------------------------------------|
| U-01     | A generated name is non-empty, lowercase, and at most 63 characters  | Positive | `TestANodeNameFitsTheLabelItIsCopiedInto` |
| U-02     | A parent name long enough to overflow is truncated to a valid label  | Boundary | `TestANodeNameFitsTheLabelItIsCopiedInto` |
| ~~U-03~~ | ~~Two calls with the same parent name produce different names~~      | Positive | Superseded by U-265                       |
| U-04     | A generated name contains only DNS-label characters                  | Positive | `TestANodeNameFitsTheLabelItIsCopiedInto` |
| ~~U-05~~ | ~~Uppercase and underscores in a worker hostname are replaced~~      | Negative | Superseded by U-265                       |
| ~~U-06~~ | ~~Leading and trailing hyphens are stripped from a sanitized label~~ | Boundary | Superseded by U-265                       |
| ~~U-07~~ | ~~A name collision on create is retried with a fresh identifier~~    | Negative | Superseded by U-266                       |
| ~~U-08~~ | ~~The generated name encodes neither the worker nor the socket~~     | Negative | Superseded by U-265                       |
| U-265    | The same cluster, worker, and slot derive the same name every time   | Positive | —                                         |
| U-266    | Two workers whose names share a long prefix do not collide           | Boundary | —                                         |

### Entity: Provisioning Gates (design §4.2)

Files: `operator/internal/controllers/node/provisioning_test.go`,
`slot_race_test.go`, `provisioningslots_test.go`, `resolve_retry_test.go`

| #     | Scenario                                                                                                                                  | Type       | Test                                                      |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------|------------|-----------------------------------------------------------|
| U-09  | `enableFailureDomains` set and no fault group declared: provisioning is held                                                              | Negative   | `TestANodeWithNoFaultGroupIsHeldRatherThanRefused`        |
| U-10  | `enableFailureDomains` set and a fault group present: provisioning proceeds                                                               | Positive   | `TestANodeThatDeclaresItsFaultGroupPasses`                |
| U-11  | `enableFailureDomains` unset: the fault group is not required                                                                             | Negative   | `TestANodeThatDeclaresItsFaultGroupPasses`                |
| U-12  | A `failureDomain` label of `0`: a label like any other, not read as unset                                                                 | Boundary   | —                                                         |
| U-13  | Held provisioning emits `FailureDomainMissing` and issues no `POST`                                                                       | Negative   | `TestANodeWithNoFaultGroupIsHeldRatherThanRefused`        |
| U-449 | The add sends the label's index from the cluster's `status.failureDomains`                                                                | Positive   | `TestAFaultGroupIsSentAsTheIndexTheClusterMapsItTo`       |
| U-534 | `enableFailureDomains` off and a label present: the add sends no failure domain (2026-10-24-node-add-failure-domain-on-a-cluster-without) | Regression | `TestAFaultGroupIsNotSentToAClusterWithoutFailureDomains` |
| U-14  | The worker's storage-node API answers: the host check passes                                                                              | Positive   | —                                                         |
| U-15  | The worker's storage-node API is unreachable: held, no `POST`                                                                             | Negative   | —                                                         |
| U-16  | TLS is enabled and the CA is missing: the host check fails informatively                                                                  | Negative   | —                                                         |
| U-17  | The host check retries until the endpoint answers                                                                                         | Positive   | —                                                         |
| U-18  | Nothing in flight and one slot free: exactly one of three waiting nodes takes it                                                          | Boundary   | `TestOnlyOneNodeTakesAFreeSlot`                           |
| U-19  | Siblings past `Posting` without a UUID hold the slot                                                                                      | Positive   | `TestANodeInFlightFillsTheCap`                            |
| U-20  | The node counts every sibling but itself                                                                                                  | Boundary   | —                                                         |
| U-21  | Two nodes on one worker count as one in-flight worker, not two                                                                            | Boundary   | —                                                         |
| U-22  | A worker already in flight does not block another worker under the limit                                                                  | Positive   | `TestACapOfTwoAdmitsTwo`                                  |
| U-23  | `nodeProvisioningBudget` reached: the node holds at `AwaitingSlot` and issues no `POST`                                                   | Negative   | `TestANodeInFlightFillsTheCap`                            |
| U-24  | Workers hosting a FoundationDB pod are identified                                                                                         | Positive   | —                                                         |
| U-25  | A FoundationDB worker holds while another FoundationDB worker is in flight                                                                | Negative   | —                                                         |
| U-26  | A FoundationDB worker holds even when `nodeProvisioningBudget` allows more                                                                | Boundary   | —                                                         |
| U-27  | A non-FoundationDB worker is not held by a FoundationDB worker in flight                                                                  | Negative   | —                                                         |
| U-267 | The same waiting node wins the slot on every pass, so nobody overtakes it                                                                 | Positive   | `TestTheChoiceIsStable`                                   |
| U-391 | Three nodes reconciling against a cache holding only themselves: one slot admits one                                                      | Regression | `TestTheCapHoldsWhenNodesCannotSeeEachOther`              |
| U-392 | The same, with two slots free: two are admitted and the third is not                                                                      | Regression | `TestACapOfTwoHoldsWhenNodesCannotSeeEachOther`           |
| U-393 | A slot taken against a cluster read the holder has not seen is refused                                                                    | Regression | `TestASlotTakenFromAStaleReadIsRefused`                   |
| U-394 | Taking a slot records the worker and the object that took it on the cluster                                                               | Positive   | `TestTakingASlotIsRecordedOnTheCluster`                   |
| U-395 | Re-entering `AwaitingSlot` with a slot held keeps the one entry                                                                           | Boundary   | `TestASlotIsNotTakenTwice`                                |
| U-396 | A node releases the slot it holds and leaves another node's alone                                                                         | Boundary   | `TestASlotIsReleasedOnlyByItsHolder`                      |
| U-397 | A slot whose `StorageNode` no longer exists is reaped, so the cap reopens                                                                 | Regression | `TestASlotWhoseNodeIsGoneIsReaped`                        |
| U-398 | A slot whose holder already has its UUID is reaped                                                                                        | Regression | `TestASlotWhoseNodeIsFinishedIsReaped`                    |
| U-399 | A worker's second socket takes no second slot and resolves against the first                                                              | Regression | `TestASecondSocketDoesNotTakeASecondSlot`                 |
| U-400 | A backend node appearing while a node queues for a slot is adopted, not re-added                                                          | Regression | `TestANodeWaitingForASlotAdoptsTheNodeThatAppeared`       |
| U-401 | No backend node for the worker: the queue takes its slot as before                                                                        | Negative   | `TestANodeWithNoBackendNodeStillTakesItsSlot`             |
| U-402 | A slot is held while the control plane still reports the node in_creation                                                                 | Regression | `TestASlotIsHeldUntilTheAddIsFinished`                    |
| U-403 | The slot goes back once the node leaves in_creation                                                                                       | Positive   | `TestTheSlotGoesBackWhenTheNodeLeavesCreation`            |
| U-404 | Every enrolled worker has a per-node entry, across a node set that grows mid-pass                                                         | Regression | `TestEveryEnrolledWorkerHasAnEntry`                       |
| U-405 | A node stating no journal count leaves ha_jm_count to the control plane                                                                   | Regression | `TestAnUnstatedJournalCountIsLeftToTheControlPlane`       |
| U-406 | An unstated count is absent from the request rather than sent as zero                                                                     | Boundary   | `TestAnUnstatedJournalCountIsNotOnTheWire`                |
| U-407 | A stated journal count is sent as it stands                                                                                               | Positive   | `TestAStatedJournalCountIsSent`                           |
| U-408 | The pass publishes the spdk-proxy endpoints, so the builder has a caller                                                                  | Regression | `TestThePassPublishesTheProxyEndpoints`                   |
| U-409 | A worker per-pod name resolves to its address on the right port                                                                           | Regression | `TestTheSPDKProxyNamesArePublished`                       |
| U-410 | One slice per RPC port                                                                                                                    | Positive   | `TestEachRPCPortGetsItsOwnSlice`                          |
| U-411 | A pod with no address is left unpublished rather than published with none                                                                 | Negative   | `TestAPodWithNoAddressIsNotPublished`                     |
| U-412 | Two workers sharing a first DNS label are refused, not merged                                                                             | Negative   | `TestACollidingWorkerNameIsRefused`                       |
| U-413 | A pushed control-plane change wakes the node controller                                                                                   | Regression | `TestAPushedNodeChangeWakesTheController`                 |
| U-414 | A deployment with no informer is given no stream source                                                                                   | Negative   | `TestNoInformerIsNoSource`                                |

### Entity: The Provisioning Claim (design §4.2)

File: `operator/internal/controllers/node/provisioning_test.go`

The claim is the transition into `Posting`, written as an optimistic-lock patch so
that two objects for one worker cannot both conclude the add is theirs to make.

| #     | Scenario                                                                              | Type     | Test                                                      |
|-------|---------------------------------------------------------------------------------------|----------|-----------------------------------------------------------|
| U-28  | The transition into `Posting` is persisted before the `POST` is issued                | Positive | —                                                         |
| U-29  | A second reconciler at the same `resourceVersion`: 409, backs off, issues no `POST`   | Negative | —                                                         |
| U-30  | A sibling socket already at `Posting`: this object enters `Resolving` without posting | Negative | —                                                         |
| U-31  | A sibling socket at `Resolving`: this object enters `Resolving` without posting       | Negative | —                                                         |
| U-32  | The `POST` returns 5xx: the step stays `Posting` and is retried                       | Negative | —                                                         |
| U-33  | The `POST` returns 4xx: the step stays `Posting`, and the body is in the event        | Negative | —                                                         |
| U-34  | The `POST` times out: the step is not advanced and no second `POST` is issued         | Negative | —                                                         |
| U-35  | The `POST` succeeds: the step advances to `Resolving`                                 | Positive | `TestPostingIssuesTheAddOnce`                             |
| U-268 | The add carries the node's own images, memory, and journal settings                   | Positive | `TestTheAddCarriesWhatTheNodeSaysAboutItself`             |
| U-269 | A node stating no journal settings is added with the documented defaults              | Boundary | `TestAnUnstatedJournalIsTheDefaultRatherThanNothing`      |
| U-270 | A fault group that is a number is sent as one, and a named group is not sent          | Boundary | `TestOnlyAFaultGroupThatIsANumberIsSentToTheControlPlane` |
| U-271 | A step no provisioning path declares: refused rather than stalled                     | Negative | `TestAStepNoProvisioningPathDeclaresIsRefused`            |

### Entity: UUID Resolution and Adoption (design §4.2, §4.3)

Files: `operator/internal/controllers/node/provisioning_test.go`,
`resolve_retry_test.go`

| #        | Scenario                                                                           | Type     | Test                                                |
|----------|------------------------------------------------------------------------------------|----------|-----------------------------------------------------|
| U-36     | The worker's internal IP is resolved from the Kubernetes `Node`                    | Positive | —                                                   |
| U-37     | The Kubernetes `Node` carries no internal address: held, not failed                | Negative | —                                                   |
| U-38     | One backend node at the worker's IP: matched to `slot` 0                           | Positive | `TestANodeAlreadyAtTheWorkersAddressIsAdopted`      |
| U-39     | Two backend nodes at one IP: sorted by RPC port and matched by `slot`              | Positive | —                                                   |
| U-40     | `slot` beyond the number of backend nodes at the IP: held, not matched             | Boundary | —                                                   |
| U-41     | No backend node at the worker's IP: `Resolving` holds                              | Negative | `TestResolvingWaitsWhileTheAddIsStillRunning`       |
| U-42     | The control plane errors during resolution: held, and the step is not advanced     | Negative | —                                                   |
| U-43     | The `Resolving` deadline expires: the node is marked failed rather than polling on | Boundary | —                                                   |
| U-44     | An upgrade Secret is present: the node adopts without a `POST`                     | Positive | `TestAnUpgradeAdoptionDivertsBeforeTheHostIsProbed` |
| ~~U-45~~ | ~~An upgrade Secret is present but empty: falls through to the normal path~~       | Negative | Superseded by U-272                                 |
| U-46     | A backend node already exists at the worker's IP: adopted rather than added        | Positive | `TestANodeAlreadyAtTheWorkersAddressIsAdopted`      |
| U-47     | Adoption records the backend UUID and leaves `status.phase` at `Online`            | Positive | —                                                   |
| U-272    | The upgrade Secret's presence is the whole signal, whatever it holds               | Boundary | `TestAnUpgradeAdoptionDivertsBeforeTheHostIsProbed` |
| U-273    | The `node_add` left the task window without producing a node: the add is reissued  | Negative | `TestResolvingAsksAgainWhenTheAddIsOver`            |
| U-274    | No `node_add` in the window at all: the add is reissued rather than waited out     | Boundary | `TestResolvingAsksAgainWhenNoAddIsInTheWindow`      |
| U-275    | An unrelated task in the window does not hold `Resolving` open                     | Negative | `TestAnUnrelatedRunningTaskDoesNotHoldResolving`    |

### Entity: Steady-State Sync (design §4.4)

File: `operator/internal/controllers/node/syncstatus_test.go`

| #     | Scenario                                                                       | Type       | Test                                                          |
|-------|--------------------------------------------------------------------------------|------------|---------------------------------------------------------------|
| U-48  | A streamed node object writes `status.status`, `health`, and the resources     | Positive   | `TestAPushedNodeIsReadFromTheStreamRatherThanAskedFor`        |
| U-49  | Nothing changed since the last pass: the reconcile issues no status patch      | Negative   | `TestAPassThatFoundNothingNewWritesNothing`                   |
| U-50  | The control-plane assigned fault group differs from the requested one          | Positive   | —                                                             |
| U-51  | A malformed streamed object: an error rather than a nil dereference            | Negative   | —                                                             |
| U-52  | `status.observedGeneration` matches `metadata.generation` after a sync         | Positive   | —                                                             |
| U-236 | A node reporting 3 of 4 devices online: `devices.online` 3, `devices.total` 4  | Positive   | —                                                             |
| U-237 | A node whose devices have not been reported: `devices` absent, not `{0, 0}`    | Boundary   | —                                                             |
| U-238 | A node with zero devices online: `devices.online` is 0 and present             | Boundary   | —                                                             |
| U-249 | The first capacity sample: `resources.capacity` written with its `sampledAt`   | Positive   | `TestAFirstCapacityReadingIsAlwaysWritten`                    |
| U-250 | A sample under the one-percent threshold: the reconcile issues no patch        | Negative   | `TestASampleIsWrittenOnlyWhenItSaysSomethingNew`              |
| U-251 | A sample over it: the new used size and the new sample time are written        | Positive   | `TestASampleIsWrittenOnlyWhenItSaysSomethingNew`              |
| U-252 | The total changed because a device joined: written whatever the used delta is  | Boundary   | `TestASampleIsWrittenOnlyWhenItSaysSomethingNew`              |
| U-253 | The capacity source is unreachable: the node is published without `capacity`   | Negative   | `TestAFailingCapacitySourceStillLeavesTheNodePublished`       |
| U-254 | A node the exporter has never measured: `capacity` absent rather than zeros    | Boundary   | `TestANodeNobodySampledCarriesNoCapacity`                     |
| U-276 | A node the stream has delivered costs no control-plane request to read back    | Positive   | `TestAPushedNodeIsReadFromTheStreamRatherThanAskedFor`        |
| U-277 | A node the stream has not delivered is read from the control plane instead     | Boundary   | `TestANodeTheStreamHasNotDeliveredIsAskedFor`                 |
| U-278 | Each control-plane status maps to the phase this operator publishes            | Positive   | `TestThePhaseIsThisOperatorsReadingOfWhatTheControlPlaneSays` |
| U-279 | A status this operator has never heard of: `Failed` rather than a guess        | Negative   | `TestThePhaseIsThisOperatorsReadingOfWhatTheControlPlaneSays` |
| U-449 | Removal statuses read `Removing`, then `Removed`, never `Failed` (2026-10-02)  | Regression | `TestANodeBeingRemovedReadsAsRemovingAndThenRemoved`          |
| U-280 | A stored UUID the control plane has forgotten: the object goes back to Pending | Boundary   | `TestANodeTheControlPlaneHasForgottenGoesBackToProvisioning`  |
| U-281 | A reading that did move is written rather than held back by the threshold      | Positive   | `TestAPassThatFoundSomethingNewWritesIt`                      |

### Entity: Deletion (design §4.5)

File: `operator/internal/controllers/node/syncstatus_test.go`, and
`cluster_gone_teardown_test.go` beside it for U-533

| #        | Scenario                                                                                                                                  | Type       | Test                                                   |
|----------|-------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------|
| U-53     | A node that never got a UUID: the finalizer is removed with no operation raised                                                           | Boundary   | `TestANodeThatWasNeverProvisionedIsDeletedOutright`    |
| U-54     | An online node deleted: a `Remove` operation is raised and owned by the node                                                              | Positive   | `TestANodeWithDataOnItIsDrainedBeforeItGoes`           |
| U-55     | A second reconcile while the drain runs: no second operation is created                                                                   | Negative   | —                                                      |
| ~~U-56~~ | ~~`status.activeOpsRef` still set: the finalizer is held~~                                                                                | Negative   | Superseded by U-282                                    |
| U-57     | The raised operation failed: the finalizer is held rather than force-removed                                                              | Negative   | —                                                      |
| U-58     | A suspended node deleted: a `Remove` operation is still raised                                                                            | Positive   | —                                                      |
| ~~U-59~~ | ~~An offline node deleted: no operation is raised and the finalizer is removed~~                                                          | Boundary   | Superseded by U-282                                    |
| U-282    | A drain that has not reached a terminal phase holds the finalizer                                                                         | Regression | `TestANodeWithDataOnItIsDrainedBeforeItGoes`           |
| U-283    | The drain finished: the finalizer is released and the object goes                                                                         | Positive   | `TestANodeWithDataOnItIsDrainedBeforeItGoes`           |
| U-284    | A cordoned worker raises a `HostMaintenance` operation the node owns                                                                      | Positive   | `TestACordonedWorkerRaisesItsMaintenanceWindow`        |
| U-285    | A second pass finds the window it raised rather than raising another                                                                      | Negative   | `TestACordonedWorkerRaisesItsMaintenanceWindow`        |
| U-533    | A node deleted after its cluster is released with no removal raised and no control-plane call, since the forced cluster delete removed it | Positive   | `TestANodeWhoseClusterIsGoneIsReleasedWithoutARemoval` |

`U-282` is the regression row for
`2026-09-17-node-teardown-reads-an-unheld-lock-as-a-finished-drain`: the teardown
held the finalizer while `status.activeOpsRef` was set, and a drain raised one
line earlier has not taken that lock yet, so the first pass read "not started" as
"finished" and deleted the object while its backend node was still running.
`U-56` and `U-59` are struck because the lock is no longer the signal and a node
with a UUID always gets its drain, whatever the control plane reports about it.

### Entity: The Admission Guard (design §3.1, §3.2, §3.4)

File: `operator/internal/webhook/storagenode_validator_test.go`

| #     | Scenario                                                                                              | Type       | Test                                                                                                       |
|-------|-------------------------------------------------------------------------------------------------------|------------|------------------------------------------------------------------------------------------------------------|
| U-60  | A user changing `spec.workerNode`: denied with the migration hint                                     | Negative   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-61  | The operator's service account changing `spec.workerNode`: allowed                                    | Positive   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-62  | An update that does not touch `spec.workerNode`: allowed without inspection                           | Negative   | `TestAnUpdateTouchingNoGuardedFieldIsAdmitted`                                                             |
| U-418 | A user changing `spec.socketId` or `spec.nodeIndex`: denied, with the field named                     | Negative   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-419 | The operator changing either: allowed, because a relocation moves where a node sits                   | Positive   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-420 | `spec.nodeIndex` stated where it was absent: a change, not a zero equal to nothing                    | Boundary   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-421 | A restart moving a node's ports: the status records the ones it came back on                          | Positive   | `TestAPortThatMovedOnARestartIsRecorded`                                                                   |
| U-422 | A reading carrying no ports: the recorded ones stay, because zero is not a port                       | Negative   | `TestAReadingCarryingNoPortsLeavesTheOnesAlreadyRecorded`                                                  |
| U-423 | The first reading of a node not yet listening: what it carries is recorded, and no port is invented   | Boundary   | `TestTheFirstReadingRecordsWhateverItCarries`                                                              |
| U-424 | A user changing any member of `spec.config`: denied, with every member the update touched named       | Negative   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`, `TestTheRefusalNamesEveryConfigFieldTheUpdateTouched` |
| U-425 | The operator changing one: allowed, because the block is its record of the node                       | Positive   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-426 | A member added to the block later: guarded without being named anywhere                               | Boundary   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-427 | A user changing a label alone: admitted, because the guard is the spec's and not the object's         | Positive   | `TestAnUpdateTouchingNoGuardedFieldIsAdmitted`                                                             |
| U-428 | A cluster carrying the OpenShift block: the agent is told the distribution and the pool               | Positive   | `TestTheOpenShiftBlockReachesTheAgent`                                                                     |
| U-429 | A cluster carrying none: the agent is told it is not OpenShift, and no pool is named                  | Boundary   | `TestNoOpenShiftBlockIsNotOpenShift`                                                                       |
| U-63  | A create rather than an update: allowed, since there is no old value                                  | Boundary   | `TestTheOperatorMayCreateANodeSizedAgainstTheFleet`                                                        |
| U-64  | A service account in another namespace named like the operator's: denied                              | Negative   | —                                                                                                          |
| U-239 | A user changing `spec.config.pcieAllowList`: denied                                                   | Negative   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-240 | The operator merging `newSsdPcie` into `spec.config.pcieAllowList`: allowed                           | Positive   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-241 | A user changing `spec.config.sizing.vcpuCount`: denied                                                | Negative   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-242 | The operator re-sizing `spec.config.sizing`: allowed                                                  | Positive   | `TestTheOperatorOnlyFieldsAreRefusedToEveryoneElse`                                                        |
| U-243 | An update touching none of the guarded fields: admitted without inspection                            | Negative   | `TestAnUpdateTouchingNoGuardedFieldIsAdmitted`                                                             |
| U-255 | A `config.deviceNames` entry that is a path on an `NVMe` cluster: denied                              | Negative   | `TestDeviceNamesMustBeOfTheClusterSClass`                                                                  |
| U-256 | A `config.deviceNames` of PCI addresses on an `NVMe` cluster: admitted                                | Positive   | `TestDeviceNamesOfTheClusterSClassAreAdmitted`                                                             |
| U-257 | A `config.deviceNames` entry that is an address on a `LogicalBlock` cluster: denied                   | Negative   | `TestDeviceNamesMustBeOfTheClusterSClass`                                                                  |
| U-258 | A list holding an address and a path: denied whichever class the cluster is                           | Negative   | `TestDeviceNamesMustBeOfTheClusterSClass`                                                                  |
| U-259 | A bare device name: read as a path and classed as block, not as unknown                               | Boundary   | `TestDeviceNamesOfTheClusterSClassAreAdmitted`                                                             |
| U-260 | `config.pcieDenyList` set on a `LogicalBlock` cluster: denied                                         | Negative   | `TestThePCIFiltersAreRefusedOnALogicalBlockCluster`                                                        |
| U-261 | `config.pcieDenyList` set on an `NVMe` cluster: admitted                                              | Positive   | `TestThePCIFiltersAreRefusedOnALogicalBlockCluster`                                                        |
| U-286 | A cluster stating no device class is read as `NVMe`                                                   | Boundary   | `TestAClusterWithNoStatedClassIsNVMe`                                                                      |
| U-287 | A node naming no `StorageCluster`: refused at admission                                               | Negative   | `TestANodeNamingNoClusterIsRefused`                                                                        |
| U-305 | A user's node whose sizing differs from the fleet's: refused at create                                | Negative   | `TestAUserSNodeMustAgreeWithTheFleetSSizing`                                                               |
| U-306 | The operator's node sized against the fleet mid-roll: admitted                                        | Positive   | `TestTheOperatorMayCreateANodeSizedAgainstTheFleet`                                                        |
| U-471 | A `StorageNodeOps` keeps `status.removal` through a trip down to `v1alpha1` and back (PR #612 review) | Regression | `TestStorageNodeOpsKeepsTheRemovalRecordThroughV1Alpha1`                                                   |

### Operation: The Deletion Guard (design §7.4)

File: `operator/internal/webhook/storagenodeops_validator_test.go`

| #     | Scenario                                                                                    | Type       | Test                                                         |
|-------|---------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------|
| U-288 | A delete at a step the graph declares no abort edge from: refused                           | Negative   | `TestStorageNodeOpsDeleteIsRefusedWhereNoAbortEdgeExists`    |
| U-289 | The refusal names what the record still owes, rather than only refusing                     | Positive   | `TestTheRefusalAtPromotingSaysWhatTheRecordStillOwes`        |
| U-290 | A delete at a step with an abort edge: admitted                                             | Positive   | `TestStorageNodeOpsDeleteIsAllowedWhereTheAbortEdgeExists`   |
| U-291 | A delete of a terminal operation: admitted, since it is a record                            | Positive   | `TestStorageNodeOpsDeleteIsAllowedOnceTerminal`              |
| U-292 | A delete before the operation started: admitted                                             | Boundary   | `TestStorageNodeOpsDeleteIsAllowedBeforeTheOperationStarted` |
| U-293 | A delete with no object to read: admitted rather than failing closed on nothing             | Boundary   | `TestStorageNodeOpsDeleteIsAllowedWithNoObjectToRead`        |
| U-294 | A create is not this guard's business                                                       | Negative   | `TestStorageNodeOpsCreateIsNotThisGuardsBusiness`            |
| U-295 | The refusal table and the graph's own unabortable steps agree                               | Positive   | `TestTheNodeRefusalTableAndTheGraphAgree`                    |
| U-296 | Every undeletable step states what it is doing, so a refusal is actionable                  | Positive   | `TestEveryUndeletableNodeStepStatesWhatItIsDoing`            |
| U-678 | A Restart waiting at `Departing` or `Awaiting` can be deleted (2026-12-22-restart-cr-wedge) | Regression | `TestARestartOnlyWaitingOnTheControlPlaneCanBeDeleted`       |

### Entity: Conversion to and from `v1alpha1` (design §15.1)

Files: `operator/api/v1alpha1/storagenode_conversion_test.go`,
`storagenodeops_conversion_test.go`

| #     | Scenario                                                                        | Type       | Test                                                       |
|-------|---------------------------------------------------------------------------------|------------|------------------------------------------------------------|
| U-297 | `spec.clusterRef` is read from the controller owner the stored object carries   | Positive   | `TestStorageNodeReadsItsClusterFromTheControllerOwner`     |
| U-298 | An object with no controller owner converts with no cluster rather than failing | Boundary   | `TestStorageNodeWithNoControllerConvertsWithNoCluster`     |
| U-299 | The device summary is read in the order it was written, not the documented one  | Regression | `TestStorageNodeDeviceSummaryIsReadInTheOrderItWasWritten` |
| U-300 | An unparsable device summary produces no device block rather than zeros         | Boundary   | `TestStorageNodeUnparsableDeviceSummaryHasNoBlock`         |
| U-301 | A failure-domain label survives the trip down to the retired version            | Positive   | `TestStorageNodeFailureDomainLabelSurvivesTheTripDown`     |
| U-302 | A failure-domain index becomes its digits on the way up                         | Positive   | `TestStorageNodeFailureDomainIndexBecomesItsDigits`        |
| U-303 | The four per-node fields that reach nothing survive the round trip              | Boundary   | `TestStorageNodeDeadPerNodeFieldsSurviveTheRoundTrip`      |
| U-304 | The sizing block survives the trip down                                         | Positive   | `TestStorageNodeSizingSurvivesTheTripDown`                 |
| U-305 | `config.spdkImagePullPolicy` survives the trip down, which has no field for it  | Positive   | `TestStorageNodeSpdkPullPolicySurvivesTheTripDown`         |
| U-306 | `config.spdkProxyImagePullPolicy` survives it separately from its sibling       | Positive   | `TestStorageNodeSpdkProxyPullPolicySurvivesTheTripDown`    |
| U-696 | `status.restartCall` survives a trip down to `v1alpha1` and back                | Positive   | `TestStorageNodeOpsKeepsTheRestartCallThroughV1Alpha1`     |

### Workload: DaemonSet, Services, and RBAC (design §5.1)

Files: `operator/internal/controllers/node/rotation_test.go`,
`enrollment_test.go`, `operator/internal/utils/storage_node_workload_test.go`

The objects belong to the `StorageCluster` now, and the reconcile that writes them
is `StorageNodeWorkloadReconciler`. Rows that named the retired `StorageNodeSet`
name the cluster instead.

| #     | Scenario                                                                                                  | Type       | Test                                                             |
|-------|-----------------------------------------------------------------------------------------------------------|------------|------------------------------------------------------------------|
| U-65  | No DaemonSet present: one is created                                                                      | Positive   | `TestARotatedCertificateRollsTheStoragePods`                     |
| U-66  | A DaemonSet present: it is updated in place rather than recreated                                         | Positive   | `TestARotatedCertificateRollsTheStoragePods`                     |
| U-67  | TLS disabled: the pod template carries no serving-certificate mount                                       | Negative   | —                                                                |
| U-68  | TLS enabled: the pod template mounts the serving certificate                                              | Positive   | —                                                                |
| U-69  | The cert-manager provider: the Certificate is created alongside                                           | Positive   | —                                                                |
| U-70  | User-supplied container resources override the defaults                                                   | Positive   | `TestBuildStorageNodeDaemonSetUserResourcesOverrideDefaults`     |
| U-71  | The ServiceAccount carries an owner reference to its parent                                               | Positive   | —                                                                |
| U-72  | ClusterRoleBinding names include the namespace, so two namespaces do not collide                          | Positive   | `TestBuildStorageNodeSetClusterRoleBindingNameIncludesNamespace` |
| U-73  | Namespace-specific ClusterRoleBindings are created                                                        | Positive   | —                                                                |
| U-74  | The SPDK proxy Service is created                                                                         | Positive   | —                                                                |
| U-75  | Every workload object carries an owner reference to the `StorageCluster`                                  | Positive   | —                                                                |
| U-76  | Deleting the `StorageCluster` cascades to every workload object                                           | Positive   | —                                                                |
| U-264 | No image on the cluster: the image is taken from the singleton `ControlPlane`, read at the stored version | Regression | —                                                                |
| U-307 | Neither the cluster nor the `ControlPlane` states an image: the write is refused                          | Negative   | `TestAWorkloadWithNoImageAnywhereIsRefused`                      |
| U-308 | The config generator mounts `/dev` and `/sys`, which the init container reads                             | Positive   | `TestBuildStorageNodeDaemonSetConfigGeneratorMountsDevAndSys`    |
| U-309 | A conflict on the DaemonSet write is retried against a fresh read                                         | Regression | `TestTheDaemonSetWriteRetriesAConflict`                          |
| U-639 | Each container mounts exactly the host paths its code uses, and none mounts the host's `/mnt` (#191)      | Regression | `TestStorageNodeHostMountsAreTheOnesTheContainersUse`            |
| U-515 | A node agent that stops answering is restarted, with and without (mutual) TLS (2026-10-06)                | Regression | `TestTheStorageNodeAgentIsRestartedWhenItStopsAnswering`         |
| U-527 | A migration target is published into the API EndpointSlice before its node moves (2026-10-13)             | Regression | `TestAMigrationTargetIsPublishedBeforeTheNodeMoves`              |
| U-528 | A finished or queued migration, another action, or another cluster's migration publishes no target        | Negative   | `TestOnlyAnUnfinishedMigrationOfThisClusterPublishesATarget`     |
| U-529 | A new migration wakes its cluster's workload pass; any other action wakes nothing                         | Positive   | `TestAMigrationWakesItsClustersWorkloadPass`                     |
| U-530 | A migration queued behind the running one does not displace the running one's target (2026-10-22)         | Regression | `TestAQueuedMigrationDoesNotDisplaceTheRunningOnesTarget`        |
| U-531 | The migration holding the node's lock publishes its target before its phase moves to Running              | Positive   | `TestTheMigrationHoldingTheLockPublishesItsTarget`               |
| U-532 | Only a migration's creation, deletion, or phase change wakes the pass; a step's status write does not     | Negative   | `TestOnlyAMigrationsLifecycleWakesTheWorkloadPass`               |
| U-533 | A StorageNode on its way out does not keep its worker in the API EndpointSlice (2026-10-22)               | Regression | `TestADeletingNodesWorkerIsNotPublished`                         |

### Workload: Storage-Plane Labels (design §5.2)

File: `operator/internal/controllers/node/enrollment_test.go`

| #    | Scenario                                                                        | Type     | Test                                            |
|------|---------------------------------------------------------------------------------|----------|-------------------------------------------------|
| U-77 | Workers gain the cluster's storage-plane label                                  | Positive | `TestTheWorkloadEnrollsEveryWorkerItHasANodeOn` |
| U-78 | A node that has come online gets its per-slot storage-node-uuid label           | Positive | —                                               |
| U-79 | A node with no UUID yet contributes no slot label                               | Negative | —                                               |
| U-80 | The slot label key is stable across a UUID change, and only the value moves     | Positive | —                                               |
| U-81 | A worker hosting nodes of two clusters carries two non-colliding slot keys      | Positive | —                                               |
| U-82 | A stale slot label whose node is gone is removed                                | Positive | —                                               |
| U-83 | The node `List` fails: the reconcile aborts and deletes no label                | Negative | —                                               |
| U-84 | A worker with no storage node: its slot labels are removed, the others are kept | Boundary | —                                               |

### Workload: Per-Node Configuration (design §5.3)

File: `operator/internal/controllers/node/pernodeconfig_test.go`

| #     | Scenario                                                                                   | Type     | Test                                                   |
|-------|--------------------------------------------------------------------------------------------|----------|--------------------------------------------------------|
| U-85  | Cluster sizing values appear in a worker's env file                                        | Positive | —                                                      |
| U-86  | Cluster sizing is identical in every worker's entry                                        | Positive | —                                                      |
| U-87  | Every key the init container reads is present, including the empty ones                    | Boundary | —                                                      |
| U-88  | The cluster is missing its required sizing: the write is refused with a named error        | Negative | —                                                      |
| U-89  | Every worker gets an entry carrying the cluster sizing                                     | Positive | —                                                      |
| U-90  | Two nodes with different device filters get different entries                              | Positive | —                                                      |
| U-91  | A node with no `spec.config`: its entry carries the empty values, not missing keys         | Boundary | —                                                      |
| U-92  | A device list containing a shell metacharacter is quoted rather than interpolated          | Negative | —                                                      |
| U-262 | `VCPU_COUNT` and `MAX_HUGE_PAGES_SIZE` come from the node's own sizing                     | Positive | —                                                      |
| U-263 | Two nodes mid-roll: their entries differ in those two keys and agree on `MAX_SUBSYS_COUNT` | Boundary | —                                                      |
| U-415 | A node stating `reservedSystemCPU`: its entry carries `RESERVED_SYSTEM_CPUS`               | Positive | `TestTheReservedCPUsReachTheNodesOwnEntry`             |
| U-416 | A node stating none: no line is written, so the pod's fleet-wide value decides             | Boundary | `TestANodeWithNoReservedCPUsWritesNoLine`              |
| U-417 | The agent's container exports that one variable out of the entry it sources, and no other  | Positive | `TestTheMainContainerExportsTheNodesReservedCPUs`      |
| U-244 | A `deviceNames` entry that is a PCI address reaches the node as one                        | Positive | —                                                      |
| U-245 | A `deviceNames` entry that is a device path reaches the node as one                        | Positive | —                                                      |
| U-246 | A mixed `deviceNames` list: both forms reach the node, in the order given                  | Boundary | —                                                      |
| U-247 | `deviceNames` set alongside `pcieAllowList`: the explicit list wins (design §3.1)          | Boundary | —                                                      |
| U-93  | The ConfigMap is written before the DaemonSet on a fresh reconcile                         | Positive | —                                                      |
| U-94  | A node deleted: its entry is removed from the ConfigMap                                    | Positive | —                                                      |
| U-310 | A relocation clones the source worker's entry onto the target                              | Positive | `TestTheTargetInheritsTheSourcesEntryWithTheNewDrives` |
| U-311 | Cloning from a worker that has no entry is refused rather than writing an empty one        | Negative | `TestCloningFromAWorkerWithNoEntryIsRefused`           |
| U-312 | Cloning before the ConfigMap exists is not a failure: the ordinary pass writes it          | Boundary | `TestNothingToCloneFromIsNotAFailure`                  |
| U-313 | The source worker's own entry is left alone by the clone                                   | Negative | `TestTheTargetInheritsTheSourcesEntryWithTheNewDrives` |

### Workload: Endpoints and Certificate Rotation (design §5.4)

Files: `operator/internal/controllers/node/rotation_test.go`, `migrate_test.go`,
`operator/internal/utils/storage_node_workload_test.go`, `dnsdomain_test.go`

| #     | Scenario                                                                           | Type       | Test                                                       |
|-------|------------------------------------------------------------------------------------|------------|------------------------------------------------------------|
| U-95  | The per-pod address is built from the worker's hostname label and the namespace    | Positive   | `TestStorageNodeSetAPIAddress`                             |
| U-96  | The EndpointSlice check matches the address builder's output exactly               | Positive   | `TestPreparingWaitsForTheNameToResolveAndNotOnlyForThePod` |
| U-97  | A dotted worker hostname is truncated to a valid endpoint label                    | Boundary   | `TestBuildSpdkProxyEndpointSlice_DottedNodeNameTruncates`  |
| U-98  | Two workers whose first label segment collides: the build fails rather than merges | Negative   | `TestBuildSpdkProxyEndpointSlice_CollidingFirstLabelFails` |
| U-99  | SPDK proxy EndpointSlices are built from the running pods                          | Positive   | —                                                          |
| U-100 | Two pods sharing a first label segment: reported rather than silently merged       | Negative   | —                                                          |
| U-101 | The RPC port is read from the pod's environment, falling back to its name          | Boundary   | —                                                          |
| U-102 | The serving certificate's revision is stamped onto the pod template                | Positive   | `TestARotatedCertificateRollsTheStoragePods`               |
| U-103 | The certificate Secret rotates: the DaemonSet rolls                                | Positive   | `TestARotatedCertificateRollsTheStoragePods`               |
| U-104 | The TLS serving environment reaches the container                                  | Positive   | —                                                          |
| U-105 | A Secret that is not the storage-node-api certificate: the predicate ignores it    | Negative   | —                                                          |
| U-106 | The certificate Secret changes: every affected object in the namespace is enqueued | Positive   | —                                                          |
| U-107 | Certificates and Services are reconciled together for the cert-manager provider    | Positive   | —                                                          |
| U-314 | TLS disabled: nothing is stamped, so no pod is rolled by the absence               | Boundary   | `TestWithoutTLSNothingIsStampedOnTheTemplate`              |
| U-522 | The per-pod address carries no cluster DNS domain                                  | Regression | `TestTheStorageNodeAPIAddressCarriesNoClusterDomain`       |
| U-523 | The serving certificate names the service in both spellings                        | Positive   | `TestTheServingCertificateNamesBothSpellings`              |
| U-524 | Nothing detected: the cluster DNS domain is `cluster.local`                        | Boundary   | `TestTheClusterDNSDomainDefaultsToClusterLocal`            |
| U-525 | The cluster DNS domain is read from the resolver's search list                     | Positive   | `TestTheDomainIsReadFromTheResolverSearchList`             |
| U-526 | A resolver with no `svc` entry is reported rather than guessed                     | Negative   | `TestAResolverWithoutAClusterSearchPathIsReported`         |
| U-527 | A failed detection leaves the default domain in place                              | Boundary   | `TestDetectionFallsBackToTheDefaultDomain`                 |
| U-525 | A domain given with a trailing dot is stored without it                            | Boundary   | `TestATrailingDotIsDropped`                                |
| U-526 | A value that is not a DNS subdomain is refused and leaves the domain unchanged     | Negative   | `TestANonDomainIsRefused`                                  |

### Operation: Lifecycle and Lock (design §7.1, §11)

Files: `operator/internal/controllers/node/opslock_test.go`, `advance_test.go`,
`watches_test.go`, `remove_deadlock_test.go`, `stuck_wait_test.go`

| #     | Scenario                                                                                                                                                          | Type       | Test                                                               |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------------|
| U-108 | The lock is free: it is acquired and the phase becomes `Running`                                                                                                  | Positive   | `TestTakingTheLockIsWhatStartsTheOperation`                        |
| U-109 | Another operation holds the lock: this one stays `Pending` and requeues                                                                                           | Negative   | `TestAnOperationWaitsForTheOneHoldingTheNode`                      |
| U-110 | An operation acquiring the lock enters its graph's initial step with a deadline                                                                                   | Positive   | `TestTheFirstPassArmsTheStepAMachineIsBornIn`                      |
| U-111 | Success: the phase is `Succeeded` and the lock is cleared                                                                                                         | Positive   | `TestFinishingWritesTheOutcomeAndLetsTheNodeGo`                    |
| U-112 | Failure: the phase is `Failed` with a message, and the lock is cleared                                                                                            | Positive   | `TestAStepThatOutlivedItsDeadlineFailsTheOperation`                |
| U-113 | A release by a non-owner: the lock is left alone                                                                                                                  | Negative   | `TestALateReleaseDoesNotUnlockSomebodyElsesNode`                   |
| U-114 | Advancing persists the next step and its deadline before the side effect                                                                                          | Positive   | `TestAFinishedStepEntersTheNextWithItsOwnDeadline`                 |
| U-115 | An unknown action: the operation fails terminally with the reason in the message                                                                                  | Negative   | `TestAStepThatBelongsToNoActionEndsTheOperation`                   |
| U-116 | The target node does not exist: the operation fails with a not-found message                                                                                      | Negative   | `TestAnOperationAgainstAMissingNodeFails`                          |
| U-117 | A terminal operation re-reconciled: no side effect, and the lock is released again                                                                                | Negative   | `TestATerminalOperationStillReleasesALockItLeftBehind`             |
| U-118 | Two reconcilers acquiring one free lock: the loser gets 409 and requeues                                                                                          | Negative   | —                                                                  |
| U-119 | The operation is deleted while `Running`: the finalizer releases the lock                                                                                         | Positive   | `TestDeletingAnOperationUnlocksTheNodeFirst`                       |
| U-120 | Operations on two different nodes run without contending                                                                                                          | Positive   | —                                                                  |
| U-121 | The cluster is not active: the operation holds and emits `ClusterNotReady`                                                                                        | Negative   | —                                                                  |
| U-122 | The cluster is rebalancing: the operation holds rather than proceeding                                                                                            | Negative   | `TestAnOperationHoldsWhileItsClusterIsRebalancing`                 |
| U-123 | The cluster becomes active: the held operation resumes with no further input                                                                                      | Positive   | —                                                                  |
| U-124 | A node event wakes a queued operation before its requeue interval elapses                                                                                         | Positive   | `TestANodeEventWakesTheOperationsWaitingOnIt`                      |
| U-315 | The holder re-reading its own lock keeps it, since every pass goes through this                                                                                   | Boundary   | `TestTheHolderKeepsItsOwnLock`                                     |
| U-316 | The finalizer is taken on the pass before anything is locked                                                                                                      | Positive   | `TestAnOperationTakesItsFinalizerBeforeItTakesAnything`            |
| U-317 | A removal runs whatever the cluster says, because removal is how a cluster recovers                                                                               | Boundary   | `TestRemovalDoesNotWaitOnTheCluster`                               |
| U-318 | `Migrate` and `HostMaintenance`, the actions that move data, wait on the gate                                                                                     | Negative   | `TestTheActionsThatMoveDataWaitOnTheCluster`                       |
| U-319 | A removal proceeds against a rebalancing cluster rather than holding                                                                                              | Boundary   | `TestARemovalRunsAgainstARebalancingCluster`                       |
| U-320 | `status.observedGeneration` advances, which is how an observed abort is visible                                                                                   | Positive   | `TestTheObservedGenerationMovesWhenTheOperationIsLookedAt`         |
| U-321 | A cluster event wakes its own nodes and nobody else's                                                                                                             | Positive   | `TestAClusterEventWakesItsOwnNodes`                                |
| U-322 | A worker event wakes the nodes that run on it, which is how a cordon arrives                                                                                      | Positive   | `TestAWorkerEventWakesTheNodesOnIt`                                |
| U-430 | A held operation stays `Pending` without the node's lock (2026-09-28 shutdown deadlock)                                                                           | Regression | `TestAnOperationHoldsWhileItsClusterIsRebalancing`                 |
| U-431 | A `Shutdown` finishes in the cluster its own shutdown degraded (2026-09-28 deadlock)                                                                              | Regression | `TestAShutdownFinishesInTheClusterItsOwnShutdownDegraded`          |
| U-432 | A `Restart` is issued into a degraded cluster (2026-09-28 deadlock)                                                                                               | Regression | `TestARestartRunsAgainstADegradedCluster`                          |
| U-433 | A step's deadline expires while the cluster is not active (2026-09-28 deadlock)                                                                                   | Regression | `TestTheDeadlineIsReachableWhileTheClusterIsNotActive`             |
| U-434 | The four single-step actions run whatever the cluster says (2026-09-28 deadlock)                                                                                  | Regression | `TestTheSingleStepActionsDoNotWaitOnTheCluster`                    |
| U-439 | An operation whose lock already names it is admitted, not gated again (2026-09-28, review)                                                                        | Regression | `TestAnOperationHoldingItsLockIsAdmittedAlready`                   |
| U-440 | A missing `StorageCluster` object holds the operation at admission with the reason (2026-09-28, review)                                                           | Regression | `TestAnOperationHoldsWhenItsClusterObjectIsMissing`                |
| U-674 | An aborted operation still queued ends `Aborted` without taking the node (2026-12-22-restart-cr-wedge)                                                            | Regression | `TestAnAbortedOperationInTheQueueEndsWithoutTakingTheNode`         |
| U-682 | A queued abort read from a stale copy leaves an operation admitted meanwhile alone, and the next pass aborts it at its step (2026-12-22-restart-cr-wedge, review) | Regression | `TestAQueuedAbortReadFromAStaleCopyLeavesAnAdmittedOperationAlone` |

### Operation: The Single-Step Actions (design §7.3)

Files: `operator/internal/controllers/node/actions_test.go`, `stuck_wait_test.go`

| #         | Scenario                                                                                                                                                                                                    | Type       | Test                                                                                            |
|-----------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------------------------------------------------------|
| U-125     | `Suspend`: the call is issued, and the step completes when the node is suspended                                                                                                                            | Positive   | `TestACallIsIssuedWhenTheNodeIsNotThereYet`                                                     |
| U-126     | `Resume`: the step completes when the node is online                                                                                                                                                        | Positive   | `TestTheWaitIsOverWhenTheNodeReportsWhatTheActionWasFor`                                        |
| U-127     | `Shutdown`: the step completes when the node is offline                                                                                                                                                     | Positive   | `TestTheWaitIsOverWhenTheNodeReportsWhatTheActionWasFor`                                        |
| U-128     | `Restart`: `reattachVolume` and `force` are passed through when set                                                                                                                                         | Positive   | `TestOnlyTheFlagsTheOperationStatesAreSent`                                                     |
| U-129     | The node is already at the target state: the call is not issued at all                                                                                                                                      | Negative   | `TestACallIsSkippedWhenTheNodeIsAlreadyThere`                                                   |
| U-130     | The call returns 5xx: the step is retried and the phase does not advance                                                                                                                                    | Negative   | —                                                                                               |
| ~~U-131~~ | The call returns 4xx: the step is retried, and the body reaches the event                                                                                                                                   | Negative   | Replaced by U-636 and U-637: a 409 holds with the reason, any other 4xx ends the operation      |
| U-132     | The call is retried after a timeout: the endpoint is called at most once more                                                                                                                               | Negative   | —                                                                                               |
| U-133     | The node never reaches the target state: the step's deadline expires and fails                                                                                                                              | Boundary   | `TestAStepThatOutlivedItsDeadlineFailsTheOperation`                                             |
| U-134     | A late response after the deadline expired: ignored, no second commit                                                                                                                                       | Negative   | —                                                                                               |
| ~~U-323~~ | A restart has no state to skip on, so it is issued against an online node                                                                                                                                   | Boundary   | Replaced by U-435: an unforced restart of an online node is a silent no-op in the control plane |
| U-324     | An unstated flag is not sent, since not sending is not the same as sending false                                                                                                                            | Boundary   | `TestOnlyTheFlagsTheOperationStatesAreSent`                                                     |
| U-325     | An operation against a node with no backend UUID: terminal, not retried                                                                                                                                     | Negative   | `TestAnUnprovisionedNodeEndsTheOperation`                                                       |
| U-435     | An unforced restart of a node that is not offline is refused terminally, with the reason (2026-09-28)                                                                                                       | Regression | `TestARestartOfAnOnlineNodeIsRefusedUnlessForced`                                               |
| U-436     | A restart is not issued into a node already `in_restart` (2026-09-28)                                                                                                                                       | Regression | `TestARestartIsNotIssuedIntoANodeAlreadyRestarting`                                             |
| U-437     | A shutdown is not issued into a node already `in_shutdown` (2026-09-28)                                                                                                                                     | Regression | `TestAShutdownIsNotIssuedIntoANodeAlreadyShuttingDown`                                          |
| U-438     | A restart waits for the node to leave online before it waits for it to return (2026-09-28)                                                                                                                  | Regression | `TestARestartWaitsForTheNodeToLeaveBeforeItWaitsForItToReturn`                                  |
| U-636     | A 409 to the call of any action but a restart holds with `ActionDeferred` and the reason; a Shutdown also names `spec.force` (2026-12-07-shutdown-409-unexplained)                                          | Regression | `TestA409IsHeldWithItsReasonByEveryAction`, `TestAHeldShutdownPointsAtSpecForce`                |
| U-637     | Any other 4xx to any action's call ends it; a 5xx or no answer is retried (2026-12-07-shutdown-409-unexplained)                                                                                             | Regression | `TestARefusalEndsEveryActionAndNoAnswerIsRetried`                                               |
| U-638     | A step that outlives its deadline keeps the reason it was held on in the final status (2026-12-07-shutdown-409-unexplained)                                                                                 | Regression | `TestAStepThatOutlivedItsDeadlineKeepsWhatItWasHeldOn`                                          |
| U-673     | An abort at `Departing` or `Awaiting` ends the operation `Aborted` and releases its lock, with no call; a Restart or a Shutdown also warns with `ActionLeftRunning` (2026-12-22-restart-cr-wedge)           | Regression | `TestAnAbortAtAWaitingStepEndsTheOperation`                                                     |
| U-675     | A node offline after its restart with no answer since the call holds with `RestartNotLanded`, says what that may mean, promises no retry, and finishes if the node comes back (2026-12-22-restart-cr-wedge) | Regression | `TestARestartThatLeftTheNodeOfflineSaysSo`                                                      |
| U-676     | A restart that never came back fails at its deadline with what it read and what it leaves running, without the way out of the wait (2026-12-22-restart-cr-wedge)                                            | Regression | `TestARestartThatNeverCameBackFailsWithWhatItRead`                                              |
| U-677     | A node offline seconds into the wait, or `in_restart`, is a restart starting or running, and is waited on without a warning                                                                                 | Boundary   | `TestARestartStartingOrRunningIsWaitedOnQuietly`                                                |
| U-679     | An aborted `Restart` with `newSsdPcie` whose node is not back names the devices it leaves unlisted, in the record and the warning (2026-12-22-restart-cr-wedge, review)                                     | Regression | `TestAnAbortedRestartNamesTheDevicesItLeavesUnlisted`                                           |
| U-680     | An abort at `Awaiting` after the restart landed ends the operation `Succeeded` with the added devices listed (2026-12-22-restart-cr-wedge, review)                                                          | Regression | `TestAnAbortAfterTheRestartLandedFinishesIt`                                                    |
| U-681     | A deleted `Restart` lists its added devices when the node is back, and warns they are unlisted when it is not (2026-12-22-restart-cr-wedge, review)                                                         | Regression | `TestADeletedRestartSettlesItsDevices`                                                          |
| U-683     | A restart the control plane refused for good, answered after the operation's call, fails at either wait with the reason (2026-12-22-restart-cr-wedge, review)                                               | Regression | `TestARestartTheControlPlaneRefusedFailsWithTheReason`                                          |
| U-684     | A restart answered `not now` is asked for again once per new answer, not once per claim lease, and holds with `ActionDeferred` and the answer (2026-12-22-restart-cr-wedge, review)                         | Regression | `TestARestartIsAskedForAgainOncePerNewAnswer`                                                   |
| U-685     | A `not now` while a restart of the node is under way is not asked again into it                                                                                                                             | Boundary   | `TestANotNowWhileTheNodeRestartsIsLeftAlone`                                                    |
| U-687     | A `Restart` that finds its node `in_shutdown` holds with `ActionDeferred` rather than failing (2026-12-22-restart-cr-wedge, review)                                                                         | Regression | `TestARestartIntoANodeShuttingDownHolds`                                                        |
| U-688     | A Restart queued behind one the control plane refused does not read that refusal as its own, and holds the node through its own restart (2026-12-22-restart-cr-wedge, review)                               | Regression | `TestARestartQueuedBehindARefusedOneDoesNotInheritItsRefusal`                                   |
| U-689     | An answer recorded before the call, a refusal or a `not now`, however its time is spelled, is not acted on, nor is any answer to a call that recorded none (2026-12-22-restart-cr-wedge, review)            | Regression | `TestAnAnswerRecordedBeforeTheCallIsNotTheOperations`                                           |
| U-690     | `Departing` departs once the node has left `online`, and `Awaiting` reads the answer (2026-12-22-restart-cr-wedge, review)                                                                                  | Regression | `TestADepartingRestartLeavesTheAnswerToAwaiting`                                                |
| U-691     | A restart is asked for again one, two, then four minutes after the latest call, and after three such calls holds with `RestartNotLanded` (2026-12-22-restart-cr-wedge, review)                              | Regression | `TestARestartAskedForAgainBacksOffAndStops`                                                     |
| U-692     | A 409 to a restart call ends the operation with the reason, and a 503 holds with `ActionDeferred` and the reason (2026-12-22-restart-cr-wedge, review)                                                      | Regression | `TestARestartCallsAnswerIsReadAsTheControlPlaneMeansIt`                                         |
| U-693     | A restart asked for again reads its own call's 409 and 503 the same way; after a 503 or a 5xx the answer it was made on is new again, and the call counts (2026-12-22-restart-cr-wedge, review)             | Regression | `TestARestartAskedForAgainReadsTheCallsAnswer`                                                  |
| U-694     | A Restart ended at `Requesting` after it took the step's claim warns with `ActionLeftRunning`; one that took none, or holds on a 503, does not (2026-12-22-restart-cr-wedge, review)                        | Regression | `TestARestartEndedAtRequestingAfterItsCallSaysItMayRun`                                         |
| U-695     | A Restart back `online` on images other than it asked for fails with both; a name behind a registry prefix is the same, and none reported is not checked (2026-12-22-restart-cr-wedge, review)              | Regression | `TestARestartBackOnOtherImagesIsNotReportedAsDone`                                              |
| U-697     | An answer dated before the answer time the call read, as a control plane host with its clock behind writes it, is still the operation's (2026-12-22-restart-cr-wedge, review)                               | Regression | `TestAnAnswerDatedBeforeTheOneTheCallReadIsStillNew`                                            |
| U-698     | A restart call whose `status.restartCall` the API server did not store is not made, and is held as an unstored claim is (2026-12-22-restart-cr-wedge, review)                                               | Regression | `TestARestartCallWhoseRecordWasNotStoredIsNotMade`                                              |
| U-699     | A Restart with `newSsdPcie` whose node is back on other images fails without listing the devices (2026-12-22-restart-cr-wedge, review)                                                                      | Regression | `TestARestartBackOnOtherImagesListsNoDevices`                                                   |
| U-700     | A step held on a 409 or a restart's 503 fails at its deadline with the reason and any hint, without `it is asked again` (2026-12-22-restart-cr-wedge, review)                                               | Regression | `TestAStepHeldOnADeferralDropsWhatIsNextAtItsDeadline`                                          |
| U-701     | A forced Restart whose node was handed back `online` with a refusal newer than the call fails with the reason and lists no `newSsdPcie` (review of #1290)                                                   | Regression | `TestARefusedRestartOfAnOnlineNodeIsNotDone`                                                    |
| U-702     | A `not now` to a forced Restart whose node reads `online` asks for the restart again; a node `online` within a minute of that call is not landed, and one after is (review of #1290)                        | Regression | `TestANotNowToARestartOfAnOnlineNodeAsksForItAgain`                                             |
| U-703     | An abort at `Awaiting` of a forced Restart handed back `online` fails it on a refusal and aborts it on a `not now`, never `Succeeded` (review of #1290)                                                     | Regression | `TestAnAbortedRestartOfAnOnlineNodeThatWasAnsweredIsNotDone`                                    |
| U-704     | A delete at `Awaiting` of a forced Restart handed back `online` reports no success and warns with `ActionLeftRunning` (review of #1290)                                                                     | Regression | `TestADeletedRestartOfAnOnlineNodeThatWasAnsweredIsNotDone`                                     |
| U-705     | A Restart not forced whose node is `online` after a `not now` lands as before, and fails without listing `newSsdPcie` when it asked for them (review of #1290)                                              | Regression | `TestARestartBackFromAnotherRestartAfterANotNowLandsWithoutItsDevices`                          |
| U-712     | A Migrate onto a worker where a node of the cluster holds the moved node's slot is refused in `Preparing`, naming it (#1320)                                                                                | Regression | `TestATargetWhoseSlotIsFilledIsRefused`                                                         |
| U-713     | A node in phase `Removed` on the target fills no slot                                                                                                                                                       | Boundary   | `TestARemovedNodeDoesNotFillTheTarget`                                                          |
| U-714     | A node in another slot of the target does not refuse the Migrate                                                                                                                                            | Boundary   | `TestATargetHostingANodeInAnotherSlotIsNotRefused`                                              |
| U-719     | A node that is being deleted still fills its slot on the target                                                                                                                                             | Boundary   | `TestANodeBeingDeletedStillFillsItsSlot`                                                        |
| U-720     | A slot another running Migrate is moving a node into is refused, naming that operation                                                                                                                      | Negative   | `TestASlotAnotherRunningRelocationIsFillingIsRefused`                                           |
| U-725     | Of two Migrates preparing for one slot, the one that started first is not refused by the one that started after it (review of #1322)                                                                        | Regression | `TestARelocationIsNotRefusedByOneThatStartedAfterIt`                                            |
| U-726     | Of two Migrates preparing for one slot, the later one waits, names the first in a message of one sentence, and does not label the target (review of #1322)                                                  | Regression | `TestARelocationThatStartedAfterAnotherForItsSlotWaits`                                         |
| U-727     | Two Migrates for one slot that started in the same second are told apart by name: exactly one waits, and neither fails (review of #1322)                                                                    | Regression | `TestRelocationsThatStartedTogetherAreToldApartByName`                                          |
| U-728     | A Migrate past `Preparing` fills the slot whenever it started                                                                                                                                               | Boundary   | `TestARelocationPastPreparingFillsTheSlotWheneverItStarted`                                     |
| U-732     | A Migrate that holds its node and has no step yet is waited for by one that started after it (review of #1322)                                                                                              | Regression | `TestARelocationThatHoldsItsNodeAndHasNoStepYetIsWaitedFor`                                     |
| U-733     | A Migrate that has not started is not waited for                                                                                                                                                            | Boundary   | `TestARelocationThatHasNotStartedIsNotWaitedFor`                                                |
| U-734     | A waiting Migrate goes on when the first ends `Failed` or `Aborted` in `Preparing`                                                                                                                          | Positive   | `TestAWaitingRelocationGoesOnWhenTheFirstEndsWithoutTheSlot`                                    |
| U-735     | A waiting Migrate fails when the first reaches `Relocating`, naming it                                                                                                                                      | Negative   | `TestAWaitingRelocationFailsWhenTheFirstMovesItsNode`                                           |
| U-736     | The slot refusal says what an earlier pass of `Preparing` left on the target (review of #1322)                                                                                                              | Regression | `TestTheSlotRefusalSaysWhatAnEarlierPassLeftOnTheTarget`                                        |
| U-737     | A node in the slot that is being migrated away or removed refuses, and the refusal says what takes it off and to create the Migrate again                                                                   | Negative   | `TestTheSlotRefusalSaysTheNodeInTheSlotIsLeaving`                                               |
| U-738     | A node in the slot under a Restart refuses with no word of it leaving                                                                                                                                       | Boundary   | `TestANodeUnderAnOperationThatKeepsItOnTheWorkerIsNotSaidToLeave`                               |
| U-739     | A Migrate that had labeled its target on an earlier pass still waits, and the worker keeps the label while it does (review of #1322)                                                                        | Regression | `TestARelocationThatHadLabeledItsTargetStillWaits`                                              |
| U-740     | A wait for the slot does not move the deadline of `Preparing`                                                                                                                                               | Boundary   | `TestAWaitForTheSlotDoesNotMoveTheDeadline`                                                     |
| U-741     | A wait for the slot that outlived the deadline fails with the wait as its last message, the target labeled or not                                                                                           | Negative   | `TestAWaitForTheSlotThatOutlivedItsDeadlineFails`                                               |
| U-742     | A pass on a copy from before the start does not move `status.startedAt` or replace the message (review of #1322)                                                                                            | Regression | `TestAStalePassDoesNotMoveTheStart`                                                             |
| U-743     | Admission refuses a Migrate onto a worker where a node of the cluster holds the slot and is there to stay (review of #1322)                                                                                 | Regression | `TestAMigrationOntoAWorkerWhoseSlotIsTakenIsRefused` (webhook)                                  |
| U-744     | Admission admits it for a node in another slot, a removed node, another cluster's node, and the node's own worker                                                                                           | Boundary   | `TestAMigrationOntoAWorkerWhoseSlotIsFreeIsAdmitted` (webhook)                                  |
| U-745     | Admission admits a Migrate whose slot is held by a node being deleted, in `Removing`, or held by an operation (review of #1322)                                                                             | Regression | `TestAMigrationOntoASlotWhoseHolderMayLeaveIsAdmitted` (webhook)                                |
| U-746     | The pass that writes the start records one wait for the lock                                                                                                                                                | Positive   | `TestTakingTheLockRecordsOneWait`                                                               |
| U-747     | A pass on a copy from before the start records no second wait for the lock (review of #1322)                                                                                                                | Regression | `TestAStalePassRecordsNoSecondWait`                                                             |
| U-715     | A Migrate aborted in `Preparing` leaves a target the workload pass takes out of the storage plane, and not before the operation has ended (#1321)                                                           | Regression | `TestAnAbortInPreparingTakesTheTargetOutOfTheStoragePlane`                                      |
| U-716     | A Migrate that fails in `Preparing` leaves a target the workload pass takes out of the storage plane                                                                                                        | Negative   | `TestAFailureInPreparingTakesTheTargetOutOfTheStoragePlane`                                     |
| U-717     | A marked target that a node of the cluster names keeps the label and loses the mark                                                                                                                         | Boundary   | `TestATargetANodeOfTheClusterIsOnKeepsTheStoragePlane`                                          |
| U-718     | A marked target whose node is being deleted keeps the label                                                                                                                                                 | Boundary   | `TestATargetANodeBeingDeletedIsOnKeepsTheStoragePlane`                                          |
| U-721     | A queued Migrate aimed at the target keeps the label until it is gone                                                                                                                                       | Boundary   | `TestAQueuedRelocationAimedAtTheTargetKeepsTheLabelUntilItIsGone`                               |
| U-722     | A label no Migrate wrote is not removed                                                                                                                                                                     | Negative   | `TestALabelNoMigrateWroteIsLeftAlone`                                                           |
| U-723     | `Preparing` marks the label it writes on the worker, and marks nothing on a target already labeled                                                                                                          | Boundary   | `TestPreparingMarksTheTargetItLabels`                                                           |
| U-724     | A Migrate deleted in `Preparing` holds its target until its object is gone, and the label is removed then                                                                                                   | Negative   | `TestDeletingARelocationInPreparingTakesTheTargetOutOfTheStoragePlane`                          |
| U-729     | Of two Migrates aimed at one target, the label stays while one runs and is removed when the last has ended in `Preparing`                                                                                   | Boundary   | `TestTheLastOfTwoRelocationsToEndInPreparingReleasesTheTarget`                                  |
| U-730     | Two Migrates aimed at one target that end in `Preparing` inside each other's last pass leave no label (review of #1323)                                                                                     | Regression | `TestTwoRelocationsEndingInPreparingTogetherReleaseTheTarget`                                   |
| U-731     | A label write that fails leaves no mark on the worker (review of #1323)                                                                                                                                     | Regression | `TestALabelWriteThatFailsLeavesNoMark`                                                          |
| U-801     | A target past `Preparing` loses the mark and keeps the label                                                                                                                                                | Boundary   | `TestATargetPastItsPreparationIsNotReleased`                                                    |
| U-802     | Enrolling a worker for a node it hosts removes the mark                                                                                                                                                     | Boundary   | `TestEnrollingAWorkerForItsNodeTakesTheMarkOff`                                                 |
| U-803     | A worker marked for another cluster is left alone                                                                                                                                                           | Negative   | `TestAWorkerPreparedForAnotherClusterIsLeftAlone`                                               |
| U-804     | The release reads the operations from the API server, not from a cache that holds an ended one as running (review of #1323)                                                                                 | Regression | `TestTheReleaseAsksTheAPIServerAndNotTheCache`                                                  |
| U-805     | A Migrate whose node is gone wakes the workload pass of the clusters of its namespace (review of #1323)                                                                                                     | Regression | `TestAMigrationWhoseNodeIsGoneWakesTheClustersOfItsNamespace`                                   |
| U-806     | `Preparing` that is through leaves the mark on the target (second review of #1323)                                                                                                                          | Regression | `TestPreparingThatIsThroughKeepsTheMark`                                                        |
| U-807     | `Relocating` removes the mark before it makes its restart                                                                                                                                                   | Boundary   | `TestRelocatingTakesTheMarkOffBeforeItsRestart`                                                 |
| U-808     | `Preparing` is not through on a target the API server shows unlabeled while the cache shows it labeled (second review of #1323)                                                                             | Regression | `TestPreparingIsNotThroughOnATargetTheAPIServerHasUnlabeled`                                    |
| U-809     | `Relocating` makes no restart onto a target that lost its label, and labels it again with the mark                                                                                                          | Negative   | `TestRelocatingDoesNotRestartOntoATargetThatLostItsLabel`                                       |
| U-810     | A mark arriving in the cache wakes the pass of the cluster it names (second review of #1323)                                                                                                                | Regression | `TestAMarkArrivingInTheCacheWakesTheClustersPass`                                               |
| U-811     | The mark is removed from the worker as the API server has it, not as the cache does (second review of #1323)                                                                                                | Regression | `TestTheMarkIsTakenOffTheWorkerAsTheAPIServerHasIt`                                             |
| U-812     | A target that carried another cluster's label is not marked (second review of #1323)                                                                                                                        | Regression | `TestATargetLabeledForAnotherClusterIsNotMarked`                                                |
| U-813     | A Migrate of another cluster's node aimed at a worker of the same name does not hold the label (second review of #1323)                                                                                     | Regression | `TestAnotherClustersRelocationDoesNotHoldTheLabel`                                              |
| U-814     | An unfinished Migrate whose node is gone holds the label                                                                                                                                                    | Boundary   | `TestARelocationWhoseNodeIsGoneHoldsTheLabelUntilItHasEnded`                                    |
| U-815     | A workload pass that builds nothing still releases a prepared worker (second review of #1323)                                                                                                               | Regression | `TestAWorkloadPassThatBuildsNothingStillReleasesAPreparedWorker`                                |
| U-816     | A target labeled again in `Relocating` is released when the Migrate ends before its restart                                                                                                                 | Regression | `TestATargetLabeledAgainInRelocatingIsReleasedWhenTheMigrateEndsThere`                          |
| U-817     | A node already online on the target takes the mark off the worker                                                                                                                                           | Regression | `TestANodeAlreadyOnlineOnTheTargetTakesTheMarkOff`                                              |
| U-818     | A worker changing without a new mark wakes no workload pass                                                                                                                                                 | Boundary   | `TestAWorkerChangingWithoutANewMarkWakesNoPass`                                                 |
| U-819     | A mark only the cache still shows releases nothing                                                                                                                                                          | Negative   | `TestAMarkOnlyTheCacheStillShowsReleasesNothing`                                                |
| U-820     | A label arriving on a worker that is already marked wakes the pass of the cluster                                                                                                                           | Regression | `TestALabelArrivingOnAMarkedWorkerWakesTheClustersPass`                                         |
| U-821     | A migrated node's `storage.simplyblock.io/worker` label names the worker it moved to (#1337)                                                                                                                | Regression | `TestTheWorkerLabelFollowsAMigratedNode`                                                        |
| U-822     | A target worker whose name is too long for a label value is written cut and with a digest, and the re-point lands                                                                                           | Boundary   | `TestAWorkerNameTooLongForALabelIsShortenedNotDropped`                                          |
| U-772     | The devices of a migrated node are labeled with the worker it moved to, in the node label's spelling                                                                                                        | Regression | `TestTheDevicesOfAMigratedNodeNameItsNewWorker`                                                 |
| U-900     | A new object is not matched to the removed backend node of its worker (#1326)                                                                                                                               | Regression | `TestANewObjectIsNotGivenTheRemovedNodeOfItsWorker`                                             |
| U-901     | A removed backend node on a lower port does not shift the running node out of its slot                                                                                                                      | Boundary   | `TestARemovedNodeTakesNoPlaceInThePortOrder`                                                    |
| U-902     | A removed node holds no claim on its worker, so its replacement posts its add                                                                                                                               | Regression | `TestARemovedNodeClaimsNoWorker`                                                                |
| U-903     | A removed node holds no device claim on its worker                                                                                                                                                          | Regression | `TestARemovedNodeClaimsNoDevice`                                                                |
| U-904     | A removed node whose record is then deleted stays `Removed`, keeps its UUID, and has no device stream                                                                                                       | Boundary   | `TestARemovedNodeTheControlPlaneHasForgottenStaysRemoved`                                       |
| U-905     | A removed node does not decide the failure domain its worker is ranked under                                                                                                                                | Regression | `TestARemovedNodeDoesNotDecideItsWorkersFailureDomain`                                          |
| U-906     | A replacement beside a running node of its worker takes a node-add slot before its add is posted (review of #1327)                                                                                          | Regression | `TestAReplacementBesideARunningNodeTakesASlot`                                                  |
| U-907     | A replacement beside a running node waits while another worker holds the cluster's one slot (review of #1327)                                                                                               | Regression | `TestAReplacementBesideARunningNodeWaitsForTheCap`                                              |
| U-908     | A node whose own add gave up raises `NodeAddGaveUp` beside a running node of its worker                                                                                                                     | Negative   | `TestANodeWhoseOwnAddGaveUpStillSaysSoBesideARunningNode`                                       |
| U-909     | With a node add in flight, a socket beside a finished one asks for no second add, and takes a slot once that add is over                                                                                    | Boundary   | `TestASocketWhoseWorkersAddIsStillRunningAsksForNoSecondAdd`                                    |
| U-910     | A socket its worker's add left out raises `NodeAddGaveUp` as a Warning and goes back to `AwaitingSlot` (review of #1327)                                                                                    | Regression | `TestASocketItsWorkersAddLeftOutWarnsAndQueuesForItsOwn`                                        |
| U-911     | A socket waits in `Resolving` while another node of its worker holds the slot, saying nothing, and its deadline moves while that node's step has time                                                       | Boundary   | `TestASocketWaitsWhileItsWorkersAddHoldsTheSlot`                                                |
| U-912     | A worker's configuration entry is written by its live node in either listing order, and by its removed node when it is alone                                                                                | Boundary   | `TestTheWorkersEntryIsWrittenByItsLiveNode`                                                     |
| U-913     | Fence remediation follows the node that replaced a removed one on the worker (review of #1327)                                                                                                              | Regression | `TestRemediationFollowsTheNodeThatReplacedARemovedOne`                                          |
| U-914     | A removed node beside its replacement does not stop arbitration, and no host NQNs are reported for it (review of #1327)                                                                                     | Regression | `TestARemovedNodeBesideItsReplacementIsNotArbitrated`                                           |
| U-915     | A replacement is not matched to the node of its worker's other slot, and is matched to the node of its own add, for either slot and either port order (second review of #1327)                              | Regression | `TestAReplacementIsNotGivenTheNodeOfTheWorkersOtherSlot`                                        |
| U-916     | The wait in `Resolving` ends when the slot's holder has run out its step, or is stuck `in_creation` with no add in flight (second review of #1327)                                                          | Regression | `TestTheWaitForTheHolderOfTheSlotEnds`                                                          |
| U-917     | A node held by an add in flight, one whose slot is filled, and one that failed do not keep the free slot from the next worker (reviews of #1327)                                                            | Regression | `TestANodeThatTakesNoSlotDoesNotKeepTheFreeOne`                                                 |
| U-918     | The fence taint and condition leave the worker of a removed node, unless a node of another arbitrated cluster runs there (reviews of #1327)                                                                 | Regression | `TestTheWorkerOfARemovedNodeIsNotLeftFenced`                                                    |
| U-930     | The node of a higher slot is matched when the lower slot's node was removed and has no replacement (third review of #1327)                                                                                  | Regression | `TestTheHigherSlotIsMatchedWhenTheLowerOneStaysEmpty`                                           |
| U-931     | An object for a slot whose node still runs under another object asks for no add until that node is removed (third review of #1327)                                                                          | Regression | `TestASlotWhoseNodeStillRunsIsNotAddedAgain`                                                    |
| U-932     | The hold for an add in flight moves the deadline of `AwaitingSlot`, and does not write it on every pass (third review of #1327)                                                                             | Regression | `TestTheHoldForAnAddInFlightDoesNotUseUpTheDeadline`                                            |
| U-933     | A node that holds a node-add slot and whose slot was filled by another object's node waits while its own add runs, and then fails and frees the slot (reviews of #1327)                                     | Regression | `TestANodeWhoseSlotWasFilledFailsWhenItsAddIsOver`                                              |
| U-934     | The node of a higher slot beside an empty lower one is matched on every step, and after an add of its own (fifth review of #1327)                                                                           | Regression | `TestTheMatchIsTheSameOnEveryStep`                                                              |
| U-935     | A filled slot is seen while the worker is away (seventh review of #1327)                                                                                                                                    | Regression | `TestAFilledSlotIsSeenWhileTheWorkerIsAway`                                                     |
| U-936     | A node is not given the node of another slot when its own slot is filled or the lower slot's node is not listed (sixth review of #1327)                                                                     | Regression | `TestANodeOfAnotherSlotIsNotTaken`                                                              |
| U-937     | A node whose slot is filled and that holds no node-add slot goes from `Resolving` back to `AwaitingSlot` (reviews of #1327)                                                                                 | Regression | `TestAFilledNodeWithoutASlotGoesBackToTheQueue`                                                 |
| U-938     | The task of an earlier add is forgotten on entering `Posting` (seventh review of #1327)                                                                                                                     | Regression | `TestTheTaskOfAnEarlierAddIsForgottenAtPosting`                                                 |
| U-939     | A failed node whose slot is empty again is `Provisioning` before it takes a node-add slot (eighth review of #1327)                                                                                          | Regression | `TestAFailedNodeRecoversBeforeItTakesASlot`                                                     |
| U-940     | `Failed` is written before the node-add slot is given back, and a release that did not happen is made up for (eighth review of #1327)                                                                       | Regression | `TestANodeIsFailedBeforeItsSlotIsFree`                                                          |
| U-941     | A step change does not overwrite a `Failed` written after the pass began (eighth review of #1327)                                                                                                           | Regression | `TestAStepChangeDoesNotOverwriteFailed`                                                         |
| U-763     | Only a `Removed` node holds no worker; a node being removed or deleted still holds it                                                                                                                       | Positive   | `TestOnlyARemovedNodeHoldsNoWorker`                                                             |
| U-764     | No reader compares a node with removed itself: every one asks `HoldsWorker`                                                                                                                                 | Regression | `TestTheRemovedPhaseIsComparedOnlyWhereListed`                                                  |

### Operation: Volume Classification (design §8.1)

File: `operator/internal/controllers/node/classify_test.go`

| #     | Scenario                                                                                   | Type     | Test                                                 |
|-------|--------------------------------------------------------------------------------------------|----------|------------------------------------------------------|
| U-135 | A volume matching a `PersistentVolume`: classified as PV-managed                           | Positive | `TestAVolumeKubernetesAccountsForIsMovable`          |
| U-136 | A volume whose claim carries the pin annotation: classified as pinned                      | Negative | `TestAPinnedVolumeBlocksRatherThanMoving`            |
| U-137 | A volume matching no `PersistentVolume`: classified as unmanaged                           | Negative | `TestAVolumeNothingAccountsForBlocks`                |
| U-138 | A volume matching the system filter: excluded from every bucket                            | Negative | `TestABenchmarkVolumeIsTheDrainsToDelete`            |
| U-139 | A node with no volumes: no drain work is produced and no error is returned                 | Boundary | `TestADrainIsDoneWhenTheNodeHoldsNothingMovable`     |
| U-140 | A node holding only system volumes: nothing is migrated                                    | Boundary | `TestABenchmarkVolumeIsTheDrainsToDelete`            |
| U-141 | The default system filter matches the rebalancer's benchmark volume names                  | Positive | `TestTheDefaultFilterMatchesTheBenchmarkVolumesOnly` |
| U-142 | A custom `systemVolumeFilterRegex` replaces the default                                    | Positive | `TestAStatedFilterReplacesTheDefault`                |
| U-143 | A malformed `systemVolumeFilterRegex`: the operation fails with the parse error            | Negative | `TestAPatternThatDoesNotCompileEndsTheOperation`     |
| U-144 | A volume that is both pinned and unmanaged: both blockers are reported                     | Boundary | —                                                    |
| U-145 | A claim in another namespace with the same name: not read as this one's pin                | Negative | —                                                    |
| U-146 | An empty `systemVolumeFilterRegex`: falls back to the default rather than matching nothing | Boundary | —                                                    |
| U-326 | A claim that cannot be read: counted where it blocks, and the census says so               | Negative | `TestAClaimThatCannotBeReadMakesTheCensusIncomplete` |
| U-327 | A volume whose delete the backend has accepted is not counted                              | Boundary | `TestAVolumeAlreadyBeingDeletedIsNotCounted`         |
| U-328 | A peer's volumes in the same pools are not this node's to move                             | Negative | `TestAPeersVolumesAreNotThisNodesToMove`             |
| U-329 | A `PersistentVolume` of another driver accounts for nothing                                | Negative | `TestAnotherDriversVolumeAccountsForNothing`         |
| U-330 | A `PersistentVolume` with no claim cannot be pinned, so it is movable                      | Boundary | `TestAnUnclaimedVolumeIsMovable`                     |
| U-331 | A volume handle naming no volume indexes nothing                                           | Boundary | `TestAnEmptyVolumeHandleIndexesNothing`              |

### Operation: The Remove Graph (design §8.2, §8.3)

Files: `operator/internal/controllers/node/drain_test.go`, `peertargets_test.go`,
`advance_test.go`, `remove_gone_test.go`

| #     | Scenario                                                                                                                                                                                                                         | Type       | Test                                                                                                                                                    |
|-------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-147 | Validation clear: the step advances to `ShuttingDown`                                                                                                                                                                            | Positive   | `TestValidationWritesTheTotalTheDrainIsMeasuredAgainst`, `TestARemovalRunsAgainstARebalancingCluster`                                                   |
| U-148 | Pinned volumes present: the operation fails at once, naming every pinned volume, and nothing is sent to the node (2026-10-07-removal-with-pinned-volumes)                                                                        | Regression | `TestPinnedVolumesFailTheRemovalBeforeItTouchesTheNode`                                                                                                 |
| U-149 | Unmanaged volumes present: the step holds and no `prepare-removal` is sent                                                                                                                                                       | Negative   | `TestAnUnmanagedVolumeStopsTheDrain`                                                                                                                    |
| U-150 | The pin is removed and the failed operation deleted: the next removal advances                                                                                                                                                   | Positive   | —                                                                                                                                                       |
| U-151 | The node is already offline, `in_shutdown`, or admitted: no shutdown is sent                                                                                                                                                     | Negative   | `TestShuttingDownSendsNothingToANodeAlreadyOnItsWay`                                                                                                    |
| U-152 | Migration targets are spread evenly across the online peers                                                                                                                                                                      | Positive   | `TestTheVolumesAreSpreadOverEveryOnlinePeer`                                                                                                            |
| U-153 | No online peer: the step holds and emits `NoMigrationTarget`                                                                                                                                                                     | Negative   | `TestADrainWithNowhereToMoveToHolds`                                                                                                                    |
| U-154 | Offline peers are excluded from target selection                                                                                                                                                                                 | Negative   | `TestAnOfflinePeerIsNotATarget`                                                                                                                         |
| U-155 | Exactly one online peer: every volume goes to it                                                                                                                                                                                 | Boundary   | —                                                                                                                                                       |
| U-156 | Every migration completed: the step advances to `Verifying`                                                                                                                                                                      | Positive   | `TestADrainIsDoneWhenTheNodeHoldsNothingMovable`                                                                                                        |
| U-157 | Verification finds non-system volumes: the step holds and retries                                                                                                                                                                | Negative   | `TestVerificationHoldsWhileAUsersVolumeIsStillThere`                                                                                                    |
| U-158 | Verification finds only system volumes: they are deleted, then the step advances                                                                                                                                                 | Positive   | `TestVerificationDeletesTheBenchmarkVolumesAndRereads`                                                                                                  |
| U-159 | A system-volume delete returns 404: treated as success                                                                                                                                                                           | Boundary   | —                                                                                                                                                       |
| U-160 | A system-volume delete is rejected: the operation fails                                                                                                                                                                          | Negative   | `TestABenchmarkVolumeThatCannotBeDeletedEndsTheDrain`                                                                                                   |
| U-161 | The node delete returns 200, 204, or 404: the operation succeeds                                                                                                                                                                 | Boundary   | `TestAnAcceptedRemovalFinishesTheDrain`                                                                                                                 |
| U-162 | The node delete returns 5xx or times out: retried, and the operation does not fail                                                                                                                                               | Negative   | `TestARemovalWithNoAnswerIsRetriedRatherThanFailed`                                                                                                     |
| U-163 | The node delete is rejected: the operation fails                                                                                                                                                                                 | Negative   | `TestARefusedRemovalEndsTheDrain`                                                                                                                       |
| U-450 | The node delete times out or returns 5xx: the step is retried, never failed (2026-10-02)                                                                                                                                         | Regression | `TestARemovalWithNoAnswerIsRetriedRatherThanFailed`                                                                                                     |
| U-451 | A retry finds the node `in_removal` or later: done, with no second delete (2026-10-02)                                                                                                                                           | Regression | `TestARemovalAlreadyUnderwayFinishesTheDrain`                                                                                                           |
| U-452 | A retry finds the node still shutting down: waits, with no second delete (2026-10-02)                                                                                                                                            | Regression | `TestARemovalStillShuttingTheNodeDownWaits`                                                                                                             |
| U-453 | `AwaitingRemoval` waits while the node reports a removal status, and finishes on `removed` (2026-10-02)                                                                                                                          | Regression | `TestAwaitingRemovalWaitsWhileTheControlPlaneRemovesTheNode`, `TestAwaitingRemovalFinishesWhenTheNodeIsRemoved`                                         |
| U-454 | `removed_failed` during `AwaitingRemoval` fails the operation (2026-10-02)                                                                                                                                                       | Regression | `TestAwaitingRemovalFailsWhenTheControlPlaneGivesUp`                                                                                                    |
| U-455 | A failure at `Removing` or `AwaitingRemoval` issues no resume, and neither step is abortable (2026-10-02)                                                                                                                        | Regression | `TestAFailureOnceTheRemovalWasAskedForResumesNothing`, `TestNothingUnwindsOnceTheRemovalHasBeenAskedFor`, `TestNoStepPastThePointOfNoReturnIsAbortable` |
| U-456 | A change of the node status or of a device status during `AwaitingRemoval` moves the deadline a whole budget out (2026-10-02)                                                                                                    | Regression | `TestANodeStatusChangeMovesTheRemovalDeadlineOut`, `TestADeviceStatusChangeMovesTheRemovalDeadlineOut`                                                  |
| U-457 | A pass that finds nothing changed keeps the deadline, so a stalled removal still fails                                                                                                                                           | Negative   | `TestARemovalThatDidNotMoveKeepsItsDeadline`                                                                                                            |
| U-458 | `ShuttingDown` sends the node shutdown to an online or suspended node, and no `prepare-removal` (2026-10-02)                                                                                                                     | Regression | `TestShuttingDownShutsARunningNodeDown`                                                                                                                 |
| U-459 | A refused shutdown fails the operation; one with no answer is retried                                                                                                                                                            | Negative   | `TestARefusedShutdownEndsTheDrain`, `TestAShutdownWithNoAnswerIsRetried`                                                                                |
| U-460 | `MigratingDevices` finishes when the control plane reports the rebuild done, and fails when it gave up (2026-10-02)                                                                                                              | Regression | `TestMigratingDevicesFinishesWhenTheRebuildIsDone`, `TestMigratingDevicesFailsWhenTheRebuildGivesUp`                                                    |
| U-461 | `MigratingDevices` re-sends `prepare-removal` while the rebuild runs, and nothing while the node is on its way down (2026-10-02)                                                                                                 | Regression | `TestMigratingDevicesWaitsAndKeepsTheRebuildRunning`, `TestMigratingDevicesSendsNothingWhileTheNodeShutsDown`                                           |
| U-462 | `Verifying` holds while `verify-drained` still sees a volume or a snapshot, naming it (2026-10-02)                                                                                                                               | Regression | `TestVerifyingHoldsWhileTheControlPlaneSeesSomethingLeft`                                                                                               |
| U-463 | `MigratingDevices` reports the node status and how many devices are migrated (2026-10-02)                                                                                                                                        | Regression | `TestMigratingDevicesSaysHowFarTheRebuildHasGot`                                                                                                        |
| U-464 | A node `pending_removal` whose prepare the control plane reports failed gets `prepare-removal` again, counted (2026-10-02)                                                                                                       | Regression | `TestAFailedPrepareIsSentAgain`                                                                                                                         |
| U-465 | A node `pending_removal` with nothing moving for 15 minutes gets `prepare-removal` again (2026-10-02)                                                                                                                            | Regression | `TestAStalledPrepareIsSentAgain`                                                                                                                        |
| U-466 | No retry while the first shutdown may still run, nor within a minute of the last retry                                                                                                                                           | Negative   | `TestAPrepareIsNotSentAgainTooSoon`                                                                                                                     |
| U-467 | After three attempts the operation fails with the control plane's message (2026-10-02)                                                                                                                                           | Regression | `TestAPrepareThatKeepsFailingEndsTheDrain`                                                                                                              |
| U-468 | A node in a preparation status (`pending_removal` to `migrating_lvols`) at `Removing` is sent the DELETE (PR #612 review)                                                                                                        | Regression | `TestAPreparedNodeIsStillDeleted`                                                                                                                       |
| U-469 | A late abort is refused with `AbortRefused`, and the step keeps running across passes with the abort still set (PR #612 review)                                                                                                  | Regression | `TestAnAbortThatArrivedTooLateIsRefusedAndTheOperationRunsOn`                                                                                           |
| U-470 | A step past its deadline fails while a refused abort stays set (PR #612 review)                                                                                                                                                  | Regression | `TestARefusedAbortStillLetsTheDeadlineFail`                                                                                                             |
| U-472 | A pass that records progress writes the extended deadline in the same patch, so a lost write loses both or neither (PR #612 review)                                                                                              | Regression | `TestProgressAndItsDeadlineAreWrittenTogether`                                                                                                          |
| U-479 | A waiting pass keeps the claim its call took, so a second pass within the lease sends nothing                                                                                                                                    | Regression | `TestAWaitingPassKeepsTheClaimItsCallTook`                                                                                                              |
| U-504 | A maintenance window on a node leaving the cluster guards the worker and sends the node no shutdown and no restart (2026-10-05-maintenance-touches-removal)                                                                      | Regression | `TestAMaintenanceWindowSendsNothingToANodeLeavingTheCluster`                                                                                            |
| U-493 | A DELETE refused without a reason while the cluster is rebalancing or not active holds with `RemovalDeferred` (2026-10-05-removal-refusal-read-as-final)                                                                         | Regression | `TestADeleteRefusedWhileTheClusterIsBusyWaits`                                                                                                          |
| U-494 | A DELETE refused without a reason on a settled cluster fails the operation                                                                                                                                                       | Negative   | `TestABareDeleteRefusalOnASettledClusterIsFinal`                                                                                                        |
| U-495 | A DELETE refused for a reason that passes by itself (an active task, a peer down) holds, naming the reason                                                                                                                       | Regression | `TestADeleteRefusedForAReasonThatPassesWaits`                                                                                                           |
| U-496 | A refusal for a reason that does not pass is final, even while the cluster is busy                                                                                                                                               | Negative   | `TestARefusalForAReasonThatDoesNotPassIsFinal`                                                                                                          |
| U-497 | `prepare-removal` refused while the cluster is still rebalancing holds rather than leaving the node offline                                                                                                                      | Regression | `TestAnAdmissionRefusedForAReasonThatPassesWaits`                                                                                                       |
| U-498 | A 409 to the removal's graceful shutdown holds with `RemovalDeferred`, naming the reason (2026-10-05-shutdown-precondition-read-as-final)                                                                                        | Regression | `TestAShutdownTheControlPlaneCannotRunYetWaits`                                                                                                         |
| U-499 | A system-volume delete that timed out or met a 5xx is retried rather than failing the drain (2026-10-05-system-volume-delete-timeout-read-as-refusal)                                                                            | Regression | `TestASystemVolumeDeleteWithNoAnswerIsRetried`                                                                                                          |
| U-500 | The drained node's tertiary is never a target, though a volume created by replication does not list it (2026-10-05-drain-target-is-tertiary)                                                                                     | Regression | `TestTheDrainedNodesTertiaryIsNeverATarget`                                                                                                             |
| U-501 | A peer whose secondary or tertiary is the drained node is chosen only after every other eligible peer (2026-10-05-drain-target-replicates-onto-drainee)                                                                          | Regression | `TestPeersThatReplicateOntoTheDrainedNodeComeLast`                                                                                                      |
| U-502 | A peer that replicates onto the drained node is still a target when it is the only one left                                                                                                                                      | Boundary   | `TestAPeerReplicatingOntoTheDrainedNodeIsUsedWhenNoOtherIsLeft`                                                                                         |
| U-503 | The node stream carries each node's secondary and tertiary into target selection (2026-10-05-drain-target-is-tertiary)                                                                                                           | Regression | `TestTheNodeStreamCarriesEachNodesReplicaPartners`                                                                                                      |
| U-513 | The node stream decodes each node's `secondary_node_id` and `tertiary_node_id` from the wire, a null tertiary as none (2026-10-05-drain-target-is-tertiary)                                                                      | Regression | `TestNodeSubscriptionCarriesEachNodesReplicaPartners`                                                                                                   |
| U-505 | A removal that would leave a failure domain short of hosts holds `Validating` with `RemovalNotAdmitted` (2026-10-05-removal-admission-after-shutdown)                                                                            | Regression | `TestValidationHoldsOnAFailureDomainTheRemovalWouldBreak`                                                                                               |
| U-506 | A worker that keeps another storage node of the cluster stays in its failure domain                                                                                                                                              | Boundary   | `TestASiblingOnTheSameWorkerKeepsTheHostInItsDomain`                                                                                                    |
| U-507 | The control plane's admission refusal holds `Validating`, naming the reason                                                                                                                                                      | Regression | `TestValidationHoldsOnTheControlPlanesRefusal`                                                                                                          |
| U-508 | A control plane without the admission check is not a hold                                                                                                                                                                        | Boundary   | `TestAControlPlaneWithoutTheAdmissionCheckIsNoHold`                                                                                                     |
| U-539 | A control plane without the admission check raises `RemovalAdmissionUnchecked` before the shutdown, naming replica relocation and the node left offline; an answered check raises none (2026-11-26-removal-admission-not-served) | Regression | `TestAnUncheckedRemovalIsAnnouncedBeforeTheShutdown`                                                                                                    |
| U-514 | An admission refusal with no reason still holds `Validating`, with a fallback message (2026-10-06-admission-refusal-without-reason)                                                                                              | Regression | `TestARefusalWithNoReasonStillHoldsValidation`                                                                                                          |
| U-512 | A DELETE refused without a reason on a cluster degraded only by this removal is final (2026-10-06-bare-refusal-held-on-own-degradation)                                                                                          | Regression | `TestABareDeleteRefusalOnAClusterDegradedOnlyByThisRemovalIsFinal`                                                                                      |
| U-473 | `MigratingDevices` sends `prepare-removal` once the node is offline (2026-10-02)                                                                                                                                                 | Positive   | `TestMigratingDevicesPreparesTheRemovalOfAnOfflineNode`                                                                                                 |
| U-474 | A refused admission fails the operation and says the node is left offline for a Restart (2026-10-02)                                                                                                                             | Regression | `TestARefusedAdmissionEndsTheDrainAndSaysTheNodeIsOffline`                                                                                              |
| U-475 | Nothing is sent while the node is still online, suspended, or `in_shutdown`                                                                                                                                                      | Negative   | `TestMigratingDevicesWaitsForTheShutdownToLand`                                                                                                         |
| U-476 | A node still running 15 minutes after its shutdown was accepted fails the operation                                                                                                                                              | Boundary   | `TestANodeThatNeverWentDownEndsTheDrain`                                                                                                                |
| U-477 | A volume is never moved onto a node holding one of its replicas (2026-10-02, LVOL_19 onto its secondary)                                                                                                                         | Regression | `TestAVolumeIsNotMovedOntoItsOwnReplica`                                                                                                                |
| U-478 | A volume whose replicas cover every online peer holds the drain with `NoMigrationTarget`                                                                                                                                         | Regression | `TestAVolumeWhoseReplicasCoverEveryPeerHolds`                                                                                                           |
| U-164 | No failure of a removal resumes the node, at any step past `Validating`                                                                                                                                                          | Negative   | `TestAFailureOnceTheRemovalWasAskedForResumesNothing`                                                                                                   |
| U-165 | `spec.abort` set during `Validating`: `Aborted` with no resume call issued                                                                                                                                                       | Boundary   | `TestAnAbortAtAnAbortableStepStopsTheOperation`                                                                                                         |
| U-166 | `spec.abort` set past `Validating`: refused, and the operation runs on                                                                                                                                                           | Negative   | `TestNoStepPastThePointOfNoReturnIsAbortable`                                                                                                           |
| U-167 | A step's deadline expires mid-drain: the operation fails and nothing is resumed                                                                                                                                                  | Boundary   | `TestAStepThatOutlivedItsDeadlineFailsTheOperation`                                                                                                     |
| U-168 | `status.drain.volumesTotal` is written once and not recomputed on later passes                                                                                                                                                   | Positive   | `TestValidationWritesTheTotalTheDrainIsMeasuredAgainst`                                                                                                 |
| U-169 | A drain with zero volumes: `volumesTotal` is 0 and the step advances immediately                                                                                                                                                 | Boundary   | `TestADrainIsDoneWhenTheNodeHoldsNothingMovable`                                                                                                        |
| U-332 | A node the control plane has forgotten: every step of the removal is done                                                                                                                                                        | Regression | `TestARemovalOfAGoneNodeIsDoneAtEveryStep`                                                                                                              |
| U-333 | An incomplete census is retried rather than reported as a blocker                                                                                                                                                                | Negative   | `TestAnIncompleteCensusIsRetriedRatherThanReportedAsABlocker`                                                                                           |
| U-334 | A node already offline is past the state a suspend produces, so none is issued                                                                                                                                                   | Boundary   | `TestTheSuspendIsSkippedWhenTheNodeIsAlreadyOutOfService`                                                                                               |
| U-335 | An online node is suspended, and the step waits for the backend to report it                                                                                                                                                     | Positive   | `TestAnOnlineNodeIsSuspendedAndWaitedFor`                                                                                                               |
| U-336 | An empty node passes verification                                                                                                                                                                                                | Boundary   | `TestAnEmptyNodePassesVerification`                                                                                                                     |
| U-337 | A suspended peer is not a migration target either                                                                                                                                                                                | Negative   | `TestASuspendedPeerIsNotATarget`                                                                                                                        |
| U-338 | The drained node is never chosen as its own target                                                                                                                                                                               | Negative   | `TestTheDrainedNodeIsNeverItsOwnTarget`                                                                                                                 |
| U-339 | The peer assignment is the same on every pass, so a retry is deliberate                                                                                                                                                          | Positive   | `TestTheAssignmentIsTheSameOnEveryPass`                                                                                                                 |
| U-340 | The peers come from the stream once it has delivered, and the control plane is not asked                                                                                                                                         | Positive   | `TestThePeersComeFromTheStreamOnceItHasDelivered`                                                                                                       |
| U-341 | A stream that has not delivered falls back to the control plane                                                                                                                                                                  | Boundary   | `TestAnUndeliveredStreamFallsBackToTheControlPlane`                                                                                                     |

### Operation: The Fan-Out (design §8.4)

Files: `operator/internal/controllers/node/drain_test.go`, `remove_fanout_test.go`, `subsystem_drain_test.go`,
`drain_retry_test.go`,
`operator/internal/volumemigration/mover_test.go`

| #     | Scenario                                                                                                                                                    | Type       | Test                                                         |
|-------|-------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------|
| U-170 | Generated migration names are valid DNS labels                                                                                                              | Positive   | `TestEveryMovableVolumeIsGivenAMove`                         |
| U-171 | Two long volume names sharing a prefix produce distinct migration names                                                                                     | Boundary   | —                                                            |
| U-172 | An operator restart mid-drain does not recreate existing migration objects                                                                                  | Negative   | `TestAVolumeAlreadyMovingIsNotGivenASecondMove`              |
| U-173 | A completed migration is deleted and the counter is written first                                                                                           | Positive   | `TestFinishedMovesAreRecordedAndThenReaped`                  |
| U-174 | A failed migration is kept as the record and replaced under a name of its own                                                                               | Positive   | `TestAFailedMoveIsRetriedRatherThanFailingTheDrain`          |
| U-175 | A migration deleted out of band is recreated rather than counted as complete                                                                                | Negative   | `TestEveryMovableVolumeIsGivenAMove`                         |
| U-176 | Every migration carries `spec.creatorRef` with the operation's UID                                                                                          | Positive   | `TestTheFanOutRecordsItsCreatorWithoutOwningTheOperation`    |
| U-177 | The same volume name in two namespaces produces two distinct objects                                                                                        | Boundary   | —                                                            |
| U-248 | Every migration carries `storage.simplyblock.io/drain-node`, and a `List` on the label finds the fan-out                                                    | Positive   | `TestTheFanOutIsFoundAgainByItsLabel`                        |
| U-342 | The cluster-scoped kind carries no owner reference, which garbage collection would follow                                                                   | Regression | `TestTheFanOutRecordsItsCreatorWithoutOwningTheOperation`    |
| U-343 | With the registered kind in use, the move is owned by the drain as it always was                                                                            | Positive   | `TestTheLegacyFanOutIsStillOwnedByItsDrain`                  |
| U-344 | Deleting a drain reaps the fan-out it raised                                                                                                                | Positive   | `TestDeletingADrainStopsWhatItFannedOut`                     |
| U-345 | A move still copying holds the deletion rather than being reaped mid-copy                                                                                   | Negative   | `TestADrainBeingDeletedWaitsForAMoveStillRunning`            |
| U-346 | A retried move is announced, so a drain that keeps retrying is not read as stalled                                                                          | Positive   | `TestAFailedMoveIsRetriedRatherThanFailingTheDrain`          |
| U-480 | The volumes of one NVMe-oF subsystem get one move, named by the subsystem's first volume (2026-10-05-drain-per-volume-moves)                                | Regression | `TestTheVolumesOfOneSubsystemAreGivenOneMove`                |
| U-481 | A subsystem's target holds a replica of none of its volumes, not only of the volume the move is named by                                                    | Regression | `TestASubsystemsTargetHoldsNoReplicaOfAnyMember`             |
| U-482 | Mid-cutover, a sibling still reported on the node is covered by its subsystem's move and gets no second one                                                 | Regression | `TestASubsystemMidCutoverIsNotGivenASecondMove`              |
| U-483 | A finished move counts every volume of its subsystem toward `status.drain.volumesMigrated`                                                                  | Regression | `TestAFinishedSubsystemMoveCountsEveryVolumeItCarried`       |
| U-484 | A move reports how many volumes it carries, whichever kind carries it                                                                                       | Regression | `TestAMoveSaysHowManyVolumesItCarries`                       |
| U-485 | A failed move's replacement avoids a target the failure involved (2026-10-05-drain-target-memory)                                                           | Regression | `TestAFailedMovesReplacementAvoidsTheTargetItFailedOn`       |
| U-486 | A refusal naming the target rules it out, though no migration was created                                                                                   | Regression | `TestARefusalNamingTheTargetBurnsIt`                         |
| U-487 | Two failures that never involved the target leave it eligible                                                                                               | Boundary   | `TestAnUnattributedFailureDoesNotRuleOutItsTarget`           |
| U-488 | A third failure that never involved the target rules it out                                                                                                 | Regression | `TestAThirdUnattributedFailureRulesOutItsTarget`             |
| U-489 | An aborted move is re-issued, and its target is not ruled out                                                                                               | Regression | `TestAnAbortedMoveIsReissuedWithoutBlamingItsTarget`         |
| U-490 | Every eligible peer ruled out: the drain holds with `NoMigrationTarget`, naming the targets tried                                                           | Regression | `TestADrainWithEveryPeerRuledOutHoldsAndNamesThem`           |
| U-491 | The failed moves are reaped on the pass that finds the node holding nothing movable                                                                         | Regression | `TestFailedMovesAreReapedWhenTheNodeHoldsNothingMovable`     |
| U-492 | A move reports the target it was headed for and whether the control plane accepted it, for either kind                                                      | Regression | `TestAMoveSaysWhereItWasHeadedAndWhetherItGotThere`          |
| U-510 | A failed move another drain raised is reaped, and neither rules out its target nor counts as an attempt (2026-10-06-drain-inherits-another-drains-failures) | Regression | `TestAnotherDrainsFailedMovesAreNeitherRememberedNorKept`    |
| U-511 | A move reports the UID of the object that raised it, for either kind                                                                                        | Regression | `TestAMoveSaysWhoRaisedIt`                                   |
| U-509 | A subsystem's target avoids the replicas of siblings whose primary is off the drained node (2026-10-06-drain-replicas-of-moved-siblings)                    | Regression | `TestASubsystemsTargetAvoidsTheReplicasOfSiblingsOffTheNode` |

### Operation: The Migrate Graph (design §9)

Files: `operator/internal/controllers/node/migrate_test.go`,
`migrate_devices_test.go`, `pernodeconfig_test.go`,
`operator/internal/webhook/migration_devices_test.go`

| #     | Scenario                                                                                                                                                                                   | Type       | Test                                                                                                                                                            |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-178 | The target worker's configuration is cloned from the source                                                                                                                                | Positive   | `TestPreparingWritesTheTargetsConfigurationAndLabelsIt`                                                                                                         |
| U-179 | The topology re-point moves the node onto the target worker                                                                                                                                | Positive   | `TestThePromoteIsFollowedByTheTopologyRepoint`                                                                                                                  |
| U-180 | `newSsdPcie` addresses are merged into the effective allow list                                                                                                                            | Positive   | `TestTheTargetInheritsTheSourcesEntryWithTheNewDrives`                                                                                                          |
| U-181 | Merging two PCI lists produces no duplicates                                                                                                                                               | Positive   | `TestTheBoundDrivesJoinTheListInTheOrderItWasWritten`                                                                                                           |
| U-182 | A quoted shell list is parsed back into its elements                                                                                                                                       | Positive   | `TestAListIsReadBackTheWayItWasWritten`                                                                                                                         |
| U-183 | An empty PCI list merged with additions yields just the additions                                                                                                                          | Boundary   | `TestAnEntryWithNoAllowListGetsOne`                                                                                                                             |
| U-184 | The target worker does not exist: the operation fails informatively                                                                                                                        | Negative   | `TestATargetThatCannotHostTheNodeIsRefused`                                                                                                                     |
| U-185 | The target worker is the node's current worker: the step is already done                                                                                                                   | Boundary   | `TestARelocationToTheHostTheNodeIsOnIsAlreadyDone`                                                                                                              |
| U-186 | `spec.migrate` absent for `action: Migrate`: the operation is terminal                                                                                                                     | Negative   | `TestARelocationWithNoTargetEndsTheOperation`                                                                                                                   |
| U-187 | The target's pod is not `Ready`: `Preparing` holds and no restart is issued                                                                                                                | Negative   | `TestPreparingWritesTheTargetsConfigurationAndLabelsIt`                                                                                                         |
| U-188 | The pod is `Ready` but not yet in the EndpointSlice: `Preparing` still holds                                                                                                               | Boundary   | `TestPreparingWaitsForTheNameToResolveAndNotOnlyForThePod`                                                                                                      |
| U-189 | The pod is `Ready` and in the EndpointSlice: the step advances                                                                                                                             | Positive   | `TestPreparingWaitsForTheNameToResolveAndNotOnlyForThePod`                                                                                                      |
| U-190 | The relocation restart is forced by default                                                                                                                                                | Positive   | `TestTheRelocationRestartIsAimedAtTheTargetAndForced`                                                                                                           |
| U-191 | An explicit `spec.force: false` is honored rather than overridden                                                                                                                          | Negative   | `TestAStatedForceOutranksTheRelocationsDefault`                                                                                                                 |
| U-192 | The node is still online after the restart call: `Relocating` holds                                                                                                                        | Negative   | `TestTheRelocationRestartIsAimedAtTheTargetAndForced`                                                                                                           |
| U-193 | The node has left online: the step advances to `AwaitingNode`                                                                                                                              | Positive   | `TestTheRelocationIsOverWhenTheNodeHasLeftOnline`                                                                                                               |
| U-194 | The node returns online: the step advances to `Promoting`                                                                                                                                  | Positive   | `TestTheWaitForTheRelocatedNodeEndsWhenItIsBack`                                                                                                                |
| U-195 | The promote is issued exactly once across several reconciles                                                                                                                               | Negative   | `TestAPromoteThatAlreadyLandedIsNotIssuedAgain`                                                                                                                 |
| U-196 | `spec.abort` during `Preparing`: `Aborted`, and no control-plane call was made                                                                                                             | Positive   | —                                                                                                                                                               |
| U-197 | `spec.abort` during `Promoting`: refused by the graph, and the operation runs on                                                                                                           | Negative   | `TestAnAbortThatArrivedTooLateIsRefusedAndTheOperationRunsOn`                                                                                                   |
| U-198 | The topology re-point happens after the promote, never before                                                                                                                              | Positive   | `TestThePromoteIsFollowedByTheTopologyRepoint`                                                                                                                  |
| U-199 | The source worker loses its storage-plane labels when no node remains on it                                                                                                                | Positive   | —                                                                                                                                                               |
| U-200 | The source worker keeps its labels when another node still runs there                                                                                                                      | Boundary   | —                                                                                                                                                               |
| U-347 | A target worker that is not `Ready`: refused rather than waited on                                                                                                                         | Negative   | `TestATargetThatCannotHostTheNodeIsRefused`                                                                                                                     |
| U-348 | The promote is refused while the node has not come back                                                                                                                                    | Boundary   | `TestAPromoteIsRefusedWhileTheNodeIsNotBack`                                                                                                                    |
| U-349 | The restart names the target's own per-pod address                                                                                                                                         | Positive   | `TestTheRelocationRestartIsAimedAtTheTargetAndForced`                                                                                                           |
| U-350 | A worker that has reported no readiness condition is not read as `Ready`                                                                                                                   | Boundary   | `TestAWorkerThatHasNotReportedIsNotReady`                                                                                                                       |
| U-351 | A migration binding no drive leaves the allow list byte for byte as it was                                                                                                                 | Boundary   | `TestAMigrationThatBindsNoDriveLeavesTheListAlone`                                                                                                              |
| U-640 | A node naming its disks by identity, migrated with no `newSsdPcie`: refused at admission and at `Preparing`, before the target is written or labeled (2026-12-22-lblk-migrate-by-id-names) | Regression | `TestAMigrationOfANodeNamingItsDisksByIdentityNamesTheTargetsDevices`, `TestAMigrationOfANodeNamingItsDisksByIdentityNeedsTheTargetsDevices`                    |
| U-641 | The target's configure is handed the devices `newSsdPcie` names in place of the disks named by identity (2026-12-22-lblk-migrate-by-id-names)                                              | Regression | `TestTheTargetIsHandedTheDevicesTheMigrationNamesForIt`                                                                                                         |
| U-642 | After the promote the node lists the target's devices, not the source's disks (2026-12-22-lblk-migrate-by-id-names)                                                                        | Regression | `TestARelocatedNodeListsTheTargetsDevicesAndNotTheSourcesDisks`                                                                                                 |
| U-643 | A disk `newSsdPcie` names again is carried over, as one moved with the node                                                                                                                | Positive   | `TestADiskTheMigrationNamesAgainIsCarriedOver`, `TestAMigrationNamingTheTargetsDevicesIsAdmitted`                                                               |
| U-644 | A node naming its disks by slot is cloned, admitted, and re-pointed as before                                                                                                              | Negative   | `TestANodeNamingItsDisksBySlotIsRelocatedAsItWas`, `TestADeviceAMigrationAddsJoinsAListOfSlots`, `TestAMigrationOfANodeNamingNoDiskByIdentityIsAdmittedAsItWas` |
| U-645 | Which entries a migration carries, for every spelling a list holds                                                                                                                         | Boundary   | `TestRelocatedDevices`                                                                                                                                          |
| U-646 | A disk left behind is no claim on the target, where another cluster's node lists a disk of the same name, while a disk named again still is                                                | Negative   | `TestADiskLeftBehindIsNoClaimOnTheTarget` (webhook), `TestPreparingDoesNotAskAboutADiskLeftBehind`                                                              |
| U-647 | A migration onto the node's own worker is admitted for a node naming its disks by identity                                                                                                 | Boundary   | `TestAMigrationOntoTheNodesOwnWorkerIsAdmitted`                                                                                                                 |
| U-648 | The refusal applies only on a logical block cluster, counts no PCI address as a named device, and spares the node's own worker, array journals, and a gone cluster                         | Boundary   | `TestRelocationRefusal`                                                                                                                                         |

### Operation: The Host Maintenance Graph (design §10)

Files: `operator/internal/controllers/node/hostmaintenance_test.go`,
`hostmaintenance_domains_test.go`, `selfbudget_test.go`, `syncstatus_test.go`

| #     | Scenario                                                                                             | Type       | Test                                                        |
|-------|------------------------------------------------------------------------------------------------------|------------|-------------------------------------------------------------|
| U-201 | A worker becomes unschedulable: a `HostMaintenance` operation is raised                              | Positive   | `TestACordonedWorkerRaisesItsMaintenanceWindow`             |
| U-202 | The worker is uncordoned while the window is still at `Holding`: it is called off                    | Regression | `TestAnUncordonCallsOffAWindowStillHolding`                 |
| U-203 | A second reconcile while one is running: no second operation is created                              | Negative   | `TestACordonedWorkerRaisesItsMaintenanceWindow`             |
| U-204 | The concurrency limit is reached: the operation holds at `Holding`                                   | Negative   | `TestOneWorkerAtATimeIsWhatAnUnstatedConcurrencyMeans`      |
| U-205 | Two nodes on one worker: the pair counts as one worker against the limit                             | Boundary   | `TestASiblingSocketOfTheSameWorkerIsNotASecondWorker`       |
| U-206 | The limit is the cluster's effective value rather than what it asked for                             | Boundary   | `TestTheClusterSaysHowManyWorkersMayBeDownAtOnce`           |
| U-207 | A blocking budget is created before the shutdown call                                                | Positive   | `TestTheEvictionIsBlockedBeforeTheNodeIsTakenDown`          |
| U-208 | The node reports offline: the budget is taken away rather than relaxed to one                        | Regression | `TestReleasingTakesTheBudgetAwayRatherThanRelaxingIt`       |
| U-209 | The budget is released only after the node is offline, never before                                  | Negative   | —                                                           |
| U-210 | The SPDK pod is gone: the step advances to `AwaitingHost`                                            | Regression | `TestReleasingWaitsForTheSpdkPodRatherThanTheNodeAgent`     |
| U-211 | The worker's API answers again: the restart is issued                                                | Positive   | `TestTheNodeIsRestartedOnceTheHostIsBack`                   |
| U-212 | The node is already online when `Restarting` is entered: no restart call is issued                   | Negative   | `TestTheNodeIsRestartedOnceTheHostIsBack`                   |
| U-213 | The node comes back online: the budget and the pod label are removed                                 | Positive   | `TestCleanupLeavesTheWorkerDrainableAgain`                  |
| U-214 | The operation fails: both budgets and the label go, so the worker stays drainable                    | Regression | `TestAFailedWindowLeavesTheWorkerDrainable`                 |
| U-215 | A stale operator self-budget from a previous crash is cleaned up                                     | Negative   | `TestAStaleSelfBudgetIsCleanedUp`                           |
| U-216 | The `AwaitingHost` deadline expires: the operation fails and the node stays offline                  | Boundary   | —                                                           |
| U-352 | A window still at `Holding` occupies no slot, so a deployment cannot deadlock                        | Boundary   | `TestAWindowStillWaitingHoldsNoSlot`                        |
| U-353 | A finished window occupies no slot either                                                            | Boundary   | `TestAFinishedWindowHoldsNoSlot`                            |
| U-354 | A window in another cluster does not hold this one back                                              | Negative   | `TestAWindowInAnotherClusterDoesNotHoldThisOneBack`         |
| U-355 | An offline node needs no shutdown, and none is issued                                                | Boundary   | `TestAnOfflineNodeNeedsNoShutdown`                          |
| U-356 | A node mid-restart is waited for rather than shut down into an in-flight restart                     | Boundary   | `TestANodeMidRestartIsWaitedForRatherThanShutDown`          |
| U-357 | The manager holds its own eviction on the worker it is draining                                      | Positive   | `TestTheManagerHoldsItselfOnTheWorkerItIsDraining`          |
| U-358 | The manager holds nothing on somebody else's worker                                                  | Negative   | `TestTheManagerDoesNotHoldItselfOnSomebodyElsesWorker`      |
| U-359 | A manager that does not know where it runs holds nothing                                             | Boundary   | `TestAManagerThatDoesNotKnowWhereItRunsHoldsNothing`        |
| U-441 | The budget guards the SPDK pod and the control plane's, never the node agent's                       | Regression | `TestTheBudgetGuardsThePodsADrainCanEvict`                  |
| U-442 | A node already `in_shutdown` is waited for rather than shut down a second time                       | Regression | `TestAShutdownIsNotReissuedAgainstANodeAlreadyShuttingDown` |
| U-443 | A finished window is cleared on the uncordon, so the next cordon raises one                          | Regression | `TestAFinishedWindowIsClearedWhenTheWorkerComesBack`        |
| U-444 | The worker's budget outlives the first socket to reach `Releasing`                                   | Regression | `TestTheWorkersBudgetOutlivesTheFirstSocketToRelease`       |
| U-445 | A window that fails leaves a sibling socket's budget and labels standing                             | Regression | `TestAFailedWindowLeavesASiblingsGuardStanding`             |
| U-446 | A manager budget that cannot be deleted does not strand the worker's                                 | Regression | `TestTheTerminalTeardownTakesDownWhatItCan`                 |
| U-447 | A teardown that cannot read its node announces the markers it left                                   | Regression | `TestTheTerminalTeardownAnnouncesANodeItCannotRead`         |
| U-448 | An uncordon calls off a window raised but not yet admitted                                           | Regression | `TestAnUncordonCallsOffAWindowThatHasNotStarted`            |
| U-360 | Releasing the manager's own budget is what lets the drain finish                                     | Positive   | `TestReleasingTheManagerIsWhatLetsTheDrainFinish`           |
| U-361 | The self-budget carries the labels its group is selected by                                          | Positive   | `TestTheSelfBudgetCarriesTheGroupsLabels`                   |
| U-362 | The window holds the manager before anything that can fail                                           | Regression | `TestTheWindowHoldsTheManagerBeforeAnythingThatCanFail`     |
| U-363 | The window lets the manager go when it lets the storage pod go                                       | Regression | `TestTheWindowLetsTheManagerGoWhenItLetsTheStoragePodGo`    |
| U-364 | A step of another action reached under this one: terminal rather than stalled                        | Negative   | `TestAStepOfAnotherActionEndsTheWindow`                     |
| U-532 | The step ends only when the worker is uncordoned and its API answers                                 | Regression | `TestAWindowWaitsForTheWorkerToBeUncordoned`                |
| U-576 | A waiting window holds the SPDK and FoundationDB pods, not the management API pod                    | Regression | `TestAWaitingWindowLeavesTheManagementAPIPodAlone`          |
| U-577 | A window that was waiting holds the management API pod once it shuts down                            | Positive   | `TestAWindowThatWasWaitingHoldsTheAPIPodWhenItShutsDown`    |
| U-580 | A waiting window takes its label off a management API pod that was held before                       | Regression | `TestAWaitingWindowLetsGoOfAnAPIPodItHeldBefore`            |
| U-581 | A waiting window keeps the API pod held only while a sibling window shuts down                       | Boundary   | `TestAWaitingWindowKeepsTheAPIPodHeldOnlyForAShutdown`      |
| U-535 | Two workers of one failure domain, with a spare domain: the second is admitted beside the first      | Positive   | `TestWorkersOfOneFailureDomainEnterMaintenanceTogether`     |
| U-536 | A worker of another failure domain holds at `Holding`                                                | Negative   | `TestAWorkerOfAnotherFailureDomainWaitsItsTurn`             |
| U-537 | The limit counts failure domains: two admit a second domain and not a third                          | Boundary   | `TestTheLimitCountsFailureDomains`                          |
| U-538 | Fewer failure domains than a stripe has chunks: the count is by worker                               | Boundary   | `TestTooFewFailureDomainsAreCountedByWorker`                |
| U-539 | A cluster outside failure-domain mode: the count is by worker                                        | Negative   | `TestAClusterOutsideFailureDomainModeIsCountedByWorker`     |
| U-540 | A node that declares no failure domain: the count is by worker                                       | Boundary   | `TestANodeWithNoFailureDomainMakesTheCountByWorker`         |
| U-541 | A window holds while another window of its domain is at `ShuttingDown`                               | Boundary   | `TestAWindowWaitsWhileAWorkerOfItsDomainIsStillGoingDown`   |
| U-542 | No shutdown is sent while another node is `in_shutdown` or `in_restart`                              | Negative   | `TestAShutdownIsNotSentWhileAnotherNodeIsInTransition`      |
| U-543 | A cluster degraded only by the window's own failure domain admits the window                         | Positive   | `TestAWindowIsAdmittedToAClusterItsOwnDomainDegraded`       |
| U-544 | A cluster degraded by another failure domain holds the window                                        | Negative   | `TestAWindowWaitsOnAClusterAnotherDomainDegraded`           |
| U-545 | A degraded cluster with too few failure domains holds the window                                     | Boundary   | `TestAWindowWaitsOnADegradedClusterWithTooFewDomains`       |
| U-546 | A relocation is still held on a cluster its own failure domain degraded                              | Negative   | `TestOnlyAMaintenanceWindowIsAdmittedToADegradedCluster`    |
| U-547 | A degraded cluster with every node online holds the window                                           | Negative   | `TestAWindowWaitsOnADegradedClusterWithEveryNodeOnline`     |
| U-548 | A device of another failure domain that is out holds the window                                      | Negative   | `TestAWindowWaitsWhileADeviceOfAnotherDomainIsOut`          |
| U-549 | Devices of the own domain, migrated away, or not taken in do not hold the window                     | Boundary   | `TestAWindowIsNotHeldByDevicesThatCostNothingMore`          |
| U-550 | A node the control plane has not registered is no failure domain                                     | Boundary   | `TestANodeThatNeverJoinedIsNoFailureDomain`                 |
| U-551 | A node that has not joined and declares no domain does not hide the domains                          | Boundary   | `TestANodeThatNeverJoinedDoesNotHideTheDomains`             |
| U-552 | A window holds at `Holding` while another node is `in_shutdown` or `in_restart`                      | Negative   | `TestAWindowWaitsInHoldingForAPeerOnItsWayBack`             |
| U-553 | A window does not wait at `Holding` for a node that is offline                                       | Positive   | `TestAWindowDoesNotWaitForAPeerThatIsDown`                  |
| U-560 | A node that has not joined neither accounts for a degraded cluster nor holds a window                | Boundary   | `TestANodeThatNeverJoinedIsNotANodeThatIsDown`              |
| U-561 | A node being removed does not account for a degraded cluster, and holds a window from another domain | Boundary   | `TestANodeBeingRemovedDoesNotAccountForADegradedCluster`    |
| U-562 | A worker cap of 1 holds a second worker of the same failure domain                                   | Negative   | `TestTheWorkerCapHoldsASecondWorkerOfTheSameFailureDomain`  |
| U-563 | The worker cap counts workers inside a failure domain                                                | Boundary   | `TestTheWorkerCapCountsWorkersInsideAFailureDomain`         |
| U-564 | A worker cap above what the storage can afford does not widen it                                     | Negative   | `TestTheWorkerCapDoesNotWidenWhatTheStorageCanAfford`       |
| U-565 | No cap stated: the fault tolerance is the only limit                                                 | Positive   | `TestAnUnstatedCapLeavesTheFaultToleranceAsTheOnlyLimit`    |
| U-590 | A window holds at `Holding` beside a node of another failure domain that is not online               | Negative   | `TestAWindowWaitsInHoldingBesideANodeDownInAnotherDomain`   |
| U-591 | A window holds at `Holding` beside a device of another failure domain that is out                    | Negative   | `TestAWindowWaitsInHoldingBesideADeviceOutInAnotherDomain`  |
| U-592 | A domain down and in maintenance is one slot, and a second domain down takes the other               | Boundary   | `TestADomainThatIsDownTakesASlotHoweverItCameDown`          |
| U-593 | Counted by worker: a window holds beside a node of another worker that is not online                 | Negative   | `TestAWindowWaitsInHoldingBesideAnotherWorkerThatIsDown`    |
| U-594 | The window of a node that is already offline does not wait for another domain                        | Positive   | `TestAWindowOfANodeThatIsDownDoesNotWaitForAnotherDomain`   |
| U-595 | A window holds while the window of another unit is still shutting its node down                      | Negative   | `TestAWindowWaitsWhileAWorkerOfAnotherUnitIsStillGoingDown` |
| U-601 | As many failure domains as a stripe has chunks: the count is by worker                               | Boundary   | `TestExactlyEnoughFailureDomainsAreCountedByWorker`         |
| U-602 | 2+2 at a fault tolerance of 2: by worker on five failure domains, by domain on six                   | Boundary   | `TestAHigherFaultToleranceTakesMoreSpareDomains`            |
| U-603 | A degraded cluster with no spare failure domain holds the window                                     | Boundary   | `TestAWindowWaitsOnADegradedClusterWithNoSpareDomain`       |
| U-616 | A window just admitted holds the next one before its step is seen in the cache                       | Regression | `TestAWindowJustAdmittedHoldsTheNextBeforeItsStepIsSeen`    |
| U-617 | A window is not held by its own admission                                                            | Negative   | `TestAWindowIsNotHeldByItsOwnAdmission`                     |
| U-618 | An admission that never showed in the window's step is forgotten                                     | Boundary   | `TestAnAdmissionThatNeverShowedIsForgotten`                 |
| U-619 | An admission is dropped once the window is read past Holding                                         | Boundary   | `TestAnAdmissionIsDroppedOnceTheStepIsSeen`                 |
| U-620 | A shutdown in flight is waited for before it shows on the node                                       | Boundary   | `TestAWindowWaitsForAShutdownThatHasNotShownOnTheNodeYet`   |
| U-621 | A failure domain whose only nodes are leaving is not counted                                         | Boundary   | `TestAFailureDomainThatIsLeavingIsNotCounted`               |
| U-624 | A device out in the window's own unit alone admits the window to the degraded cluster                | Regression | `TestAWindowIsAdmittedWhenADeviceOfItsOwnUnitIsOut`         |
| U-625 | A device out on another host of the domain: the same unit by domain, another by worker               | Boundary   | `TestADeviceOutOnAnotherHostOfTheDomainCountsByTheUnit`     |
| U-626 | A device out on the own host does not account for a node or a device out in another unit             | Negative   | `TestADeviceOutOnTheOwnHostDoesNotAccountForAnotherUnit`    |
| U-627 | A window holds at `Holding` beside a `removed` device of another failure domain                      | Regression | `TestAWindowHoldsBesideARemovedDeviceInAnotherDomain`       |
| U-628 | A window of a node that is down is admitted to the cluster its own node degraded                     | Regression | `TestAWindowOfANodeThatIsDownIsAdmitted`                    |
| U-629 | A node still being added does not account for a degraded cluster                                     | Regression | `TestANodeBeingAddedDoesNotAccountForADegradedCluster`      |
| U-630 | A node whose removal failed holds a window by its devices, not by its status                         | Regression | `TestANodeWhoseRemovalFailedIsJudgedByItsDevices`           |
| U-631 | A window leaves `Holding` beside a node whose removal failed and that holds no data                  | Regression | `TestAWindowLeavesHoldingBesideANodeWhoseRemovalFailed`     |
| U-632 | The stripe and the fault tolerance are the control plane's reading where it states them              | Regression | `TestTheLayoutIsTheControlPlanesWhereItStatesOne`           |
| U-633 | The failure-domain rule shared with the rolling restart (`internal/utils`)                           | Boundary   | `TestFailureDomainIsTheUnit`                                |
| U-635 | A `read_only` or `cannot_allocate` device still serves its chunks and holds no window                | Regression | `TestADeviceThatStillServesItsChunksHoldsNoWindow`          |

### Ops Shape: The Step Machine (design §6.3)

File: `operator/internal/controllers/node/graphs_test.go`

Seven graphs are declared as one `statemachine.MultiConfig`, and the provisioning
machine is declared beside them. The three lists that have to agree are the
graph's states, the `Enum` marker on `status.step.state`, and the CEL rule the
CRD carries.

| #     | Scenario                                                                           | Type       | Test                                                     |
|-------|------------------------------------------------------------------------------------|------------|----------------------------------------------------------|
| U-217 | Every declared graph builds, including the ones the action under test does not use | Positive   | `TestEveryActionDeclaresAGraph`                          |
| U-218 | An action with no declared graph: refused rather than stalled                      | Negative   | `TestAStepThatBelongsToNoActionEndsTheOperation`         |
| U-219 | `Remove` transitioning to `Promoting`: rejected as an illegal transition           | Negative   | `TestAStepOfAnotherActionIsRejected`                     |
| U-220 | `Migrate` transitioning to `Removing`: rejected as an illegal transition           | Negative   | `TestAStepOfAnotherActionIsRejected`                     |
| U-221 | `HostMaintenance` transitioning to `Suspending`: rejected                          | Negative   | `TestAStepOfAnotherActionIsRejected`                     |
| U-222 | An empty `status.step`: restores to the action's declared initial state            | Boundary   | `TestTheFirstPassArmsTheStepAMachineIsBornIn`            |
| U-223 | A step value that belongs to a different action: restoration fails informatively   | Negative   | `TestAStepOfAnotherActionIsRejected`                     |
| U-224 | A step value outside the enum: restoration fails rather than stalling              | Negative   | `TestAStepThisOperatorCannotResumeEndsTheOperation`      |
| U-225 | The snapshot round-trips through `Snapshot` and `FromSnapshot` unchanged           | Positive   | —                                                        |
| U-226 | A deadline persisted and restored is the same absolute instant                     | Positive   | —                                                        |
| U-227 | A deadline that passed while the operator was down: restores as expired            | Boundary   | `TestAStepThatOutlivedItsDeadlineFailsTheOperation`      |
| U-228 | A step with no deadline: restores with none rather than with a zero instant        | Boundary   | —                                                        |
| U-229 | A terminal step: `IsTerminal` is true and no transition is attempted               | Boundary   | `TestTheLastStepFinishingEndsTheOperation`               |
| U-230 | The outer phase machine is separate from the step machine                          | Positive   | —                                                        |
| U-231 | Every state each graph declares appears in the step `Enum` marker                  | Boundary   | `TestTheStepEnumCoversEveryDeclaredState`                |
| U-232 | Every state each graph declares appears in the `status.step` CEL rule              | Boundary   | `TestTheCELRuleCoversEveryDeclaredState`                 |
| U-233 | The CEL rule names no value the graphs do not declare                              | Negative   | `TestTheCELRuleCoversEveryDeclaredState`                 |
| U-234 | A stored step from another action: refused, naming the declared set                | Negative   | `TestAStepOfAnotherActionIsRejected`                     |
| U-235 | A restore that fails: the operation is `Failed` with the error, not requeued       | Negative   | `TestAStepThisOperatorCannotResumeEndsTheOperation`      |
| U-365 | The provisioning graph's states cover its own `Enum` and CEL rule                  | Boundary   | `TestTheNodeStepEnumAndRuleCoverTheProvisioningGraph`    |
| U-366 | No step past the point of no return declares an abort edge                         | Negative   | `TestNoStepPastThePointOfNoReturnIsAbortable`            |
| U-367 | The steps an abort stops from are the ones that unwind cleanly                     | Positive   | `TestTheStepsAnAbortStopsCleanly`                        |
| U-368 | Every drain step past the suspend owes the resume                                  | Boundary   | `TestTheDrainStepsPastTheSuspendUnwind`                  |
| U-369 | Every step carries a budget, so none is the step that cannot time out              | Boundary   | `TestEveryStepHasABudget`                                |
| U-370 | The remove graph validates before it suspends                                      | Positive   | `TestTheRemoveGraphValidatesBeforeItSuspends`            |
| U-371 | The migrate graph splits the restart from the wait                                 | Positive   | `TestTheMigrateGraphSplitsTheRestartFromTheWait`         |
| U-372 | The host maintenance graph is the six-step window                                  | Positive   | `TestTheHostMaintenanceGraphIsTheSixStepWindow`          |
| U-373 | The four single-step actions share one line                                        | Positive   | `TestTheSingleStepActionsShareOneLine`                   |
| U-374 | Adoption is reachable from every gate before the add, the slot queue included      | Boundary   | `TestAdoptionIsReachableFromEveryGateBeforeTheAdd`       |
| U-375 | `AwaitingSlot` may go straight to `Resolving` when a sibling claimed the worker    | Boundary   | `TestAwaitingSlotMayGoStraightToResolving`               |
| U-384 | A worker that is not Ready or is cordoned holds `Posting` at `AwaitingWorker`      | Regression | `TestAWorkerThatWentAwayHoldsTheNodeRatherThanFailingIt` |
| U-385 | The held step carries its own budget rather than the one it was diverted from      | Regression | `TestTheHeldNodeGetsAFreshBudget`                        |
| U-386 | The worker coming back starts the path again at `CheckingHost`                     | Positive   | `TestAWorkerThatCameBackRestartsThePath`                 |
| U-387 | A held node emits `WorkerAway` rather than holding silently                        | Positive   | `TestTheHeldNodeStaysAndSaysSo`                          |
| U-388 | A node that never claimed its worker takes no slot while the worker is away        | Negative   | `TestAnUnclaimedNodeTakesNoSlotWhileItsWorkerIsAway`     |
| U-389 | A held node keeps its claim, so the node-add cap stays closed                      | Regression | `TestAHeldNodeKeepsItsClaim`                             |
| U-449 | The add's task is recorded on the node, so a later pass reads that task            | Positive   | `TestThePostedAddsTaskIsRecordedOnTheNode`               |
| U-450 | A suspended, retried add: `Resolving` holds, quoting its task's result             | Regression | `TestAFailingAddIsReportedOnTheNodeThatPostedIt`         |
| U-451 | A task result past an event note's 1 KiB is clipped on a character boundary        | Regression | `TestALongTaskResultIsClippedToWhatAnEventTakes`         |
| U-390 | A sibling posts no add while another worker is held at `AwaitingWorker`            | Negative   | `TestASiblingWaitsWhileAnotherWorkerIsHeld`              |
| U-516 | The baseline Job is pinned to the worker hosting the node                          | Regression | `TestTheBaselineJobIsPinnedToTheWorkerHostingTheNode`    |
| U-517 | The probe target is filed under the worker's hostname                              | Regression | `TestTheProbeTargetIsFiledUnderTheWorkerHostingTheNode`  |

`U-384` to `U-390` are the reboot. The storage pool's MachineConfig is applied by
rebooting the machine, so the first node of a fresh cluster is cordoned, drained
and rebooted in the middle of being added (2026-09-20). `U-389` and `U-390` are
the pair that matter most: a held node keeps its claim, so the node-add cap stays
closed and no second worker is given a configuration change while the first is
still coming back. `U-388` is the other direction, and it is why only the two
steps that have claimed the worker divert — a node that never posted must not be
read by its sibling as an add that already happened.

### Entity: Pod Placement (design §13.1)

File: `operator/internal/controllers/node/podscheduling_test.go`

A pod the scheduler refused is the one Kubernetes-side failure the control plane
cannot see, and the scheduler has already written down why.

| #     | Scenario                                                                                                                                               | Type       | Test                                                                 |
|-------|--------------------------------------------------------------------------------------------------------------------------------------------------------|------------|----------------------------------------------------------------------|
| U-376 | An unplaceable pod is announced on the node it belongs to                                                                                              | Positive   | `TestAnUnplaceablePodIsAnnouncedOnItsNode`                           |
| U-377 | A placed pod is announced nowhere                                                                                                                      | Negative   | `TestAPlacedPodIsAnnouncedNowhere`                                   |
| U-378 | Another worker's scheduling failure is not this node's                                                                                                 | Negative   | `TestAnotherWorkersFailureIsNotThisNodes`                            |
| U-379 | A gated pod is a wait rather than a failure                                                                                                            | Boundary   | `TestAGatedPodIsAWaitRatherThanAFailure`                             |
| U-709 | Regression (simplyblock-operator#1315): an unplaceable SPDK pod is announced on the node of its worker, with the scheduler's reason and the pod's name | Regression | `TestAnUnplaceableSpdkPodIsAnnouncedOnItsNode`                       |
| U-710 | An unplaceable SPDK pod of another worker is not this node's                                                                                           | Negative   | `TestAnotherWorkersSpdkPodIsNotThisNodes`                            |
| U-711 | A placed SPDK pod is announced nowhere                                                                                                                 | Negative   | `TestAPlacedSpdkPodIsAnnouncedNowhere`                               |
| U-748 | A node without a port that serves, is shut down, or is leaving is not told of an unplaceable SPDK pod on its worker                                    | Negative   | `TestANodeThatWaitsForNoSpdkPodIsNotToldOfASiblings`                 |
| U-749 | A node without a port that may be waiting for its SPDK pod (no phase yet, Pending, Provisioning, Failed) is told of it                                 | Positive   | `TestANodeThatMayWaitForItsSpdkPodIsToldOfAnUnplaceableOne`          |
| U-750 | An SPDK pod that is being deleted is announced nowhere                                                                                                 | Negative   | `TestAnSpdkPodOnItsWayOutIsAnnouncedNowhere`                         |
| U-751 | An SPDK pod pinned by a hostname label that differs from the Node's name is announced on that worker's node                                            | Boundary   | `TestAnSpdkPodPinnedByAHostnameLabelThatIsNotTheNodeNameIsAnnounced` |
| U-752 | An unplaceable SPDK pod of another cluster in the namespace is not this node's                                                                         | Negative   | `TestAnSpdkPodOfAnotherClusterIsNotThisNodes`                        |
| U-753 | An SPDK pod without a cluster label goes by the cluster id in its name                                                                                 | Boundary   | `TestAnSpdkPodWithoutAClusterLabelGoesByItsName`                     |
| U-754 | A cluster without a UUID has no SPDK pod to announce                                                                                                   | Negative   | `TestAClusterWithoutAUUIDHasNoSpdkPodToAnnounce`                     |
| U-755 | A node that knows its RPC port is told of the pod of that port and of no other, whatever its phase                                                     | Positive   | `TestANodeThatKnowsItsPortIsToldOfThatPodOnly`                       |
| U-756 | A node without a port is not told of the pod of a sibling's port; the sibling is                                                                       | Negative   | `TestANodeWithoutAPortIsNotToldOfThePodOfASiblingsPort`              |
| U-757 | A port of another worker's node or of a removed sibling does not hide the pod                                                                          | Boundary   | `TestAPortOfAnotherWorkerOrOfARemovedSiblingIsFree`                  |
| U-758 | A node that is leaving is not told of the pod of the port it had                                                                                       | Negative   | `TestANodeThatIsLeavingIsNotToldOfThePodOfItsOldPort`                |
| U-759 | An agent pod is matched by the Node's name, not by the hostname label                                                                                  | Negative   | `TestAnAgentPodIsNotMatchedByTheHostnameLabel`                       |
| U-760 | A port left in the status of a node the control plane no longer reports is not its port: the node goes by its phase                                    | Boundary   | `TestAPortLeftFromAForgottenNodeIsNotTheNodesPort`                   |
| U-761 | A port left in the status of a forgotten sibling hides no pod                                                                                          | Boundary   | `TestAPortLeftFromAForgottenSiblingHidesNoPod`                       |
| U-762 | A port of 0 or -1 is not a known port                                                                                                                  | Boundary   | `TestAPortThatIsNoneIsNotKnown`                                      |
| U-763 | An SPDK pod that names its node is that node's, whatever port the node's status reads                                                                  | Happy path | `TestAPodThatNamesItsNodeIsThatNodesWhateverItsPort`                 |
| U-764 | An SPDK pod of the node's port that names a sibling is the sibling's                                                                                   | Boundary   | `TestAPodThatNamesAnotherNodeIsNotThisNodes`                         |
| U-765 | A node being added is not told of a pod that names a sibling the control plane reports                                                                 | Boundary   | `TestANodeBeingAddedIsNotToldOfAPodThatNamesAKnownSibling`           |
| U-766 | A node being added is told of a pod that names a node no object carries yet                                                                            | Happy path | `TestANodeBeingAddedIsToldOfAPodThatNamesNoKnownNode`                |
| U-767 | A serving node is not told of a pod that names a node no object carries                                                                                | Boundary   | `TestAServingNodeIsNotToldOfAPodThatNamesNoKnownNode`                |
| U-768 | Only the start and the end of a storage-node pod's refusal wake a node, a delete included; a reworded refusal and other changes do not                 | Boundary   | `TestOnlyTheStartAndTheEndOfARefusalWakeANode`                       |
| U-769 | An SPDK pod that names its node wakes that node only                                                                                                   | Happy path | `TestAPodThatNamesItsNodeWakesThatNode`                              |
| U-770 | A pod that names no known node, or none, wakes the nodes of its worker and no other worker's                                                           | Happy path | `TestAPodOfNoKnownNodeWakesTheNodesOfItsWorker`                      |
| U-771 | An SPDK pod pinned by a hostname label that is not the Node's name wakes the nodes of that worker                                                      | Boundary   | `TestAnSpdkPodPinnedByAHostnameLabelWakesTheNodesOfThatWorker`       |
| U-789 | A node being added is told of the pod of a reported backend node without an object only where that node fills its own slot (review of #1349)           | Regression | `TestANodeBeingAddedIsToldOfAReportedNodesPodOnlyInItsOwnSlot`       |
| U-773 | A node being added is not told of an unknown node's pod while the control plane does not answer                                                        | Negative   | `TestANodeIsNotToldOfAPodTheControlPlaneCannotAttribute`             |
| U-774 | A node is told of the pod that carries its UUID when its siblings cannot be read (review of #1349)                                                     | Regression | `TestANodesOwnPodIsAnnouncedWithoutItsSiblings`                      |
| U-775 | A pod wakes no node of another cluster on its worker (review of #1349)                                                                                 | Regression | `TestAPodWakesNoNodeOfAnotherCluster`                                |
| U-776 | A wake whose list fails is mapped again until the list answers (review of #1349)                                                                       | Regression | `TestAWakeOutlivesAListThatFails`                                    |
| U-777 | The operator's stop ends a wake that cannot be mapped                                                                                                  | Boundary   | `TestAWakeThatCannotBeMappedEndsWithTheOperator`                     |
| U-778 | A node whose provisioning failed asks for another pass while its refused pod cannot be attributed, and for none after (review of #1349)                | Regression | `TestAFailedNodeAsksAgainUntilItsPodIsAttributed`                    |
| U-779 | A node being added is not told of a pod with an unknown UUID on the port of a sibling (review of #1349)                                                | Regression | `TestANodeBeingAddedIsNotToldOfTheRetriedAddOfASibling`              |

### Workload: Device Partitioning (design §5.3)

File: `operator/internal/controllers/node/partitions_test.go`

| #     | Scenario                                                             | Type       | Test                                                  |
|-------|----------------------------------------------------------------------|------------|-------------------------------------------------------|
| U-380 | The partition count matches what the deployed fleets were built with | Regression | `TestThePartitionCountMatchesWhatFleetsWereBuiltWith` |

### Node Streams (design §4.4)

File: `operator/internal/controllers/node/unregister_test.go`

| #     | Scenario                                                                  | Type     | Test                                         |
|-------|---------------------------------------------------------------------------|----------|----------------------------------------------|
| U-381 | A node whose object goes closes its device stream, with the cluster known | Positive | `TestTheDeviceStreamClosesWithTheCluster`    |
| U-382 | The same, with the cluster already gone                                   | Boundary | `TestTheDeviceStreamClosesWithoutTheCluster` |
| U-383 | A node that never resolved a UUID closes nothing                          | Boundary | `TestANodeWithNoIdClosesNothing`             |

## 2. Integration Tests

Full reconcile loop against a real Kubernetes API server via `envtest`, with the
control plane still mocked. These cover what a fake client cannot: real
admission, real `resourceVersion` semantics, and real watch delivery.

**This package has no `envtest` suite.** The one this class was written against
lived beside the retired reconcilers in `operator/internal/controller/` and went
with them, so every row below is uncovered and §6 carries the class as one gap
rather than as thirty.

### Admission and Validation (design §3.1, §3.2, §3.4, §6.1)

| #    | Scenario                                                                                                                       | Type     | Test |
|------|--------------------------------------------------------------------------------------------------------------------------------|----------|------|
| I-01 | `spec.clusterRef` omitted at creation: rejected as `Required`                                                                  | Negative | —    |
| I-02 | `spec.clusterRef` changed after creation: rejected as immutable                                                                | Negative | —    |
| I-46 | `spec.clusterRef` naming no `StorageCluster`: the create is rejected                                                           | Negative | —    |
| I-47 | `spec.clusterRef` naming a cluster with no `status.uuid`: admitted, holds with `ClusterNotReady`                               | Boundary | —    |
| I-48 | `spec.clusterRef` naming a cluster in another namespace: the create is rejected                                                | Negative | —    |
| I-49 | `config.sizing.vcpuCount` differing from the cluster's: the create is rejected                                                 | Negative | —    |
| I-50 | A node manifest setting `config.sizing.maxSubsystemCount`: pruned rather than stored                                           | Boundary | —    |
| I-51 | `config.sizing` matching the cluster's exactly: admitted                                                                       | Positive | —    |
| I-52 | The operator re-sizing one node mid-roll: admitted, since the identity is exempt                                               | Positive | —    |
| I-53 | `spec.config.failureDomain` of `rack-b`: accepted                                                                              | Positive | —    |
| I-54 | A `failureDomain` of 64 characters, and one holding a slash: both rejected                                                     | Boundary | —    |
| I-03 | `spec.socketId` omitted at creation, set later: accepted, then frozen                                                          | Boundary | —    |
| I-04 | `spec.socketId` set at creation, cleared later: rejected                                                                       | Boundary | —    |
| I-05 | `spec.config.failureDomain` of `-rack`: rejected by the label pattern                                                          | Boundary | —    |
| I-06 | `spec.config.failureDomain` of `0`: accepted, since a digit is a valid label                                                   | Boundary | —    |
| I-07 | `spec.config.spdkSystemMemory` of `"4X"`: rejected by the pattern                                                              | Negative | —    |
| I-08 | `spec.workerNode` changed by a non-operator identity: rejected by the webhook                                                  | Negative | —    |
| I-09 | The webhook is unavailable: the update is rejected rather than admitted                                                        | Negative | —    |
| I-10 | `spec.action` outside the enum: rejected by admission before the controller sees it                                            | Negative | —    |
| I-11 | `spec.nodeRef` changed after creation: rejected as immutable                                                                   | Negative | —    |
| I-12 | `spec.migrate.targetWorkerNode` changed after creation: rejected as immutable                                                  | Negative | —    |
| I-13 | `spec.abort` set on a `Running` operation: accepted, since it is the mutable field                                             | Positive | —    |
| I-14 | `spec.remove.systemVolumeFilterRegex` unset: defaulted by the API server                                                       | Boundary | —    |
| I-15 | Short names `sn` and `snops` resolve to the same lists as the full kinds                                                       | Positive | —    |
| I-29 | `spec.slot` of -1: rejected by the minimum                                                                                     | Boundary | —    |
| I-30 | `spec.config` omitted at creation: rejected as `Required`                                                                      | Negative | —    |
| I-31 | `spec.config.sizing` omitted at creation: rejected as `Required`                                                               | Negative | —    |
| I-32 | `spec.config.deviceNames` changed after creation: rejected as immutable                                                        | Negative | —    |
| I-33 | `spec.config.journalManager` changed after creation: rejected as immutable                                                     | Negative | —    |
| I-34 | `spec.config.failureDomain` unset at creation, set later: accepted, then frozen                                                | Boundary | —    |
| I-35 | `spec.config.expand` changed after creation: rejected as immutable                                                             | Negative | —    |
| I-36 | `spec.config.spdkImage` changed: accepted, since a phased rollout is why it is per node                                        | Positive | —    |
| I-37 | The deployment config is deleted: every node reconciles unchanged                                                              | Positive | —    |
| I-38 | The deployment config's device filter is edited: existing nodes are untouched                                                  | Negative | —    |
| I-39 | A node created after that edit carries the new filter                                                                          | Positive | —    |
| I-40 | `spec.config.deviceNames` holding a PCI address: accepted                                                                      | Positive | —    |
| I-41 | `spec.config.deviceNames` holding a device path: accepted                                                                      | Positive | —    |
| I-42 | `spec.config.deviceNames` holding a bare device name: accepted, as a path under `/dev`                                         | Boundary | —    |
| I-43 | `spec.config.deviceNames` holding both a PCI address and a path: accepted by the schema, then refused by the webhook (`U-258`) | Boundary | —    |
| I-44 | `spec.config.deviceNames` holding a malformed PCI address: rejected by the item pattern                                        | Negative | —    |
| I-45 | `spec.config.deviceNames` holding a path with a space: rejected by the item pattern                                            | Negative | —    |

### Controller Behavior Under a Real API Server (design §4, §7, §11)

| #    | Scenario                                                                        | Type     | Test |
|------|---------------------------------------------------------------------------------|----------|------|
| I-16 | Reconciling a not-found resource returns no requeue                             | Negative | —    |
| I-17 | Two operations for one node: the second stays `Pending`, then runs              | Positive | —    |
| I-18 | The lock is released: the queued operation wakes from the node watch            | Positive | —    |
| I-19 | `kubectl delete` on a `Running` operation: `activeOpsRef` is cleared            | Positive | —    |
| I-20 | Operations on two nodes of one cluster run concurrently without interference    | Positive | —    |
| I-21 | Operations on nodes of two clusters run concurrently without interference       | Positive | —    |
| I-22 | An operation targeting a node with no `status.uuid`: fails informatively        | Negative | —    |
| I-23 | An operation in namespace A cannot lock a same-named node in namespace B        | Negative | —    |
| I-24 | Deleting the `StorageCluster` cascades to its nodes and to the workload objects | Positive | —    |
| I-25 | Two reconcilers racing the `Posting` claim: exactly one `POST` is issued        | Negative | —    |
| I-26 | Two nodes with the same name in two namespaces: both workloads are independent  | Positive | —    |
| I-27 | The namespace is deleted mid-drain: the operation terminates and releases       | Negative | —    |
| I-28 | The controller's role covers every object the workload reconcile touches        | Positive | —    |

---

## 3. End-to-End Tests

A live simplyblock cluster with a real control plane and a real data path. Every
row here changes cluster state, and the destructive ones say so.

### Provisioning and Adoption (design §4)

| #    | Scenario                                                                          | Type     | Test |
|------|-----------------------------------------------------------------------------------|----------|------|
| E-01 | A node object created: provisioned to `Ready` with a UUID within one cycle        | Positive | —    |
| E-02 | Five workers with `nodeProvisioningBudget` of 2: at most two are ever in flight   | Boundary | —    |
| E-03 | FoundationDB and non-FoundationDB workers together: the former stay sequential    | Positive | —    |
| E-04 | A two-socket worker: two nodes provisioned, each matched to its own backend node  | Positive | —    |
| E-05 | A pre-existing backend node with no object: adopted, keeping its UUID and volumes | Positive | —    |
| E-06 | Adoption of a Helm-deployed fleet through the upgrade Secret                      | Positive | —    |
| E-07 | The per-node ConfigMap on a fresh install: the init container finds a full entry  | Negative | —    |

### Operations (design §7, §8, §9, §10)

| #    | Scenario                                                                                                                                    | Type       | Test |
|------|---------------------------------------------------------------------------------------------------------------------------------------------|------------|------|
| E-08 | `Suspend` then `Resume`: the node returns to `online` and accepts new volumes                                                               | Positive   | —    |
| E-09 | `Restart` with `reattachVolume`: volumes are reattached and I/O resumes                                                                     | Positive   | —    |
| E-10 | Happy-path `Remove` on a node with volumes: drained, removed, `Succeeded`                                                                   | Positive   | —    |
| E-11 | `Remove` on an empty node: no migrations created, and it completes directly                                                                 | Boundary   | —    |
| E-12 | `Remove` blocked by a pinned claim: the node stays online until the pin is removed                                                          | Negative   | —    |
| E-13 | Sustained fio during a `Remove`: no I/O errors, and checksums match after                                                                   | Positive   | —    |
| E-14 | A migration fails mid-drain: it is replaced and the drain completes                                                                         | Negative   | —    |
| E-15 | `Remove` aborted mid-drain: the node returns to `online` and accepts volumes                                                                | Negative   | —    |
| E-16 | `Migrate` to another worker: the node keeps its UUID and its volumes follow                                                                 | Positive   | —    |
| E-17 | Sustained fio during a `Migrate`: no I/O errors, and checksums match after                                                                  | Positive   | —    |
| E-18 | `Migrate` with `newSsdPcie`: the added devices appear and survive a later restart                                                           | Positive   | —    |
| E-19 | A worker cordoned and drained: the node is shut down, evicted, and returns online                                                           | Positive   | —    |
| E-20 | Two workers cordoned at once on a three-node cluster: the second holds for its slot                                                         | Boundary   | —    |
| E-21 | Sustained fio through a host maintenance window: no I/O errors on the peers                                                                 | Positive   | —    |
| E-22 | Transient 5xx from the control plane mid-operation: retried, and the operation completes                                                    | Negative   | —    |
| E-23 | A drain on a three-node cluster with one peer already offline: the operation blocks                                                         | Boundary   | —    |
| E-24 | A drain on a single-node cluster: blocked with `NoMigrationTarget`, node untouched                                                          | Boundary   | —    |
| E-25 | A drain of a node holding 100 or more volumes: completes, and the duration is recorded                                                      | Boundary   | —    |
| E-26 | A node added mid-drain: the drain's volume set is unaffected                                                                                | Negative   | —    |
| E-27 | `Migrate` of a block node discovery named by-id, no `newSsdPcie`: refused on create, target unlabeled (2026-12-22-lblk-migrate-by-id-names) | Regression | —    |
| E-28 | `Migrate` of a block node named by-path onto a worker of the same build: completes, the node lists the same slots                           | Positive   | —    |

---

## 4. Manual Scenarios

### M-01: The operator is killed between the write-ahead patch and the backend call

**Design reference:** §7.2.

**What to verify:** that the persisted step does what the removed `status.triggered`
flag used to, which no unit test can show because it requires the process to
actually die between two statements.

**Test concept:**

1. Create a `StorageNodeOps` with `action: Suspend` against an online node.
2. Kill the operator pod the moment the `Requesting` step is persisted, before the
   control plane records a suspend request.
3. Restart the operator and watch the operation resume.
4. Confirm in the control-plane audit log that exactly one suspend was requested,
   or none.
5. Repeat for the `Posting` step of a node's own provisioning, where a duplicate
   call adds a second backend node rather than repeating a no-op.

**Current behavior:** the flag is written after the call, so a crash between the
two leaves the flag false and the call made, which is precisely the case the flag
exists to prevent. Design §7.2 removes the failure mode by reading the target's
state instead.

### M-02: The drained node's host dies mid-drain

**Design reference:** §8.2, §8.3.

**What to verify:** that a drain whose subject disappears reaches a terminal state
rather than looping. If the node is genuinely gone, verification finds no volumes
and the removal succeeds. If it is unreachable but present, the step holds until
its deadline and then resumes and fails.

**Test concept:**

1. Start a `Remove` on node A of a three-node cluster.
2. Wait for `status.step.state` to reach `MigratingVolumes`.
3. Power off the host running node A.
4. Confirm the operation reaches `Succeeded` or `Failed` within the step deadline,
   and never sits in a loop.
5. Confirm the surviving nodes report no volumes stranded on A.

### M-03: Cutting the cluster to its fault-tolerance limit during a drain

**Design reference:** §8.3, §11.

**What to verify:** what the operator does when a drain would take the cluster
below its redundancy floor. The design's stance is that the cluster gate of §7.1
holds the operation, and this scenario is what proves the gate is reached before
the removal rather than after it.

**Current behavior:** the gate checks the cluster's status and its rebalancing
flag, not its fault-tolerance headroom, so a drain on a cluster at its limit
proceeds. Design §16, Q7 owns the question of where that check belongs.

**Test concept:**

1. A three-node cluster with a fault tolerance of one.
2. Take node C offline out of band, which puts the cluster at its limit.
3. Create a `Remove` for node B.
4. Confirm the operation holds rather than removing the last redundant node, and
   that the reason is on the object as an event.
5. Bring node C back and confirm the operation proceeds without further input.

### M-04: A relocation restart whose start is never observed

**Design reference:** §9, §12.

**What to verify:** the one negative completion predicate in the design. The
`Relocating` step completes when the node has left `online`, and a coalescing
stream can deliver `online` before and `online` after without ever delivering the
window in between.

**Test concept:**

1. Start a `Migrate` for a node onto another worker.
2. Throttle or suspend the operator's stream subscription across the restart
   window, so the departure from `online` is not delivered.
3. Confirm the operation either holds until its deadline or completes, and in
   particular that no promote is issued while the restart is in flight.
4. Confirm the relocated devices are not left in `new`.

**Open question:** a restart generation on the node object would make the
observation positive and remove the scenario. Design §16, Q4.

### M-05: An OS upgrade rolling across every worker

**Design reference:** §10.

**What to verify:** the whole maintenance flow under the conditions it exists for,
which is the only way to exercise the interaction between the operator, the
eviction, the kubelet, and the reboot.

**Test concept:**

1. A five-node cluster with a concurrency limit of one.
2. Trigger a rolling OS upgrade across every worker.
3. Confirm exactly one maintenance operation is `Running` at a time, and the rest
   hold at `Holding` with `MaintenanceQueued`.
4. Confirm each node returns to `online` before the next worker is cordoned.
5. Run fio throughout and confirm no I/O errors and matching checksums.
6. Confirm no budget and no drain label survives the run.

---


---

## 5. Coverage Summary

| Class       | Scenarios | Covered | Not covered |
|-------------|-----------|---------|-------------|
| Unit        | 461       | 356     | 105         |
| Integration | 54        | 0       | 54          |
| E2E         | 26        | 0       | 26          |
| Manual      | 5         | 0       | 5           |
| **Total**   | **545**   | **355** | **190**     |

Eight further scenarios are struck through: they describe a system this one no
longer is, and each names the row that replaced it. They are excluded from the
counts.

Two hundred and seventy-five distinct test functions cover the three hundred and fifty-five
covered scenarios, because a table-driven test satisfies one identifier per
subtest and several rows are two halves of one assertion.

Every covered scenario is a unit test, and the concentration is the shape of the
package rather than an accident of effort: both reconcilers are written so that
every decision is a predicate over state a fake client and a scripted control
plane can present, which is what makes the operation machine testable without a
cluster. What that buys is also its limit. Admission, `resourceVersion`
semantics, watch delivery, and garbage collection are the API server's, and no
row that depends on one of them is covered.

---

## 6. What Is Not Yet Covered

| #                              | Gap                                                                      | Reason                                                                                                                                                                                          |
|--------------------------------|--------------------------------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| U-12                           | A failure-domain label of `0` read as set rather than unset              | The label form retires the zero-versus-unset ambiguity the integer had, and this row is what keeps a label spelled `0` from reintroducing it                                                    |
| U-14 … U-17                    | The worker's storage-node API probe                                      | `HostAnswers` makes a real HTTP request, so a unit test would either reach the network or assert a stub. It needs `envtest` with a served endpoint, or an e2e row                               |
| U-20, U-21                     | Counting in-flight workers rather than objects                           | The cap is covered by worker. That two sockets of one host count once is the multi-socket case, and the slot suite uses one node per worker                                                     |
| U-24 … U-27                    | The FoundationDB serialization rules                                     | `hostsFoundationDB` has no test, and it is the rule that keeps the control plane's own store from losing quorum during an expansion                                                             |
| U-28 … U-34                    | The optimistic-lock claim, and the `POST`'s failure modes                | The claim is structural: it is the transition into `Posting`, and nothing asserts the ordering or the 409. The control-plane failure paths need a scripted client that fails                    |
| U-36, U-37                     | The worker's internal address                                            | `workerAddress` is exercised through adoption and asserted nowhere                                                                                                                              |
| U-39, U-40, U-42, U-43         | Positional resolution for multi-socket workers                           | The RPC-port ordering the slot match depends on is an assumption nothing asserts                                                                                                                |
| U-47                           | What adoption writes                                                     | The divert to `Adopting` is covered and `resolveUUID`'s write is not                                                                                                                            |
| U-50 … U-52                    | The assigned fault group, a malformed reading, and `observedGeneration`  | `applyReading` writes all three and no row asserts them                                                                                                                                         |
| U-55, U-57, U-58               | Deletion's remaining cases                                               | `U-57` is the open decision below rather than an unwritten test                                                                                                                                 |
| U-64                           | A look-alike service account in another namespace                        | The identity match is string-based, and nothing asserts it cannot be spoofed by a namespace name                                                                                                |
| U-67 … U-69, U-71, U-73 … U-76 | The workload's TLS mounts, its RBAC, and its ownership                   | The DaemonSet's shape is covered by the builder's own tests, and what the reconcile does with it is covered only for the image and the certificate revision                                     |
| U-78 … U-84                    | The per-slot storage-node-uuid labels                                    | The most consequential labels in the operator, and only the cluster-wide one is covered. A wrong key here breaks CSI provisioning                                                               |
| U-85 … U-94, U-262, U-263      | The per-node configuration's contents                                    | The clone is covered and the render is not: the assertions that named every key died with the retired set, and `ReconcileConfig` is exercised only through enrollment                           |
| U-99 … U-101                   | The SPDK proxy EndpointSlices                                            | The builders are covered in `internal/utils` and the reconcile that applies them is not                                                                                                         |
| U-104 … U-107                  | The TLS environment, the Secret predicate, and the cert-manager provider | `reconcileCertificates` is the least covered path in the workload reconcile                                                                                                                     |
| U-118, U-120, U-121, U-123     | The lock's concurrent cases, and the inactive cluster                    | Two reconcilers racing one free lock needs real `resourceVersion` semantics. The rebalancing half of the gate is covered and the inactive half is not                                           |
| U-130 … U-132, U-134           | The single-step actions' control-plane failures                          | The scripted control plane can refuse a call, and no row yet distinguishes a 4xx from a 5xx or asserts what reaches the event                                                                   |
| U-144 … U-146                  | Classification boundaries                                                | The buckets are covered individually and their overlaps are not. `U-146` records that an empty pattern falls back to the default, which is the shipped behavior and was written as its opposite |
| U-150, U-155, U-159            | The drain's remaining edges                                              | The three are untested edges of an otherwise covered drain                                                                                                                                      |
| U-171, U-177                   | Migration naming under collision and across namespaces                   | The formula is atlas-lib's and is tested there. What is missing is the assertion that this caller's inputs cannot collide                                                                       |
| U-196, U-199, U-200            | The relocation's abort, and the source worker's labels                   | `ReleaseWorker` decides whether a worker keeps its labels and no row exercises the two-socket case                                                                                              |
| U-209, U-216                   | The maintenance window's remaining edges                                 | The ordering of the release against the node going offline, and the deadline that is a detection mechanism rather than a recovery one                                                           |
| U-225, U-226, U-228, U-230     | The snapshot's round trip                                                | Covered by `atlas-lib/statemachine`'s own suite for the type, and not by this package for the values it stores                                                                                  |
| U-236 … U-238                  | The device summary                                                       | `applyReading` writes the pair and the absent case, and the rows that pin the ordering the string form got backward are unwritten                                                               |
| U-244 … U-247                  | The widened `deviceNames`                                                | The field takes a PCI address and a device path in one list, and nothing asserts either form reaches the node                                                                                   |
| U-264 … U-266                  | The image fallback, and the name's determinism                           | The fallback to the singleton `ControlPlane` is exercised only through its refusal, and the name formula's determinism is asserted nowhere                                                      |
| I-01 … I-54                    | Every integration row                                                    | This package has no `envtest` suite. CEL, `Required`, defaulting, real conflicts, watch delivery, and garbage collection are all the API server's, and a fake client has none                   |
| E-01 … E-28                    | All end-to-end scenarios                                                 | Needs a live cluster. The e2e harness under `test/` does not cover this kind yet                                                                                                                |
| M-01 … M-05                    | Crash consistency, host death, degraded clusters, and the roll           | Need process kills, host power control, and a real OS upgrade                                                                                                                                   |
| Metrics                        | The eleven metrics of design §13.2                                       | The series are declared in `metrics.go` and observed by the reconcilers, and no row asserts a label set or a value                                                                              |
| Events                         | The twenty reasons of design §13.1                                       | Nine reasons are asserted through the rows above. The rest are raised and unasserted                                                                                                            |
| Retention                      | Nothing deletes a terminal `StorageNodeOps`                              | Feature does not exist. Design §16, Q6                                                                                                                                                          |

### Two decisions this plan is holding

**`U-57`, a failed removal and the finalizer.** The row states that a `Failed`
removal holds the node's finalizer, which is what the deleted
`TestHandleDeletion_FailedRemoveOpsBlocksFinalizerRemoval` asserted after the
2026-08-13 incident: `Failed` means the backend node was never removed, so
letting the object go orphans a live node. The shipped teardown releases on any
terminal phase and argues for it in prose, on the grounds that an object nobody
can delete is worse. Both positions are defensible and they contradict, so the
row stays uncovered until one of them is written down as the rule.

**The failure-domain balance gate.** The removal's own pre-check,
`fdRemovalBalanceCheck`, went with the rework and has no equivalent: balance now
rests entirely on the control plane's `check_fd_admission_for_remove`, which
`drainRemove` reads as a terminal refusal. No row in this plan describes an
operator-side check, because the operator no longer makes one. `M-03` is the
scenario that would find out whether the control plane's refusal arrives early
enough to matter.

### Axis coverage

The axes are the ones that actually break this operator. A blank cell is a
combination nothing exercises.

| Axis                      | Value                      | Scenarios                                                       |
|---------------------------|----------------------------|-----------------------------------------------------------------|
| Cluster node count        | Single node                | U-155, E-24                                                     |
|                           | Two nodes                  | U-155, U-337                                                    |
|                           | Three nodes                | U-152, U-339, E-13, E-20, E-23, M-02, M-03                      |
|                           | Five or more               | E-02, E-25, M-05                                                |
|                           | Asymmetric node sizes      | —                                                               |
| Sockets per worker        | One                        | Every scenario except those below                               |
|                           | Two or more                | U-21, U-30, U-31, U-39, U-40, U-205, E-04                       |
| Namespace count           | Single namespace           | Every scenario except those below                               |
|                           | Multiple namespaces        | U-72, U-145, U-177, I-23, I-26                                  |
| simplyblock cluster count | One cluster                | Every scenario except those below                               |
|                           | Several in one Kubernetes  | U-81, U-328, U-354, I-21                                        |
|                           | Cross-cluster              | — (not applicable: no node operation spans Kubernetes clusters) |
| Failure domains           | Not enabled                | U-11                                                            |
|                           | Enabled and set            | U-10, U-270                                                     |
|                           | Enabled and unset          | U-09, U-13                                                      |
|                           | Partially set              | —                                                               |
| Object scale              | Zero volumes               | U-139, U-169, U-336, E-11                                       |
|                           | A handful                  | U-152, U-335, E-10, E-13                                        |
|                           | 100 or more                | E-25                                                            |
| Lifecycle and restart     | Mid-step restart           | U-172, U-195, M-01                                              |
|                           | Terminal re-reconcile      | U-117, U-315                                                    |
|                           | Deletion mid-operation     | U-119, U-344, U-345, I-19, I-27                                 |
|                           | Host death mid-operation   | U-332, M-02                                                     |
| Reading source            | The stream, once delivered | U-276, U-340                                                    |
|                           | The poll, until it is      | U-277, U-341                                                    |
|                           | A node neither one has     | U-280                                                           |
| Device class              | NVMe, matching             | U-256, U-261                                                    |
|                           | Block, matching            | U-259                                                           |
|                           | An entry of the other one  | U-255, U-257                                                    |
|                           | A list holding both        | U-258                                                           |
|                           | A filter for the other one | U-260                                                           |
|                           | Unstated                   | U-286                                                           |
| Capacity sampling         | A first reading            | U-249                                                           |
|                           | Below the write threshold  | U-250                                                           |
|                           | Above it, or a new total   | U-251, U-252                                                    |
|                           | Unreachable or unmeasured  | U-253, U-254                                                    |
| Actor                     | Operator-raised operation  | U-54, U-201, U-284                                              |
|                           | User-created operation     | Every operation scenario except those three                     |
|                           | Webhook path               | U-60 … U-64, U-288 … U-296, I-08, I-09                          |

**The asymmetric-node row is the significant blank.** Every drain and every
migration picks a target from the online peers by round-robin, which spreads by
count rather than by capacity, so a cluster whose nodes differ in size
concentrates on the smallest one exactly as readily as on the largest. `U-339`
pins the spread as deliberate and nothing exercises what it costs, and design
§8.2 does not claim otherwise.

**The partially set failure-domain row is the second.** A cluster with
`enableFailureDomains` set where some nodes declare a group and others do not is
the state a half-finished expansion leaves behind, and the gate of §4.2 is
per-node, so the cluster runs in a mixed state nothing reports on.

**The multi-namespace rows are covered thinly and matter more than the count
suggests.** Two namespaces are two independent deployments, and the workload
objects are namespaced while the storage-plane labels and the ClusterRoleBindings
are not. `U-72` covers the binding names, `U-354` covers a maintenance window not
reaching across a cluster boundary, and nothing covers what happens when two
namespaces claim the same worker.
