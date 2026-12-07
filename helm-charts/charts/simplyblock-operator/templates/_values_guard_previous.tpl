# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

{{/*
The record of the values the previous release set, which the dropped-values
guard in validate-values.yaml compares against, read from the ConfigMap that
release left.

It is its own file because it is the guard's one call to the cluster: a render
without one answers lookup with nothing, and helm-charts/scripts/test-values-guard.sh
replaces this file in a copy of the chart to answer it from a fixture instead.
*/}}
{{- define "simplyblock.valuesGuard.previous" -}}
{{- with lookup "v1" "ConfigMap" .Release.Namespace "simplyblock-chart-values" -}}
{{- index (.data | default dict) "overrides.json" | default "" -}}
{{- end -}}
{{- end -}}
