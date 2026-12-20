{{- define "livecheck.fullname" -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "livecheck.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "livecheck.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "livecheck.validate" -}}
{{- if not .Values.endpoints }}
{{- fail "endpoints must contain at least one endpoint; configure endpoints in your Helm values" }}
{{- end }}
{{- if and .Values.metrics.serviceMonitor.enabled (not (and (eq .Values.mode "daemon") .Values.metrics.enabled)) }}
{{- fail "metrics.serviceMonitor.enabled requires mode: daemon and metrics.enabled: true" }}
{{- end }}
{{- end -}}

{{- define "livecheck.podMetadata" -}}
labels:
  {{- include "livecheck.labels" . | nindent 2 }}
annotations:
  checksum/endpoints: {{ include (print $.Template.BasePath "/configmap.yaml") . | sha256sum }}
{{- end -}}

{{- define "livecheck.podSpec" -}}
{{- if eq .Values.mode "cronjob" }}
restartPolicy: Never
{{- end }}
automountServiceAccountToken: false
terminationGracePeriodSeconds: 30
{{- with .Values.image.pullSecrets }}
imagePullSecrets:
  {{- toYaml . | nindent 2 }}
{{- end }}
securityContext:
  runAsNonRoot: true
  runAsUser: 65532
  runAsGroup: 65532
  seccompProfile:
    type: RuntimeDefault
containers:
  - name: livecheck
    image: "{{ .Values.image.repository }}:{{ default .Chart.AppVersion .Values.image.tag }}"
    imagePullPolicy: {{ .Values.image.pullPolicy }}
    env:
      - name: LIVECHECK_LOG_LEVEL
        value: {{ dig "level" "info" (default dict .Values.logging) | quote }}
      - name: LIVECHECK_LOG_FORMAT
        value: {{ dig "format" "json" (default dict .Values.logging) | quote }}
    args:
      - --endpoints-file=/etc/livecheck/endpoints.json
      - --timeout={{ .Values.checker.timeout }}
      - --concurrency={{ .Values.checker.concurrency }}
      {{- if eq .Values.mode "daemon" }}
      - --interval={{ .Values.interval }}
      {{- if .Values.metrics.enabled }}
      - --metrics-addr=:{{ .Values.metrics.port }}
      {{- end }}
      {{- end }}
    {{- if and (eq .Values.mode "daemon") .Values.metrics.enabled }}
    ports:
      - name: metrics
        containerPort: {{ .Values.metrics.port }}
    livenessProbe:
      httpGet:
        path: /healthz
        port: metrics
    readinessProbe:
      httpGet:
        path: /healthz
        port: metrics
    {{- end }}
    securityContext:
      allowPrivilegeEscalation: false
      readOnlyRootFilesystem: true
      capabilities:
        drop:
          - ALL
    resources:
      {{- toYaml .Values.resources | nindent 6 }}
    volumeMounts:
      - name: endpoints
        mountPath: /etc/livecheck
        readOnly: true
volumes:
  - name: endpoints
    configMap:
      name: {{ include "livecheck.fullname" . }}-endpoints
      items:
        - key: endpoints.json
          path: endpoints.json
{{- end -}}