{{- define "pms.fullname" -}}{{ printf "%s" .Release.Name | trunc 63 | trimSuffix "-" }}{{- end }}
{{- define "pms.labels" -}}
app.kubernetes.io/name: pms
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Values.image.tag | default .Chart.AppVersion | quote }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}
{{- define "pms.image" -}}{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{- end }}
{{- define "pms.secretName" -}}{{ .Values.existingSecret | default (printf "%s-env" (include "pms.fullname" .)) }}{{- end }}
{{/* container spec shared by api and worker; arg: dict "ctx" . "mode" "api|worker" */}}
{{- define "pms.container" -}}
{{- $ := .ctx -}}
- name: pms
  image: {{ include "pms.image" $ }}
  imagePullPolicy: {{ $.Values.image.pullPolicy }}
  env:
    - name: APP_MODE
      value: {{ .mode }}
    - name: TELEMETRY_INSTANCE
      valueFrom: { fieldRef: { fieldPath: metadata.name } }
    {{- if eq .mode "worker" }}
    - name: WORKER_CONCURRENCY
      value: {{ $.Values.worker.concurrency | quote }}
    {{- end }}
  envFrom:
    - configMapRef: { name: {{ include "pms.fullname" $ }}-env }
    - secretRef: { name: {{ include "pms.secretName" $ }} }
  ports:
    - { name: http, containerPort: 8080 }
  {{- if eq .mode "api" }}
  readinessProbe:
    httpGet: { path: /api/v1/health/ready, port: http }
    periodSeconds: 5
    failureThreshold: 2
  {{- end }}
  livenessProbe:
    httpGet: { path: /api/v1/health/live, port: http }
    periodSeconds: 10
    failureThreshold: 6
  startupProbe:
    httpGet: { path: /api/v1/health/live, port: http }
    periodSeconds: 2
    failureThreshold: 60
  securityContext: {{- toYaml $.Values.securityContext | nindent 4 }}
  volumeMounts:
    - { name: tmp, mountPath: /tmp }
{{- end }}
