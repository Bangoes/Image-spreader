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
{{- printf "%s:%s" $repo (default .Chart.AppVersion $i.tag) -}}
{{- end -}}
{{- end -}}

{{/*
Spreader configuration, rendered as JSON and read by the Go binary (internal/spreader/config.go).
Keys mirror the JSON tags of Config in internal/spreader/config.go.
*/}}
{{- define "image-spreader.config" -}}
{{- $s := .Values.spreader -}}
{{- $cfg := dict
  "mode" $s.mode
  "continuous" (dict
      "debounceSeconds" (int $s.continuous.debounceSeconds)
      "minIntervalSeconds" (int $s.continuous.minIntervalSeconds)
      "resyncSeconds" (int $s.continuous.resyncSeconds)
      "listenAddress" (printf ":%d" (int $s.continuous.port)))
  "events" $s.continuous.events
  "dryRun" $s.dryRun
  "minCopies" (int $s.replication.minCopies)
  "minZones" (int $s.replication.minZones)
  "maxPullsPerRun" (int $s.replication.maxPullsPerRun)
  "maxInflightPerNode" (int $s.replication.maxInflightPerNode)
  "maxInflightPerZone" (int $s.replication.maxInflightPerZone)
  "zoneLabel" $s.replication.zoneLabel
  "throttleLabel" $s.replication.throttleLabel
  "zonePreference" $s.replication.zonePreference
  "controlPlaneLabels" $s.nodes.controlPlaneLabels
  "allowControlPlane" $s.nodes.allowControlPlane
  "controlPlaneMaxImageMB" $s.nodes.controlPlaneMaxImageMB
  "controlPlaneMaxUsage" $s.nodes.controlPlaneMaxUsage
  "preferWorkers" $s.nodes.preferWorkers
  "workerMaxUsage" $s.nodes.workerMaxUsage
  "excludeNodeLabels" ($s.nodes.excludeLabels | default dict)
  "includeNodeLabels" ($s.nodes.includeLabels | default dict)
  "excludeTargetNodeLabels" ($s.nodes.excludeTargetLabels | default dict)
  "excludeNodeTaints" ($s.nodes.excludeTaints | default list)
  "minNodeAgeMinutes" $s.nodes.minNodeAgeMinutes
  "requireKruiseDaemon" $s.nodes.requireKruiseDaemon
  "requireSpegel" $s.nodes.requireSpegel
  "spegelPods" (dict
      "namespace" ($s.nodes.spegelPods.namespace | default .Values.namespaces.spegel.name)
      "labels" ($s.nodes.spegelPods.labels | default dict))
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
      "logSummary" $s.metrics.logSummary
      "perImage" $s.metrics.perImage)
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

{{/* Fails on inconsistent spreader values. */}}
{{- define "image-spreader.validate" -}}
{{- $s := .Values.spreader -}}
{{- if not (has $s.mode (list "scheduled" "continuous")) }}
{{- fail "spreader.mode must be one of: scheduled, continuous" }}
{{- end }}
{{- if and (not $s.dryRun) (eq $s.disk.source "prometheus") (empty $s.disk.prometheus.url) }}
{{- fail "spreader.dryRun=false requires spreader.disk.prometheus.url (or spreader.disk.source=none|kubelet-summary)" }}
{{- end }}
{{- if not (has $s.disk.source (list "prometheus" "none" "kubelet-summary")) }}
{{- fail "spreader.disk.source must be one of: prometheus, none, kubelet-summary" }}
{{- end }}
{{- if and $s.nodes.requireSpegel (empty $s.nodes.spegelPods.labels) }}
{{- fail "spreader.nodes.requireSpegel=true requires spreader.nodes.spegelPods.labels (or set requireSpegel=false, e.g. with k3s/RKE2 embedded Spegel)" }}
{{- end }}
{{- end -}}

{{/*
Spreader pod template, shared by the CronJob (scheduled mode) and the
Deployment (continuous mode).
*/}}
{{- define "image-spreader.podTemplate" -}}
{{- $s := .Values.spreader -}}
{{- $continuous := eq $s.mode "continuous" -}}
metadata:
  labels:
    {{- include "image-spreader.selectorLabels" . | nindent 4 }}
    {{- with $s.podLabels }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
  annotations:
    checksum/config: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
    {{- with $s.podAnnotations }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
spec:
  {{- if not $continuous }}
  restartPolicy: Never
  {{- end }}
  serviceAccountName: {{ include "image-spreader.serviceAccountName" . }}
  {{- with $s.priorityClassName }}
  priorityClassName: {{ . }}
  {{- end }}
  {{- with $s.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  securityContext:
    {{- toYaml $s.podSecurityContext | nindent 4 }}
  containers:
    - name: spreader
      image: {{ include "image-spreader.image" . | quote }}
      imagePullPolicy: {{ $s.image.pullPolicy }}
      command: ["/image-spreader"]
      env:
        - name: CONFIG_FILE
          value: /app/config.json
        - name: POD_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        {{- if $s.disk.prometheus.bearerTokenSecret.name }}
        - name: PROMETHEUS_BEARER_TOKEN
          valueFrom:
            secretKeyRef:
              name: {{ $s.disk.prometheus.bearerTokenSecret.name }}
              key: {{ $s.disk.prometheus.bearerTokenSecret.key }}
        {{- end }}
        {{- with $s.extraEnv }}
        {{- toYaml . | nindent 8 }}
        {{- end }}
      {{- if $continuous }}
      ports:
        - name: http
          containerPort: {{ $s.continuous.port }}
          protocol: TCP
      livenessProbe:
        httpGet:
          path: /healthz
          port: http
        periodSeconds: 30
        failureThreshold: 3
      readinessProbe:
        httpGet:
          path: /readyz
          port: http
        periodSeconds: 10
      {{- end }}
      securityContext:
        {{- toYaml $s.securityContext | nindent 8 }}
      resources:
        {{- toYaml $s.resources | nindent 8 }}
      volumeMounts:
        - name: app
          mountPath: /app
          readOnly: true
  volumes:
    - name: app
      configMap:
        name: {{ include "image-spreader.fullname" . }}
  {{- with $s.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $s.tolerations }}
  tolerations:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with $s.affinity }}
  affinity:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end -}}
