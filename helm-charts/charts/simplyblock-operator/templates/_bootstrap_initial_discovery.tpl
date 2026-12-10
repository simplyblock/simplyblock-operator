# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

{{/*
The one discovery run a fresh standalone install performs.

This chart is the only thing that creates it: the operator raises no run of its
own. A managed or empty install, and `discovery.enabled=false`, render none. Of
the `draft` values, the images reach the run, which copies them into the draft
it writes; the rest are accepted and unused.

Rendered into the simplyblock-bootstrap-objects ConfigMap rather than as a
release resource, for the reason _bootstrap_controlplane.tpl gives. The
operator creates it once and never rewrites it: a run's discover block is
immutable, so an upgrade that changes the values here keeps the existing run,
and a new discovery.name is what starts another. In the release
namespace it is owned by that ConfigMap, so `helm uninstall` still removes it;
one written to discovery.namespace is left for the cleanup script.

Authored at v1alpha2, the storage version, so nothing on a fresh install's path
calls the conversion webhook.
*/}}
{{- define "simplyblock.bootstrap.initialDiscovery" -}}
{{- $d := .Values.discovery }}
{{- if and (eq .Values.deployment.profile "standalone") $d.enabled }}
{{- $name := $d.name | default "initial-discovery" }}
{{- /* The operator names the draft "discovered-<name>" and its StorageCluster
"discovered-<name>-<first 8 characters of the kube-system Namespace UID>-cluster",
cutting the draft's name short to keep it within the 63 characters a
StorageCluster name may have (operatorops_controller.go, draftFor). The run name
is held to the length that is never cut: 63 less the 28 characters around it. */}}
{{- $longest := sub 63 (len "discovered--12345678-cluster") }}
{{- if gt (len $name) (int $longest) }}
{{- fail (printf "discovery.name %q is %d characters, and at most %d are allowed: the operator names the draft's StorageCluster discovered-<name>-<8 characters of the kube-system UID>-cluster, and a StorageCluster name is at most 63 characters." $name (len $name) $longest) }}
{{- end }}
{{- /* A missing key reads as nil, so the class is made a boolean here and nil is never negated. */}}
{{- $block := $d.enableLogicalBlockDevices | default false }}
{{- /* The run's own admission refuses the unit on an NVMe run; failing here says so at install time. */}}
{{- if and $d.blockDeviceUnit (not $block) }}
{{- fail (printf "discovery.blockDeviceUnit is %q and discovery.enableLogicalBlockDevices is not true. The unit chooses between whole disks and partitions of logical block devices, so set enableLogicalBlockDevices or remove blockDeviceUnit." $d.blockDeviceUnit) }}
{{- end }}
apiVersion: storage.simplyblock.io/v1alpha2
kind: OperatorOps
metadata:
  name: {{ $name }}
  namespace: {{ $d.namespace | default .Release.Namespace }}
spec:
  action: Discover
  discover:
    # Unless stated, an NVMe run waives a partition table, because a machine that
    # held data before carries one on every disk, and a logical-block-device run
    # does not. The rest are left out of the spec when they are at their default,
    # which keeps an empty PCI filter from reaching a logical-block-device run
    # that refuses one.
    enablePartitionedDevices: {{ if hasKey $d "enablePartitionedDevices" }}{{ $d.enablePartitionedDevices }}{{ else }}{{ ternary false true $block }}{{ end }}
    {{- /* Rendered only when stated: unset, the run proposes whole disks. */}}
    {{- with $d.blockDeviceUnit }}
    blockDeviceUnit: {{ . }}
    {{- end }}
    {{- /* Tri-state: rendered only when stated, so an unset value leaves the run's own auto decision. */}}
    {{- if hasKey $d "enableFailureDomains" }}
    enableFailureDomains: {{ $d.enableFailureDomains }}
    {{- end }}
    {{- with $d.nodeSelector }}
    nodeSelector:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- with $d.tolerations }}
    tolerations:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- range $field := list "enableControlPlaneNodes" "enableLogicalBlockDevices" "enableJournalDevice" }}
    {{- if index $d $field }}
    {{ $field }}: true
    {{- end }}
    {{- end }}
    {{- with $d.network }}
    {{- if and .podNetwork .spdkOnHostNetwork }}
    {{- fail "discovery.network.podNetwork and discovery.network.spdkOnHostNetwork are exclusive; set one." }}
    {{- end }}
    {{- if or .podNetwork .spdkOnHostNetwork }}
    network:
      {{ if .podNetwork }}podNetwork{{ else }}spdkOnHostNetwork{{ end }}: true
    {{- end }}
    {{- end }}
    {{- /* Host networking unless management names an attachment; data alone describes nothing deployable. */}}
    {{- with $d.networkAttachment }}
    {{- if and .data (not .management) }}
    {{- fail (printf "discovery.networkAttachment.data is %q and discovery.networkAttachment.management is empty. Data flows through the management attachment when only that one is set, so set management as well." .data) }}
    {{- end }}
    {{- if .management }}
    networkAttachment:
      management: {{ .management | quote }}
      {{- with .data }}
      data: {{ . | quote }}
      {{- end }}
    {{- end }}
    {{- end }}
    {{- $filter := dict }}
    {{- range $key, $value := $d.deviceFilter }}
    {{- if $value }}{{ $_ := set $filter $key $value }}{{ end }}
    {{- end }}
    {{- with $filter }}
    deviceFilter:
      {{- toYaml . | nindent 6 }}
    {{- end }}
    {{- $images := dict }}
    {{- with ($d.draft).images }}
    {{- with .spdk }}{{ $_ := set $images "spdk" (dict "image" .) }}{{ end }}
    {{- with .spdkProxy }}{{ $_ := set $images "spdkProxy" (dict "image" .) }}{{ end }}
    {{- end }}
    {{- with $images }}
    images:
      {{- toYaml . | nindent 6 }}
    {{- end }}
{{- end }}
{{- end -}}
