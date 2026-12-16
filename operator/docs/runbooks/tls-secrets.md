<!--
  SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
  SPDX-License-Identifier: Apache-2.0
-->

# TLS Secrets and ConfigMaps an installation reads

`ControlPlane.spec.source.local.tls` is the only statement of whether the
installation uses TLS, whether callers present client certificates, and which
provider issues the certificates. It is immutable once the object exists, and
`SimplyblockDriver.spec.tls` should be set to the same values.

The names below are fixed. The chart creates the first four rows; on OpenShift,
or wherever the chart's certificate templates are not used, create them in the
operator's namespace before the pods that mount them start.

| Object                                                                  | Kind      | Needed when                         | Created by                                            |
|-------------------------------------------------------------------------|-----------|-------------------------------------|-------------------------------------------------------|
| `simplyblock-certificate-authority` (key `service-ca.crt`)              | ConfigMap | Provider `OpenShift`                | The chart, annotated for OpenShift to inject the CA   |
| `simplyblock-ca-bundle-tls` (key `ca.crt`)                              | Secret    | Provider `cert-manager`             | The chart, as a cert-manager Certificate              |
| `simplyblock-operator-client-tls` (`tls.crt`, `tls.key`, `ca.crt`)      | Secret    | Mutual TLS, provider `cert-manager` | The chart, as a cert-manager Certificate              |
| `<driver>-csi-controller-client-tls` and `<driver>-csi-node-client-tls` | Secret    | Mutual TLS on the driver            | The chart, as cert-manager Certificates               |
| `simplyblock-webappapi-tls`, `simplyblock-foundationdb-tls`             | Secret    | Always with TLS                     | The operator                                          |
| `simplyblock-storage-node-api-tls`, `simplyblock-spdk-proxy-tls`        | Secret    | Always with TLS                     | The operator (cert-manager) or OpenShift's service CA |
| `simplyblock-prometheus-client-tls` (`tls.crt`, `tls.key`, `ca.crt`)    | Secret    | Mutual TLS, provider `cert-manager` | The operator, as a cert-manager Certificate           |

`<driver>` is the `SimplyblockDriver`'s name, `simplyblock` for the chart's. The
operator presents a client certificate when the pair is mounted at
`/etc/simplyblock/tls/`, so a deployment without mutual TLS mounts only the CA.

## A self-signed ClusterIssuer under the CA issuer's name

Every certificate above is signed by the ClusterIssuer
`simplyblock-certificate-authority-issuer`, which the operator creates as a CA
issuer. One created by hand as `selfSigned` signs each certificate with that
certificate's own key: no component trusts another's, and the ControlPlane
never becomes available. The operator reports it on the ControlPlane's status
and as a `PrerequisiteMissing` event, and does not change it.

To recover an install that is held on it:

1. Delete that ClusterIssuer. The operator creates the CA issuer within a
   minute, and the install goes on.
2. Delete the two Secrets the self-signed issuer signed before, in the
   operator's namespace: `simplyblock-ca-bundle-tls` and `webhook-server-cert`.
   cert-manager issues them again from the CA. Without this step the install
   stops at `x509: certificate signed by unknown authority`, because the
   operator still trusts the old bundle.

The operator reads the new CA by itself and needs no restart. With mutual TLS,
the client-certificate Secrets in the table above were signed the same way and
are deleted too. An install that already has control-plane workloads on such
certificates is installed again.
