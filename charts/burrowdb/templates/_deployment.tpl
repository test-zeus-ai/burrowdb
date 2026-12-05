{{/* The api and worker Deployments: one binary, two roles (BURROW_ROLE). */}}
{{- define "burrowdb.deployment" -}}
{{- $c := .component }}
{{- with .ctx }}
{{- $v := index .Values $c }}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ include "burrowdb.fullname" . }}-{{ $c }}
  labels: {{- include "burrowdb.labels" . | nindent 4 }}
    app.kubernetes.io/component: {{ $c }}
spec:
  {{- if not (and (eq $c "api") .Values.api.autoscaling.enabled) }}
  replicas: {{ $v.replicas }}
  {{- end }}
  strategy:
    type: RollingUpdate
    rollingUpdate: {maxUnavailable: 0, maxSurge: 1}
  selector:
    matchLabels: {{- include "burrowdb.selector" (dict "ctx" . "component" $c) | nindent 6 }}
  template:
    metadata:
      labels: {{- include "burrowdb.selector" (dict "ctx" . "component" $c) | nindent 8 }}
      annotations:
        checksum/secret: {{ include "burrowdb.secretChecksum" . }}
        checksum/config: {{ include (print .Template.BasePath "/configmaps.yaml") . | sha256sum }}
        {{- with .Values.podAnnotations }}{{ toYaml . | nindent 8 }}{{ end }}
    spec:
      {{- if .Values.serviceAccount.create }}
      serviceAccountName: {{ include "burrowdb.fullname" . }}
      {{- end }}
      automountServiceAccountToken: false
      {{- with .Values.imagePullSecrets }}
      imagePullSecrets: {{- toYaml . | nindent 8 }}
      {{- end }}
      securityContext: {runAsNonRoot: true, fsGroup: 10001, seccompProfile: {type: RuntimeDefault}}
      terminationGracePeriodSeconds: {{ .Values.api.terminationGracePeriodSeconds }}
      {{- include "burrowdb.spread" (dict "ctx" . "component" $c) | nindent 6 }}
      initContainers:
        {{- include "burrowdb.migrateInit" . | nindent 8 }}
      containers:
        - name: burrow
          image: {{ include "burrowdb.image" . }}
          imagePullPolicy: {{ include "burrowdb.pullPolicy" . }}
          args: ["serve", "--http", "0.0.0.0:8090"]
          ports: [{name: http, containerPort: 8090}]
          env:
            {{- include "burrowdb.env" . | nindent 12 }}
            - {name: BURROW_ROLE, value: {{ $c | quote }}}
            - {name: BURROW_RUN_MIGRATIONS, value: "false"}
            # Only the migrate step may create databases: a serving pod pointed at a wrong name fails instead.
            - {name: BURROW_ALLOW_CREATE_DATABASE, value: "false"}
            - {name: BURROW_SHUTDOWN_TIMEOUT, value: {{ .Values.api.shutdownTimeout | quote }}}
            {{- if eq $c "worker" }}
            {{- with .Values.worker.cronLeaseTTL }}
            - {name: BURROW_CRON_LEASE_TTL, value: {{ . | quote }}}
            {{- end }}
            {{- with .Values.worker.cronExclusive }}
            - {name: BURROW_CRON_EXCLUSIVE, value: {{ . | quote }}}
            {{- end }}
            {{- end }}
          readinessProbe:
            httpGet: {path: /readyz, port: http}
            periodSeconds: 3
            failureThreshold: 2
          livenessProbe:
            httpGet: {path: /livez, port: http}
            periodSeconds: 10
            failureThreshold: 6
          startupProbe:
            httpGet: {path: /livez, port: http}
            periodSeconds: 2
            failureThreshold: 60
          lifecycle:
            preStop:
              exec: {command: ["sleep", "{{ .Values.api.preStopSleepSeconds }}"]}
          resources: {{- toYaml $v.resources | nindent 12 }}
          volumeMounts:
            {{- include "burrowdb.volumeMounts" . | nindent 12 }}
          securityContext:
            {{- include "burrowdb.containerSecurity" . | nindent 12 }}
      volumes:
        {{- include "burrowdb.volumes" . | nindent 8 }}
      {{- with .Values.nodeSelector }}
      nodeSelector: {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.tolerations }}
      tolerations: {{- toYaml . | nindent 8 }}
      {{- end }}
      {{- with .Values.affinity }}
      affinity: {{- toYaml . | nindent 8 }}
      {{- end }}
{{- end }}
{{- end }}
