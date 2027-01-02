<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# Test Plan: S3 Gateway Provisioning (`ObjectStore`)

Related design: [`designs/design-objectstore.md`](../designs/design-objectstore.md)
Harness: `internal/controllers/objectstore`. A new nested controller package
rather than the legacy flat `internal/controller` this plan's file-path
citations originally named: `S3Bucket`'s own reconciler
(design-bucket-provisioning.md) already settled on the newer `TestMain` +
shared `envtest.Environment` + plain `testing.T` convention, and
`ObjectStoreReconciler` runs in the same manager process
(0005-s3bucket-joins-the-main-operator-manager.md), so it lives in the same
package rather than starting a second one.

Scope: the operator's Kubernetes surface. Whether a pulled image actually runs a
working gateway, and whether cert-manager actually issues a certificate, are
dependencies of this repository, faked at the boundary for unit and integration
tests and exercised for real only in the E2E class.

Scenario IDs are permanent: `U-` unit (no cluster — pure functions, fake
`client.Client`), `I-` integration (full reconcile loop against `envtest` + cert-manager's
CRDs installed), `E-` end-to-end (live cluster). Types are
`Positive`, `Negative`, `Boundary`, `Regression`. The `Test` column names the
implementing function, or `—` when the scenario is not yet covered — every `—`
also appears in §7 What Is Not Yet Covered.

---

## 1. Unit Tests

All pure functions and the controller's object-construction helpers are covered
without a cluster: the phase-transition table, and the Deployment/Service/Certificate
builders.

### Phase Transitions (§6)

File: `internal/controllers/objectstore/objectstore_phase_unit_test.go`

| #    | Scenario                                                                                               | Type     | Test                                                              |
|------|--------------------------------------------------------------------------------------------------------|----------|-------------------------------------------------------------------|
| U-01 | No Deployment yet → `Pending`                                                                          | Positive | `TestFreshObjectStoreRestoresToPending`                           |
| U-02 | Deployment/Service/Certificate created, Deployment not yet Available → `Provisioning`                  | Positive | `TestFirstReconcileCreatesObjectsAndEntersProvisioning`           |
| U-03 | Deployment Available, Certificate Ready → `Ready`                                                      | Positive | `TestProvisioningReachesReadyOnceBothConditionsAreMet`            |
| U-04 | Deployment Available, Certificate not Ready → stays `Provisioning`                                     | Positive | `TestProvisioningStaysWhileCertificateIsNotReady`                 |
| U-05 | `Provisioning` past its deadline with the image unpullable → `Degraded`, `DeploymentAvailable` `False` | Negative | `TestProvisioningDeadlinePassedWithNoAvailableDeploymentDegrades` |
| U-06 | `cert-manager` provider with no matching `Issuer` → `Degraded`, `CertificateReady` `False`             | Negative | `TestProvisioningDeadlinePassedWithNoReadyCertificateDegrades`    |
| U-07 | `Ready`, `spec.replicas` changed → reconciles in place, never returns to `Pending`                     | Positive | `TestReadyObjectStoreReconcilesReplicasInPlace`                   |
| U-08 | Operator restart mid-`Provisioning` → resumes from `status`, does not recreate the Deployment          | Positive | `TestRestartMidProvisioningDoesNotRecreateTheDeployment`          |

### Recovery from Degraded (§6)

File: `internal/controllers/objectstore/objectstore_recovery_unit_test.go`

| #    | Scenario                                                                                                                                                                                                                                                                                           | Type       | Test                                                         |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------|
| U-20 | `Degraded` on `DeploymentAvailable`, the `envFrom` `Secret` created afterward → `Provisioning` with a fresh deadline. Regression: 2026-11-23-objectstore-degraded-never-recovers (CI run 45100042373, S3MissingEnvFromSecretK8s: the ObjectStore stayed `Degraded` after the `Secret` was created) | Regression | `TestDegradedObjectStoreRecoversWhenItsEnvFromSecretAppears` |
| U-21 | `Degraded`, no referenced object changed since → stays `Degraded`                                                                                                                                                                                                                                  | Negative   | `TestDegradedObjectStoreStaysDegradedWhileNothingChanged`    |
| U-38 | `Degraded`, no `PodDisruptionBudget` yet → the budget is created while the store stays `Degraded`                                                                                                                                                                                                  | Positive   | `TestDegradedObjectStoreKeepsItsPodDisruptionBudget`         |
| U-22 | `Degraded` on `CertificateReady`, the `Certificate` now `Ready` → `Provisioning`                                                                                                                                                                                                                   | Positive   | `TestDegradedObjectStoreRecoversWhenItsCertificateIsReady`   |
| U-23 | An event on a `Secret` enqueues the `ObjectStore`s whose `envFrom` names it, and no other                                                                                                                                                                                                          | Positive   | `TestEnvFromReferenceEnqueuesTheObjectStoresNamingIt`        |

~~U-24 … U-28 TLS Provider Switch~~ **Dropped.** These covered switching
`spec.tlsProvider` between `OpenShift` and `cert-manager` on a running
`ObjectStore`, deleting whichever issuer's state was no longer selected
(`internal/controllers/objectstore/objectstore_tls_switch_unit_test.go`, since
removed). The field no longer exists: cert-manager is the only issuer, so there
is no second provider to switch to or state to retire (design §5).

### Ready Reads Its Deployment (§6)

File: `internal/controllers/objectstore/objectstore_ready_rollout_unit_test.go`

| #    | Scenario                                                                                                                  | Type     | Test                                                                |
|------|---------------------------------------------------------------------------------------------------------------------------|----------|---------------------------------------------------------------------|
| U-29 | `Ready`, the Deployment no longer `Available` → `Provisioning` with a fresh deadline                                      | Positive | `TestAReadyStoreWhosePodsAreGoneProvisionsAgain`                    |
| U-30 | `Ready`, the rollout `ProgressDeadlineExceeded`, old pods still `Available` → `Degraded`, `DeploymentProgressing` `False` | Negative | `TestAReadyStoreWithAStuckRolloutDegrades`                          |
| U-31 | `Ready`, a rollout in progress with pods `Available` → stays `Ready`                                                      | Positive | `TestAReadyStoreStaysReadyThroughARollout`                          |
| U-32 | `Ready`, a `ProgressDeadlineExceeded` reported before the Deployment controller observed the current spec → stays `Ready` | Boundary | `TestAStaleStuckRolloutLeavesAReadyStoreReady`                      |
| U-33 | `Degraded` on `DeploymentAvailable`, the Deployment `Available` again → `Provisioning`                                    | Positive | `TestAStoreDegradedOnItsDeploymentRecoversWhenThePodsReturn`        |
| U-34 | `Degraded` on a stuck rollout, the rollout progressing again → `Provisioning`                                             | Positive | `TestAStoreDegradedOnAStuckRolloutRecoversWhenTheRolloutProgresses` |
| U-35 | `Degraded` on a stuck rollout, still `ProgressDeadlineExceeded` with old pods `Available` → stays `Degraded`              | Negative | `TestAStoreDegradedOnAStuckRolloutStaysWhileItIsStillStuck`         |
| U-36 | `Provisioning` with a `DeploymentProgressing` `False` left by an earlier stuck rollout → `Ready` sets it `True`           | Positive | `TestEnteringReadyClearsAnEarlierStuckRollout`                      |

### Object Construction (§4, §5)

File: `internal/controllers/objectstore/objectstore_build_unit_test.go`

| #    | Function                                           | Scenario                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                         | Type       | Test                                                                      |
|------|----------------------------------------------------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|---------------------------------------------------------------------------|
| U-09 | `buildDeployment`                                  | Pod template carries label `storage.simplyblock.io/objectstore=<name>`                                                                                                                                                                                                                                                                                                                                                                                                                                           | Positive   | `TestBuildDeploymentCarriesTheGatewayInstanceLabel`                       |
| U-10 | `buildDeployment`                                  | `spec.envFrom` copied onto the gateway container's `envFrom` unmodified                                                                                                                                                                                                                                                                                                                                                                                                                                          | Positive   | `TestBuildDeploymentCopiesEnvFromUnmodified`                              |
| U-11 | `buildDeployment`                                  | `spec.replicas` unset → Deployment requests 2 replicas (default)                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Boundary   | `TestBuildDeploymentDefaultsReplicasToTwo`                                |
| U-12 | `buildService`                                     | `ClusterIP`, single port `spec.port`, selector matches the Deployment's pod label                                                                                                                                                                                                                                                                                                                                                                                                                                | Positive   | `TestBuildServiceIsClusterIPOnSpecPortSelectingTheDeployment`             |
| U-13 | `buildService`                                     | `spec.port` at its minimum (1) and maximum (65535) both accepted                                                                                                                                                                                                                                                                                                                                                                                                                                                 | Boundary   | `TestBuildServicePortAtItsLimits`                                         |
| U-14 | Service/Certificate construction                   | `buildService` carries no TLS annotation, and `utils.BuildServiceServingCertificate` names this `ObjectStore`'s Service and Secret                                                                                                                                                                                                                                                                                                                                                                               | Positive   | `TestBuildServiceCarriesNoTLSAnnotationAndACertificateIsBuilt`            |
| U-17 | `buildDeployment`                                  | Two `ObjectStore`s in different namespaces, same name → distinct `GATEWAY_ROOT_DIR` values, each under the shared mounted root (issues/19-mc-smoke-test-bucket-not-found.md, tasks.md D4)                                                                                                                                                                                                                                                                                                                        | Regression | `TestBuildDeploymentScopesGatewayRootDirPerObjectStore`                   |
| U-18 | `buildDeployment`                                  | Pod template carries a required `PodAntiAffinity` keyed on `storage.simplyblock.io/objectstore=<name>` and `kubernetes.io/hostname`, no preferred rule alongside it (tasks.md D1)                                                                                                                                                                                                                                                                                                                                | Positive   | `TestBuildDeploymentRequiresGatewayReplicasOnDifferentNodes`              |
| U-39 | `buildDeployment`                                  | Pod template requires a node labeled `storage.simplyblock.io/pnfs-client-capable=true` through required node affinity, keeps `spec.nodeSelector` beside it, and keeps the replicas' anti-affinity (review of #1364: bucket delivery bypassed the pNFS volume's node affinity)                                                                                                                                                                                                                                    | Regression | `TestBuildDeploymentRequiresANodeWhosePNFSClientCanOpenTheDevice`         |
| U-19 | `buildDeployment`, `buildGatewayBucketMountVolume` | The hostPath volume's own Path, the container's MountPath, and `GATEWAY_ROOT_DIR` are the identical ObjectStore-scoped path (2026-11-09-gateway-root-dir-not-created: live on cluster91, the gateway crashed on every start — `chdir .../simplyblock/simplyblock-s3: no such file or directory` — because U-17 scoped `GATEWAY_ROOT_DIR` but the hostPath volume's `Path`/`MountPath` were left at the bare shared root, which `DirectoryOrCreate` does create; the deeper, scoped subdirectory nothing created) | Regression | `TestBuildDeploymentMountsTheBucketHostPathAtItsOwnObjectStoreScopedPath` |
| U-37 | `buildPodDisruptionBudget`                         | `maxUnavailable` 1, `unhealthyPodEvictionPolicy` `AlwaysAllow`, selector equal to the Deployment's pod labels                                                                                                                                                                                                                                                                                                                                                                                                    | Positive   | `TestBuildPodDisruptionBudgetAllowsOneEvictionOfTheGatewayPods`           |

~~U-16 `spec.image` validation~~ **Dropped.** `spec.image` is a
`crdtypes.ImageReference`, which accepts any registry. No ObjectStore-specific
registry rule is left to test.

~~U-15 TLS provider dispatch~~ **Dropped.** `spec.tlsProvider` no longer exists:
cert-manager is the only issuer, so there is no second dispatch branch left to
test (design §5). U-14 above covers the one construction path that remains.

---

## 2. Integration Tests

Run the full `ObjectStoreReconciler` reconcile loop against `envtest`, with
the cert-manager `Certificate` CRD installed
(`internal/controllers/objectstore/testdata/certificate-crd.yaml`, a minimal
fixture: the reconciler reads and writes Certificates as unstructured objects,
so nothing below the group, version, and kind is validated).
`Deployment.status` and the Certificate's `status.conditions` are set by the test
directly, since `envtest` runs no kubelet and no cert-manager controller either.

### Provisioning (§6, §7)

File: `internal/controllers/objectstore/objectstore_controller_test.go`

| #    | Scenario                                                                                                                                                                                                                                                                                                                                       | Type       | Test                                                                                                                                                                                                                                                                                                         |
|------|------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|------------|--------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| I-01 | `ObjectStore` created → Deployment, `PodDisruptionBudget`, Service, and `Certificate` all created, owned via `ownerReferences`                                                                                                                                                                                                                 | Positive   | `TestObjectStoreCreatesItsOwnedObjects`                                                                                                                                                                                                                                                                      |
| I-02 | Deployment and Certificate faked as ready → `ObjectStore` reaches `Ready`, `status.readyReplicas` mirrors the Deployment                                                                                                                                                                                                                       | Positive   | `TestObjectStoreReachesReadyOnceDeploymentAndCertificateAreReady`                                                                                                                                                                                                                                            |
| I-03 | `spec.replicas` updated on an existing `ObjectStore` → Deployment's replica count updates, no Service or Certificate churn                                                                                                                                                                                                                     | Positive   | `TestObjectStoreReplicaChangeUpdatesTheDeploymentInPlace`                                                                                                                                                                                                                                                    |
| I-04 | `ObjectStore` deleted with no `S3Bucket` referencing it → the finalizer is released and the delete completes                                                                                                                                                                                                                                   | Positive   | `TestObjectStoreDeletionWithNoBucketsCompletes` (narrower than first scoped: see §7)                                                                                                                                                                                                                         |
| I-05 | Two reconciles triggered concurrently for the same object → converge to one Deployment/Service/Certificate, no duplicates                                                                                                                                                                                                                      | Positive   | — (design §7.3: the standard controller-runtime guarantee that one object's key is never processed by two workers at once, the same reasoning design-bucket-provisioning.md §7.3 states for its own I-08; a test driving two direct `Reconcile` calls would only reprove controller-runtime's own workqueue) |
| I-06 | Operator process restarted mid-`Provisioning` (envtest manager stopped and restarted) → resumes from `status` without re-creating owned objects                                                                                                                                                                                                | Positive   | `TestObjectStoreResumesMidProvisioningWithoutRecreatingTheDeployment`                                                                                                                                                                                                                                        |
| I-07 | `spec.envFrom` names a `Secret` that does not exist → `Degraded`, event naming the missing reference (this reconciler does not validate the `Secret`'s existence, and kubelet reports its absence instead)                                                                                                                                     | Negative   | — (needs a real kubelet to produce `CreateContainerConfigError`; `envtest` runs none, same boundary §9's own failure-table row draws)                                                                                                                                                                        |
| I-08 | `ObjectStore` deleted while an `S3Bucket` references it → the finalizer holds it, phase unchanged, `BucketsRemaining` `True` naming the bucket, delete completes once the bucket is gone. Regression: 2026-11-23-objectstore-deleted-under-its-buckets (CI run 45100042373, TC-S3-002: the gateway went away while its buckets stayed `Ready`) | Regression | `TestObjectStoreDeletionIsHeldWhileABucketReferencesIt`                                                                                                                                                                                                                                                      |

~~I-09~~ **Dropped.** Covered a `Ready` `ObjectStore` switched from cert-manager
to `OpenShift`. `spec.tlsProvider` no longer exists, so there is no provider
left to switch to (design §5).

---

## 3. E2E Tests

A live cluster, proving what integration tests fake: that a real certificate is
issued, lands in the Secret the gateway pod mounts, and the pod actually serves
TLS with it.

### Certificate Issuance and Service Reachability (§5)

| #    | Scenario                                                                                                                                                       | Type     | Test |
|------|----------------------------------------------------------------------------------------------------------------------------------------------------------------|----------|------|
| E-01 | `ObjectStore` created → `Certificate` issued, Secret populated, gateway pod mounts it and serves TLS on `spec.port`                                            | Positive | —    |
| E-03 | A client inside the cluster reaches the `ObjectStore`'s `ClusterIP` Service on `spec.port` and completes a TLS handshake verified against the cluster's own CA | Positive | —    |

~~E-02~~ **Dropped.** Covered the same creation as E-01 with
`tlsProvider: OpenShift`. The field no longer exists (design §5).

---

## 4. Manual Scenarios and Test Concepts

### M-01 — A gateway pod is killed under live S3 traffic

**Design reference:** §9's "A gateway pod crashes under live S3 traffic" row.

**What to verify:** the Deployment replaces the pod, and `design-bucket-provisioning.md`'s
mount delivery (targeted at the node, not the pod) is unaffected: the replacement
pod, once scheduled, sees every bucket already delivered to that node via the
same `HostToContainer` mount, with no re-delivery needed.

**Open question:** whether the gateway binary's own readiness probe gates traffic
away from the pod during the restart window, or whether this is the gateway
repository's concern entirely (`design-objectstore.md` Open Question 2).

**Test concept:**
1. Create an `ObjectStore` with 2+ replicas and at least one `S3Bucket` already `Ready`.
2. Kill one gateway pod (`kubectl delete pod`).
3. Confirm the replacement pod, once `Ready`, can read and write the already-delivered bucket without any `S3Bucket` reconcile or mount-delivery call.

---

## 5. Axis Coverage

| Axis                | Values covered                                                         | IDs              | Not covered                                                               |
|---------------------|------------------------------------------------------------------------|------------------|---------------------------------------------------------------------------|
| Replica count       | 1, 2 (default), 3+, scaled in place                                    | U-11, I-03       | 0 (rejected by CRD validation, not a runtime scenario)                    |
| Namespace scope     | single namespace                                                       | I-01             | multi-namespace (no cross-namespace behavior exists to test)              |
| Lifecycle / restart | mid-`Provisioning` operator restart, concurrent reconciles             | U-08, I-05, I-06 | —                                                                         |
| Deletion            | `Ready` → deleted with no bucket, deleted while a bucket references it | I-04, I-08       | actual garbage collection of the owned objects (needs a real cluster, §7) |

---

## 6. Coverage Summary

| Class       | Scenarios                                               | Covered | Not covered |
|-------------|---------------------------------------------------------|---------|-------------|
| Unit        | 32 (U-15, U-16, U-24 … U-28 dropped, U-17 … U-39 added) | 32      | —           |
| Integration | 8 (I-09 dropped)                                        | 7       | I-05, I-07  |
| E2E         | 2 (E-02 dropped)                                        | 0       | E-01, E-03  |

---

## 7. What Is Not Yet Covered

| #    | Gap                                                                          | Reason                                                                                                                                                          |
|------|------------------------------------------------------------------------------|-----------------------------------------------------------------------------------------------------------------------------------------------------------------|
| I-05 | Two concurrent reconciles converge to one set of owned objects               | Design §7.3's own "standard controller-runtime guarantee," the same reasoning design-bucket-provisioning.md's I-08 is not covered for                           |
| I-07 | `spec.envFrom` naming a missing `Secret` degrades, naming the reference      | Needs a real kubelet to produce `CreateContainerConfigError`; `envtest` runs none                                                                               |
| I-04 | Deleting a `Ready` `ObjectStore` actually garbage-collects its owned objects | `envtest` has no garbage-collector controller; only `TestObjectStoreDeletionWithNoBucketsCompletes`'s narrower claim (the finalizer is released) is proven here |
| —    | Graceful shutdown / in-flight request draining during a rolling update       | Open Question 2 in the design: not designed here, may be entirely the gateway binary's concern                                                                  |
| —    | E-01, E-03                                                                   | Need a live cluster with cert-manager installed, which this session has no access to                                                                            |
