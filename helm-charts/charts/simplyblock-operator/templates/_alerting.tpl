# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

{{/*
controlplane.alerting.receivers, as the ControlPlane takes them and as the
Secrets the chart writes for credentials given inline.

Each channel has one credential field. Given as a map ({name, key}) it names a
Secret the administrator made and passes through. Given as a string it is the
credential itself: the chart writes it into the Secret
simplyblock-alert-receiver-<name>, under the field's own name, and the
ControlPlane names that Secret. The credential is never written into the
ControlPlane, which every reader of the namespace can see.
*/}}

{{/* The credential field of each channel, and whether a receiver needs it. */}}
{{- define "simplyblock.alerting.credentials" -}}
slack: {field: webhookURL, required: true}
msteams: {field: webhookURL, required: true}
email: {field: authPassword, required: false}
pagerduty: {field: routingKey, required: true}
webhook: {field: url, required: true}
{{- end }}

{{- define "simplyblock.alerting.secretName" -}}
simplyblock-alert-receiver-{{ . }}
{{- end }}

{{/* The receivers for the ControlPlane, as YAML. */}}
{{- define "simplyblock.alerting.receivers" -}}
{{- $credentials := include "simplyblock.alerting.credentials" . | fromYaml }}
{{- $out := list }}
{{- range $i, $receiver := (.Values.controlplane.alerting | default dict).receivers }}
{{- $r := deepCopy $receiver }}
{{- if not $r.name }}
{{- fail (printf "controlplane.alerting.receivers[%d] has no name" $i) }}
{{- end }}
{{- range $channel, $c := $credentials }}
{{- with (get $r $channel) }}
{{- $value := get . $c.field }}
{{- if and (kindIs "string" $value) $value }}
{{- $_ := set . $c.field (dict "name" (include "simplyblock.alerting.secretName" $r.name) "key" $c.field) }}
{{- else if not $value }}
{{- if $c.required }}
{{- fail (printf "controlplane.alerting.receivers[%s].%s.%s is required: the value itself, or {name, key} of a Secret holding it" $r.name $channel $c.field) }}
{{- end }}
{{- $_ := unset . $c.field }}
{{- end }}
{{- end }}
{{- end }}
{{- $out = append $out $r }}
{{- end }}
{{- toYaml $out }}
{{- end }}

{{/* The Secrets for credentials given inline, as a list of YAML documents. */}}
{{- define "simplyblock.alerting.secrets" -}}
{{- $credentials := include "simplyblock.alerting.credentials" . | fromYaml }}
{{- range (.Values.controlplane.alerting | default dict).receivers }}
{{- $receiver := . }}
{{- $data := dict }}
{{- range $channel, $c := $credentials }}
{{- with (get $receiver $channel) }}
{{- $value := get . $c.field }}
{{- if and (kindIs "string" $value) $value }}
{{- $_ := set $data $c.field $value }}
{{- end }}
{{- end }}
{{- end }}
{{- if $data }}
---
apiVersion: v1
kind: Secret
metadata:
  name: {{ include "simplyblock.alerting.secretName" $receiver.name }}
  namespace: {{ $.Release.Namespace }}
  labels:
    app.kubernetes.io/name: simplyblock-operator
    app.kubernetes.io/managed-by: {{ $.Release.Service }}
type: Opaque
stringData:
  {{- toYaml $data | nindent 2 }}
{{- end }}
{{- end }}
{{- end }}
