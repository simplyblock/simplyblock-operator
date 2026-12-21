# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

{{/*
Whether this profile runs a CSI driver.

The profiles are listed rather than a negation of the ones that do not, so a
profile added later renders no driver until somebody decides it should. The
negation would do the opposite and give every future profile a CSI deployment
by default, which is the wrong way round: a driver registers a provisioner and
takes over the node plugin's socket on every worker, and a profile that wanted
neither would get both by saying nothing.

standalone and managed are here because both run workloads that mount
simplyblock volumes. What differs between them is where the control plane is,
and the driver reaches it through the credentials Secret either way
(design-simplyblockdriver.md §4.3). empty is not: its administrator writes the
SimplyblockDriver, and a chart-rendered one beside it would be a second CSI
deployment.
*/}}
{{- define "simplyblock.rendersCSIDriver" -}}
{{- if has .Values.deployment.profile (list "standalone" "managed") -}}
true
{{- end -}}
{{- end -}}

{{/*
The service accounts the management API trusts beside the operator's, separated
by commas: the Control Center's, and both CSI plugins' when they authenticate
with their own accounts. The plugins' names derive from the SimplyblockDriver's,
which the chart always calls simplyblock.
*/}}
{{- define "simplyblock.extraAdminServiceAccounts" -}}
{{- $accounts := list (include "sbcc.trustedAccount" .) -}}
{{- if and .Values.driver.enableServiceAccountAuth (include "simplyblock.rendersCSIDriver" .) -}}
{{- range list "node" "controller" -}}
{{- $accounts = append $accounts (printf "system:serviceaccount:%s:simplyblock-csi-%s-sa" $.Release.Namespace .) -}}
{{- end -}}
{{- end -}}
{{- join "," (compact $accounts) -}}
{{- end -}}

{{- define "simplyblock.controlPlaneAddr" -}}
{{- if .Values.csiConfig.simplybk.ip -}}
{{ .Values.csiConfig.simplybk.ip }}
{{- else -}}
http://simplyblock-webappapi.{{ .Release.Namespace }}.svc:5000
{{- end -}}
{{- end -}}

{{/*
Volume named "tls" holding only ca.crt, for client-only consumers without mTLS.
Projects ca.crt out of simplyblock-ca-bundle-tls, a Certificate the operator
issues into the release namespace in every profile (controlplane_certificates.yaml
says which certificates are whose). The root CA secret lives
in the cert-manager namespace and cannot be mounted directly.
Caller pipes through `nindent N`.
*/}}
{{- define "simplyblock.caVolume" -}}
{{- if .Values.tls.enabled -}}
- name: tls
  secret:
    # simplyblock-ca-bundle-tls is issued in the release namespace from the CA
    # ClusterIssuer, so pods can mount it. The CA secret itself lives in the
    # cert-manager namespace and is not directly mountable from here.
    secretName: simplyblock-ca-bundle-tls
    # Optional because the operator issues it (prerequisites.CAChainKeeper),
    # and the operator's own pod mounts this volume: required, the pod would
    # wait for a Secret only it can create. The CA is read per connection and
    # lands once cert-manager issues it.
    optional: true
    items:
    - key: ca.crt
      path: ca.crt
{{- end -}}
{{- end -}}

{{/*
Volume named "tls" for client pods, with optional mTLS.
Args: dict "ctx" $root "clientSecret" <client-cert-secret-name>
- mutual_enabled=false: delegate to simplyblock.caVolume (CA-only mount).
- mutual_enabled=true: mount the client cert Secret, which cert-manager
  populates with tls.crt, tls.key, and ca.crt together.
Caller pipes through `nindent N`.
*/}}
{{- define "simplyblock.clientTlsVolume" -}}
{{- $ctx := .ctx -}}
{{- $clientSecret := .clientSecret -}}
{{- if $ctx.Values.tls.enabled -}}
{{- if not $ctx.Values.tls.mutual_enabled -}}
{{- include "simplyblock.caVolume" $ctx }}
{{- else }}
- name: tls
  secret:
    # cert-manager populates the client cert secret with tls.crt, tls.key, and
    # ca.crt. Optional because the operator creates the CA chain that issues
    # it; the files are read per use and land once cert-manager issues them.
    secretName: {{ $clientSecret }}
    optional: true
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Shared TLS volumeMount entry for the "tls" volume, gated on tls.enabled.
Caller pipes through `nindent N` to land it inside a `volumeMounts:` list.
*/}}
{{- define "simplyblock.tlsVolumeMount" -}}
{{- if .Values.tls.enabled }}
- name: tls
  mountPath: /etc/simplyblock/tls
  readOnly: true
{{- end }}
{{- end -}}

{{/*
"true" when the cluster serves cert-manager.io/v1, and empty otherwise.

`helm install` and `helm upgrade` read this from the cluster. `helm template`
reads it from --api-versions and serves nothing else, and Argo CD passes the
destination cluster's API versions the same way, so a render without them reads
as a cluster without cert-manager.
*/}}
{{- define "simplyblock.certManagerServed" -}}
{{- if .Capabilities.APIVersions.Has "cert-manager.io/v1" -}}
true
{{- end -}}
{{- end -}}

{{/*
"true" when the operator installs cert-manager for this release: the release
runs its own control plane (the standalone profile), the control plane serves
TLS, and controlplane.local.prerequisites.installCertManager is not false.
That is the condition the ControlPlane controller installs it under
(wantedPrerequisites), read from the values the chart renders the ControlPlane
from.
*/}}
{{- define "simplyblock.operatorInstallsCertManager" -}}
{{- $prerequisites := .Values.controlplane.local.prerequisites | default dict -}}
{{- if and .Values.tls.enabled (eq .Values.deployment.profile "standalone") (ne $prerequisites.installCertManager false) -}}
true
{{- end -}}
{{- end -}}

{{/*
"true" when the admission webhooks take their serving certificate from
cert-manager: TLS is on and the cluster serves cert-manager already.

Where the operator is still to install cert-manager, the webhooks start on the
self-signed certificate instead. The operator refuses SB_TLS_PROVIDER=cert-manager
on a cluster that does not serve cert-manager.io/v1, and its controllers, the one
that installs cert-manager among them, wait for the webhooks, so asking for
cert-manager there would stop the install that brings it. The next render against
the cluster, a `helm upgrade` or a GitOps sync, finds cert-manager served and
moves the webhooks onto it.
*/}}
{{- define "simplyblock.webhookCertManager" -}}
{{- if and .Values.tls.enabled (include "simplyblock.certManagerServed" .) -}}
true
{{- end -}}
{{- end -}}

{{/*
"true" when the chart issues the Control Center's client certificate: the
console reads the control plane over mutual TLS. Nothing else issues it, so
this is the one Certificate a release that defers cert-manager to the operator
cannot render.
*/}}
{{- define "simplyblock.controlCenterClientCertificate" -}}
{{- if and .Values.tls.enabled .Values.tls.mutual_enabled .Values.controlCenter.enabled (include "sbcc.controlPlaneUrl" .) -}}
true
{{- end -}}
{{- end -}}

{{/*
The operator's TLS environment.

It carries one thing: SB_TLS_PROVIDER=cert-manager, which tells the admission
webhooks to get their serving certificate from cert-manager rather than from
the self-signed fallback, set under simplyblock.webhookCertManager. The
installation's own TLS is stated by the ControlPlane (spec.source.local.tls) and
read from it, so nothing else about TLS is set here. The webhook certificate has
to exist before the manager starts, which is before any ControlPlane can be read.
Caller pipes through `nindent N`.
*/}}
{{- define "simplyblock.tlsEnv" -}}
{{- if include "simplyblock.webhookCertManager" . }}
- name: SB_TLS_PROVIDER
  value: "cert-manager"
{{- end }}
{{- end -}}

{{/*
How long Graylog writes into one index before it rotates to the next, as whole
hours. Graylog deletes the oldest index once there are more than maxNumberIndex
of them, so retentionPeriod is divided across that many: 7d over 3 indices is
56h each. The period is a count followed by h, d, or w.
*/}}
{{- define "simplyblock.graylogMaxTimePerIndex" -}}
{{- $graylog := .Values.controlplane.observability.graylog }}
{{- $period := toString $graylog.retentionPeriod }}
{{- if not (regexMatch "^[1-9][0-9]*[hdw]$" $period) }}
{{- fail (printf "controlplane.observability.graylog.retentionPeriod %q is not a count followed by h, d, or w, such as 7d" $period) }}
{{- end }}
{{- $unit := get (dict "h" 1 "d" 24 "w" 168) (regexFind "[hdw]$" $period) }}
{{- $hours := mul (atoi (regexFind "^[0-9]+" $period)) $unit }}
{{- $indices := atoi (toString $graylog.maxNumberIndex) }}
{{- if lt $indices 1 }}
{{- fail (printf "controlplane.observability.graylog.maxNumberIndex %q is not a positive count" (toString $graylog.maxNumberIndex)) }}
{{- end }}
{{- $perIndex := div $hours $indices }}
{{- if lt $perIndex 1 }}
{{- fail (printf "controlplane.observability.graylog.retentionPeriod %s over maxNumberIndex %d indices is under an hour each; lengthen the period or lower the count" $period $indices) }}
{{- end }}
{{- printf "%dh" $perIndex }}
{{- end -}}

{{/*
The Secret holding the CSI link's serving certificate, or nothing when the link
is served in plaintext.

csiLink.certSecret names one the deployer provides. Otherwise the link follows
tls.enabled like everything else in this chart: the certificate is issued into
simplyblock-csi-link-tls, by the operator's CA ClusterIssuer under cert-manager
(csi-link-svc.yaml) or by the service-CA operator on OpenShift (the Service's
serving-cert annotation).
*/}}
{{- define "simplyblock.csiLinkCertSecret" -}}
{{- if .Values.csiLink.certSecret -}}
{{ .Values.csiLink.certSecret }}
{{- else if .Values.tls.enabled -}}
simplyblock-csi-link-tls
{{- end -}}
{{- end -}}

{{/*
The newest version of groupsnapshot.storage.k8s.io the cluster serves (v1,
v1beta2, or v1beta1), or empty when it serves none. OpenShift 5 serves v1 only,
and a cluster on the external-snapshotter 8.2 CRDs serves v1beta1 only. The
chart installs its own group snapshot CRDs only where this is empty, so they
never collide with a platform's, and its snapshot-controller (8.2, which
watches v1beta1) turns group snapshots on only where v1beta1 is what is served.
*/}}
{{- define "simplyblock.groupSnapshotAPIVersion" -}}
{{- $api := .Capabilities.APIVersions -}}
{{- if $api.Has "groupsnapshot.storage.k8s.io/v1/VolumeGroupSnapshotClass" -}}
v1
{{- else if $api.Has "groupsnapshot.storage.k8s.io/v1beta2/VolumeGroupSnapshotClass" -}}
v1beta2
{{- else if $api.Has "groupsnapshot.storage.k8s.io/v1beta1/VolumeGroupSnapshotClass" -}}
v1beta1
{{- end -}}
{{- end -}}
