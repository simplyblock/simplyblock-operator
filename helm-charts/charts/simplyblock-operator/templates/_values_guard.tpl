# SPDX-FileCopyrightText: 2023-2026 simplyblock GmbH
# SPDX-License-Identifier: Apache-2.0

{{/*
Helpers of the guards in validate-values.yaml against an upgrade that loses the
release's values: which values differ from the chart's defaults, and which of
those a previous release set and this render no longer does.

A value's path is a JSON array of its keys rather than a dotted string, because
a key may hold a dot itself, as label and annotation keys do. The defaults are
read from files/values-defaults.yaml, a copy of values.yaml that
helm-charts/scripts/sync-chart-defaults.sh keeps, since Helm leaves values.yaml
out of .Files.
*/}}

{{/*
simplyblock.valuesGuard.overrides is the paths of the values that differ from
the chart's defaults, as a sorted JSON array of paths.

A value under a key the defaults do not have is recorded at that key, so an
entry added to a map that defaults to empty, a nodeSelector for instance, is
recorded as itself. The values of the chart's dependencies are left out: Helm
lays the dependency's own defaults under its key, so they always differ from
this chart's. So are the defaults stamp, which is the chart's rather than the
release's, and upgrade.allowDroppedValues, which applies to one upgrade only.
*/}}
{{- define "simplyblock.valuesGuard.overrides" -}}
{{- $defaults := .Files.Get "files/values-defaults.yaml" | fromYaml -}}
{{- $out := dict -}}
{{- $skip := list (list "chartDefaultsVersion" | toJson) (list "upgrade" "allowDroppedValues" | toJson) -}}
{{- $dependencies := list "global" -}}
{{- range .Chart.Dependencies -}}
{{-   $dependencies = append $dependencies (.Alias | default .Name) -}}
{{- end -}}
{{- range $key, $value := .Values -}}
{{-   if not (has $key $dependencies) -}}
{{-     include "simplyblock.valuesGuard.walk" (dict "value" $value "defaults" $defaults "key" $key "path" (list) "out" $out "skip" $skip) -}}
{{-   end -}}
{{- end -}}
{{- $paths := list -}}
{{- range $id := keys $out | sortAlpha -}}
{{-   $paths = append $paths (fromJsonArray $id) -}}
{{- end -}}
{{- $paths | toJson -}}
{{- end -}}

{{/*
simplyblock.valuesGuard.walk records into out the paths below one value that
differ from the defaults: maps on both sides are compared key by key, anything
else as a whole.
*/}}
{{- define "simplyblock.valuesGuard.walk" -}}
{{- $path := append .path .key -}}
{{- $id := toJson $path -}}
{{- if not (hasKey .defaults .key) -}}
{{-   if not (has $id .skip) -}}{{- $_ := set .out $id true -}}{{- end -}}
{{- else -}}
{{-   $default := index .defaults .key -}}
{{-   if and (kindIs "map" .value) (kindIs "map" $default) -}}
{{-     range $k, $v := .value -}}
{{-       include "simplyblock.valuesGuard.walk" (dict "value" $v "defaults" $default "key" $k "path" $path "out" $.out "skip" $.skip) -}}
{{-     end -}}
{{-   else if ne (toJson .value) (toJson $default) -}}
{{-     if not (has $id .skip) -}}{{- $_ := set .out $id true -}}{{- end -}}
{{-   end -}}
{{- end -}}
{{- end -}}

{{/*
simplyblock.valuesGuard.dropped is the values, as dotted paths in a sorted JSON
array, that the previous record lists and the current overrides do not.

A path counts only while this chart still has it: as a default, or as an entry
of a map that defaults to empty. A value the chart no longer has was removed on
purpose, as the upgrade notes of that release tell the reader to.
*/}}
{{- define "simplyblock.valuesGuard.dropped" -}}
{{- $defaults := .Files.Get "files/values-defaults.yaml" | fromYaml -}}
{{- $current := list -}}
{{- range .current -}}{{- $current = append $current (toJson .) -}}{{- end -}}
{{- $dropped := list -}}
{{- range $path := .previous -}}
{{-   if not (has (toJson $path) $current) -}}
{{-     $node := $defaults -}}
{{-     $known := true -}}
{{-     $done := false -}}
{{-     range $i, $key := $path -}}
{{-       if not $done -}}
{{-         if and (kindIs "map" $node) (hasKey $node $key) -}}
{{-           $node = index $node $key -}}
{{-         else -}}
{{-           $last := eq (int $i) (int (sub (len $path) 1)) -}}
{{-           $known = and $last (kindIs "map" $node) (eq (len $node) 0) -}}
{{-           $done = true -}}
{{-         end -}}
{{-       end -}}
{{-     end -}}
{{-     if $known -}}
{{-       $dropped = append $dropped (join "." $path) -}}
{{-     end -}}
{{-   end -}}
{{- end -}}
{{- $dropped | sortAlpha | toJson -}}
{{- end -}}
