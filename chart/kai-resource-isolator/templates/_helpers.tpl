{{- define "kai-resource-isolator.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "kai-resource-isolator.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- define "kai-resource-isolator.namespace" -}}
{{- if .Values.namespaceOverride -}}
{{- .Values.namespaceOverride -}}
{{- else -}}
{{- .Release.Namespace -}}
{{- end -}}
{{- end }}

{{- define "kai-resource-isolator.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" -}}
{{- end }}

{{- define "kai-resource-isolator.baseLabels" -}}
helm.sh/chart: {{ include "kai-resource-isolator.chart" . }}
{{ include "kai-resource-isolator.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "kai-resource-isolator.labels" -}}
{{ include "kai-resource-isolator.baseLabels" . }}
{{- with include "kai-resource-isolator.userLabels" (list . dict) }}
{{ . }}
{{- end }}
{{- end }}

{{/*
userLabels takes (list $ $extra) and renders $extra merged over commonLabels,
so a key set in both appears once with the $extra value. Keys the chart sets
itself are dropped: a second copy would make the manifest invalid, and the
selector and webhook-ignore labels must keep their values.
*/}}
{{- define "kai-resource-isolator.userLabels" -}}
{{- $ctx := index . 0 -}}
{{- $labels := merge (deepCopy (index . 1 | default dict)) ($ctx.Values.commonLabels | default dict) -}}
{{- $labels = omit $labels "helm.sh/chart" "app.kubernetes.io/name" "app.kubernetes.io/instance" "app.kubernetes.io/managed-by" "app.kubernetes.io/component" "kai-resource-isolator.io/webhook" -}}
{{- with $labels }}{{ toYaml . }}{{ end -}}
{{- end }}

{{- define "kai-resource-isolator.selectorLabels" -}}
app.kubernetes.io/name: {{ include "kai-resource-isolator.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "kai-resource-isolator.webhook.fullname" -}}
{{- printf "%s-webhook" (include "kai-resource-isolator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
Name of the TLS hook resources, short enough for the Jobs to append "-create"
within 63 characters. The Jobs must extend this name: Helm runs hooks of equal
weight in name order, and the ServiceAccount and roles have to come first.
*/}}
{{- define "kai-resource-isolator.admission.fullname" -}}
{{- printf "%s-admission" (include "kai-resource-isolator.fullname" . | trunc 46 | trimSuffix "-") -}}
{{- end }}

{{- define "kai-resource-isolator.webhook.tlsSecret" -}}
{{- printf "%s-webhook-tls" (include "kai-resource-isolator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "kai-resource-isolator.webhook.configName" -}}
{{- printf "%s-mutating" (include "kai-resource-isolator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "kai-resource-isolator.librarySync.fullname" -}}
{{- printf "%s-libsync" (include "kai-resource-isolator.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{- define "kai-resource-isolator.monitor.fullname" -}}
{{- printf "%s-monitor" (include "kai-resource-isolator.fullname" . | trunc 55 | trimSuffix "-") -}}
{{- end }}

{{- define "kai-resource-isolator.renderImage" -}}
{{- $reg := .registry -}}
{{- $repo := .repository -}}
{{- $tag := .tag -}}
{{- if $reg -}}
{{- printf "%s/%s:%s" $reg $repo $tag -}}
{{- else -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end -}}
{{- end }}

{{- define "kai-resource-isolator.image" -}}
{{- $img := .Values.image -}}
{{- $global := .Values.global.imageRegistry -}}
{{- $reg := default $img.registry $global -}}
{{- include "kai-resource-isolator.renderImage" (dict "registry" $reg "repository" $img.repository "tag" $img.tag) -}}
{{- end }}

{{- define "kai-resource-isolator.patch.image" -}}
{{- $img := .Values.tls.patch.image -}}
{{- $global := .Values.global.imageRegistry -}}
{{- $reg := default $img.registry $global -}}
{{- include "kai-resource-isolator.renderImage" (dict "registry" $reg "repository" $img.repository "tag" $img.tag) -}}
{{- end }}

{{- define "kai-resource-isolator.pullSecrets" -}}
{{- with .Values.global.imagePullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end }}
