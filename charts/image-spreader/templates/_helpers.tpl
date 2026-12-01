{{/* vim: set filetype=mustache: */}}

{{- define "image-spreader.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "image-spreader.fullname" -}}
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
{{- end -}}

{{- define "image-spreader.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "image-spreader.selectorLabels" -}}
app.kubernetes.io/name: {{ include "image-spreader.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "image-spreader.labels" -}}
helm.sh/chart: {{ include "image-spreader.chart" . }}
{{ include "image-spreader.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: image-spreader
{{- end -}}

{{- define "image-spreader.serviceAccountName" -}}
{{- if .Values.spreader.serviceAccount.create -}}
{{- default (include "image-spreader.fullname" .) .Values.spreader.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.spreader.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "image-spreader.jobNamespace" -}}
{{- default .Release.Namespace .Values.spreader.pullJob.namespace -}}
{{- end -}}

{{- define "image-spreader.image" -}}
{{- $i := .Values.spreader.image -}}
{{- $repo := ternary $i.repository (printf "%s/%s" $i.registry $i.repository) (empty $i.registry) -}}
{{- if $i.digest -}}
{{- printf "%s@%s" $repo $i.digest -}}
{{- else -}}
{{- printf "%s:%s" $repo $i.tag -}}
{{- end -}}
{{- end -}}

{{/*
Spreader configuration, rendered as JSON and read by files/spreader.py.
Keys mirror DEFAULTS in spreader.py.
*/}}
{{- define "image-spreader.config" -}}
{{- $s := .Values.spreader -}}
{{- $cfg := dict
  "dryRun" $s.dryRun
  "minCopies" (int $s.replication.minCopies)
  "maxPullsPerRun" (int $s.replication.maxPullsPerRun)
  "maxInflightPerZone" (int $s.replication.maxInflightPerZone)
  "zoneLabel" $s.replication.zoneLabel
  "throttleLabel" $s.replication.throttleLabel
  "zonePreference" $s.replication.zonePreference
  "controlPlaneLabels" $s.nodes.controlPlaneLabels
  "allowControlPlane" $s.nodes.allowControlPlane
  "controlPlaneMaxImageMB" $s.nodes.controlPlaneMaxImageMB
  "controlPlaneMaxUsage" $s.nodes.controlPlaneMaxUsage
  "workerMaxUsage" $s.nodes.workerMaxUsage
  "excludeNodeLabels" ($s.nodes.excludeLabels | default dict)
  "includeNodeLabels" ($s.nodes.includeLabels | default dict)
  "excludeTargetNodeLabels" ($s.nodes.excludeTargetLabels | default dict)
  "excludeNodeTaints" ($s.nodes.excludeTaints | default list)
  "minNodeAgeMinutes" $s.nodes.minNodeAgeMinutes
  "requireKruiseDaemon" $s.nodes.requireKruiseDaemon
  "skipTags" ($s.images.skipTags | default list)
  "includeImages" ($s.images.include | default list)
  "excludeImages" ($s.images.exclude | default list)
  "excludeNamespaces" ($s.images.excludeNamespaces | default list)
  "pullSecretImages" $s.images.pullSecretImages
  "diskSource" $s.disk.source
  "diskFactor" $s.disk.factor
  "defaultImageMB" $s.disk.defaultImageMB
  "prometheus" (dict
      "url" $s.disk.prometheus.url
      "nodeLabels" $s.disk.prometheus.nodeLabels
      "mountpoints" $s.disk.prometheus.mountpoints
      "extraSelector" $s.disk.prometheus.extraSelector
      "timeoutSeconds" $s.disk.prometheus.timeoutSeconds)
  "kruiseApiVersion" $s.kruiseApiVersion
  "job" (dict
      "namespace" (include "image-spreader.jobNamespace" .)
      "ttlSecondsAfterFinished" $s.pullJob.ttlSecondsAfterFinished
      "activeDeadlineSeconds" $s.pullJob.activeDeadlineSeconds
      "timeoutSeconds" $s.pullJob.timeoutSeconds
      "backoffLimit" $s.pullJob.backoffLimit
      "labels" (merge (dict "app.kubernetes.io/instance" .Release.Name) ($s.pullJob.labels | default dict)))
  "metrics" (dict
      "pushgatewayUrl" $s.metrics.pushgatewayUrl
      "pushgatewayJob" $s.metrics.pushgatewayJob
      "groupingLabels" ($s.metrics.groupingLabels | default dict)
      "logSummary" $s.metrics.logSummary)
-}}
{{- toPrettyJson $cfg -}}
{{- end -}}

{{/* Namespace object with Pod Security labels. Args: dict "ns" <values> "root" $ */}}
{{- define "image-spreader.namespace" -}}
apiVersion: v1
kind: Namespace
metadata:
  name: {{ .ns.name }}
  labels:
    {{- include "image-spreader.labels" .root | nindent 4 }}
    {{- with .ns.podSecurity }}
    pod-security.kubernetes.io/enforce: {{ . }}
    pod-security.kubernetes.io/enforce-version: latest
    pod-security.kubernetes.io/audit: {{ . }}
    pod-security.kubernetes.io/warn: {{ . }}
    {{- end }}
    {{- with .ns.labels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  annotations:
    # Deleting the namespace deletes everything in it, including resources not
    # managed by this release. Remove this annotation to let `helm uninstall`
    # delete the namespace.
    helm.sh/resource-policy: keep
{{- end -}}
