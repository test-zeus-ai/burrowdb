{{- define "burrowdb.name" -}}{{ .Chart.Name }}{{- end }}

{{- define "burrowdb.fullname" -}}
{{- if contains .Chart.Name .Release.Name }}{{ .Release.Name | trunc 50 | trimSuffix "-" }}
{{- else }}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 50 | trimSuffix "-" }}{{ end }}
{{- end }}

{{- define "burrowdb.labels" -}}
app.kubernetes.io/name: {{ include "burrowdb.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end }}

{{- define "burrowdb.selector" -}}
app.kubernetes.io/name: {{ include "burrowdb.name" .ctx }}
app.kubernetes.io/instance: {{ .ctx.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "burrowdb.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{- define "burrowdb.secret" -}}{{ include "burrowdb.fullname" . }}{{- end }}

{{/* Secret name and key for a value that may come from an existing Secret. */}}
{{- define "burrowdb.secretRef" -}}
name: {{ .existing | default (include "burrowdb.secret" .ctx) }}
key: {{ .key }}
{{- end }}

{{- define "burrowdb.postgresHost" -}}
{{- if .Values.postgres.bundled.enabled }}{{ include "burrowdb.fullname" . }}-postgres{{ else }}{{ required "postgres.host is required (or postgres.bundled.enabled=true)" .Values.postgres.host }}{{ end }}
{{- end }}

{{- define "burrowdb.sslmode" -}}
{{- if .Values.postgres.bundled.enabled }}disable{{ else }}{{ .Values.postgres.sslmode }}{{ end }}
{{- end }}

{{- define "burrowdb.s3Endpoint" -}}
{{- if .Values.s3.bundled.enabled }}http://{{ include "burrowdb.fullname" . }}-minio:9000{{ else }}{{ .Values.s3.endpoint }}{{ end }}
{{- end }}

{{- define "burrowdb.s3Configured" -}}
{{- if or .Values.s3.bundled.enabled .Values.s3.bucket }}true{{ end }}
{{- end }}

{{/*
Environment shared by every burrow container. Kubernetes expands $(BURROW_PG_PASSWORD) inside the URLs, so the
password must be URL-safe (generated ones are).
*/}}
{{- define "burrowdb.env" -}}
- name: BURROW_PG_PASSWORD
  valueFrom:
    secretKeyRef:
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.postgres.existingSecret "key" "postgres-password") | nindent 6 }}
{{- $host := include "burrowdb.postgresHost" . }}
{{- $ssl := include "burrowdb.sslmode" . }}
{{- $user := .Values.postgres.user }}
- name: BURROW_POSTGRES_DIRECT_URL
  value: "postgres://{{ $user }}:$(BURROW_PG_PASSWORD)@{{ $host }}:{{ .Values.postgres.port }}/postgres?sslmode={{ $ssl }}"
{{- if .Values.pgbouncer.enabled }}
- name: BURROW_POSTGRES_URL
  value: "postgres://{{ $user }}:$(BURROW_PG_PASSWORD)@{{ include "burrowdb.fullname" . }}-pgbouncer:5432/postgres?sslmode=disable"
{{- else }}
- name: BURROW_POSTGRES_URL
  value: "$(BURROW_POSTGRES_DIRECT_URL)"
{{- end }}
- {name: BURROW_DATA_DB, value: {{ .Values.postgres.dataDB | quote }}}
- {name: BURROW_AUX_DB, value: {{ .Values.postgres.auxDB | quote }}}
- {name: BURROW_READ_RETRY_BUDGET, value: {{ .Values.readRetryBudget | quote }}}
- name: BURROW_ENCRYPTION_KEY
  valueFrom:
    secretKeyRef:
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" "" "key" "encryption-key") | nindent 6 }}
{{- with .Values.appName }}
- {name: BURROW_APP_NAME, value: {{ . | quote }}}
{{- end }}
{{- with .Values.appURL }}
- {name: BURROW_APP_URL, value: {{ . | quote }}}
{{- end }}
{{- with .Values.senderAddress }}
- {name: BURROW_SENDER_ADDRESS, value: {{ . | quote }}}
{{- end }}
{{- with .Values.senderName }}
- {name: BURROW_SENDER_NAME, value: {{ . | quote }}}
{{- end }}
{{- if include "burrowdb.s3Configured" . }}
- {name: BURROW_S3_BUCKET, value: {{ .Values.s3.bucket | default "burrow" | quote }}}
- {name: BURROW_S3_ENDPOINT, value: {{ include "burrowdb.s3Endpoint" . | quote }}}
- {name: BURROW_S3_REGION, value: {{ .Values.s3.region | quote }}}
- {name: BURROW_S3_FORCE_PATH_STYLE, value: {{ .Values.s3.forcePathStyle | quote }}}
{{- if or .Values.s3.bundled.enabled .Values.s3.accessKey .Values.s3.existingSecret }}
- name: BURROW_S3_ACCESS_KEY
  valueFrom:
    secretKeyRef:
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.s3.existingSecret "key" "s3-access-key") | nindent 6 }}
- name: BURROW_S3_SECRET
  valueFrom:
    secretKeyRef:
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.s3.existingSecret "key" "s3-secret") | nindent 6 }}
{{- end }}
- {name: BURROW_BACKUPS_S3_BUCKET, value: {{ .Values.backups.bucket | default (.Values.s3.bucket | default "burrow") | quote }}}
{{- end }}
- {name: BURROW_BACKUPS_CRON, value: {{ .Values.backups.cron | quote }}}
- {name: BURROW_BACKUPS_MAX_KEEP, value: {{ .Values.backups.maxKeep | quote }}}
{{- if .Values.smtp.host }}
- {name: BURROW_SMTP_HOST, value: {{ .Values.smtp.host | quote }}}
- {name: BURROW_SMTP_PORT, value: {{ .Values.smtp.port | quote }}}
- {name: BURROW_SMTP_USERNAME, value: {{ .Values.smtp.username | quote }}}
- {name: BURROW_SMTP_TLS, value: {{ .Values.smtp.tls | quote }}}
- name: BURROW_SMTP_PASSWORD
  valueFrom:
    secretKeyRef:
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.smtp.existingSecret "key" "smtp-password") | nindent 6 }}
{{- end }}
{{- with .Values.extraEnv }}
{{ toYaml . }}
{{- end }}
{{- end }}

{{- define "burrowdb.volumeMounts" -}}
- {name: data, mountPath: /data}
{{- if .Values.hooks }}
- {name: hooks, mountPath: /pb_hooks, readOnly: true}
{{- end }}
{{- if .Values.migrations }}
- {name: migrations, mountPath: /pb_migrations, readOnly: true}
{{- end }}
{{- end }}

{{- define "burrowdb.volumes" -}}
- {name: data, emptyDir: {}}
{{- if .Values.hooks }}
- name: hooks
  configMap: {name: {{ include "burrowdb.fullname" . }}-hooks}
{{- end }}
{{- if .Values.migrations }}
- name: migrations
  configMap: {name: {{ include "burrowdb.fullname" . }}-migrations}
{{- end }}
{{- end }}

{{/* The migrate step, run as an init container by every api and worker pod: idempotent and serialized by a
PostgreSQL advisory lock, so pods that start together apply each migration once. */}}
{{- define "burrowdb.migrateInit" -}}
- name: migrate
  image: {{ include "burrowdb.image" . }}
  imagePullPolicy: {{ .Values.image.pullPolicy }}
  args: ["migrate"]
  env:
    {{- include "burrowdb.env" . | nindent 4 }}
    - {name: BURROW_ALLOW_CREATE_DATABASE, value: {{ .Values.postgres.createDatabases | quote }}}
    {{- if .Values.pgbouncer.enabled }}
    - name: BURROW_PGBOUNCER_ADMIN_URLS
      value: "{{ include "burrowdb.pgbouncerAdminURLs" . }}"
    {{- end }}
    {{- if .Values.superuser.email }}
    - {name: BURROW_SUPERUSER_EMAIL, value: {{ .Values.superuser.email | quote }}}
    - name: BURROW_SUPERUSER_PASSWORD
      valueFrom:
        secretKeyRef:
          {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.superuser.existingSecret "key" "superuser-password") | nindent 10 }}
    {{- end }}
  volumeMounts:
    {{- include "burrowdb.volumeMounts" . | nindent 4 }}
  securityContext:
    {{- include "burrowdb.containerSecurity" . | nindent 4 }}
{{- end }}

{{- define "burrowdb.pgbouncerAdminURLs" -}}
{{- $f := include "burrowdb.fullname" . -}}
{{- $urls := list -}}
{{- range $i := until (int .Values.pgbouncer.replicas) -}}
{{- $urls = append $urls (printf "postgres://%s:$(BURROW_PG_PASSWORD)@%s-pgbouncer-%d.%s-pgbouncer-headless:5432/pgbouncer?sslmode=disable" $.Values.postgres.user $f $i $f) -}}
{{- end -}}
{{ join "," $urls }}
{{- end }}

{{- define "burrowdb.containerSecurity" -}}
allowPrivilegeEscalation: false
runAsNonRoot: true
runAsUser: 10001
capabilities: {drop: [ALL]}
{{- end }}
