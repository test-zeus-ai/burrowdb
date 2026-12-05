{{- define "burrowdb.name" -}}{{ .Chart.Name }}{{- end }}

{{/* At most 42 characters, so every derived name stays within Kubernetes limits: "<fullname>-pgbouncer-headless"
is a Service name (63) and "<fullname>-pgbouncer" a StatefulSet name (52, for its revision label). */}}
{{- define "burrowdb.fullname" -}}
{{- if contains .Chart.Name .Release.Name }}{{ .Release.Name | trunc 42 | trimSuffix "-" }}
{{- else }}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 42 | trimSuffix "-" }}{{ end }}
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

{{/* repository:tag, or repository@digest when image.digest is set. */}}
{{- define "burrowdb.image" -}}
{{- if .Values.image.digest }}{{ .Values.image.repository }}@{{ .Values.image.digest }}
{{- else }}{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}{{ end }}
{{- end }}

{{/* IfNotPresent would keep serving a stale :latest forever, so a floating tag is always pulled. */}}
{{- define "burrowdb.pullPolicy" -}}
{{- if .Values.image.pullPolicy }}{{ .Values.image.pullPolicy }}
{{- else if and (not .Values.image.digest) (eq (.Values.image.tag | default .Chart.AppVersion) "latest") }}Always
{{- else }}IfNotPresent{{ end }}
{{- end }}

{{- define "burrowdb.secret" -}}{{ include "burrowdb.fullname" . }}{{- end }}

{{/* Secret name and key for a value that may come from an existing Secret. */}}
{{- define "burrowdb.secretRef" -}}
name: {{ .existing | default (include "burrowdb.secret" .ctx) }}
key: {{ .key }}
{{- end }}

{{/* The admin bootstrap (app role and databases) runs for the bundled PostgreSQL and whenever postgres.admin.user is set. */}}
{{- define "burrowdb.dbBootstrap" -}}
{{- if or .Values.postgres.bundled.enabled .Values.postgres.admin.user }}true{{ end }}
{{- end }}

{{- define "burrowdb.adminUser" -}}
{{- if .Values.postgres.admin.user }}{{ .Values.postgres.admin.user }}{{ else }}postgres{{ end }}
{{- end }}

{{- define "burrowdb.s3Credentials" -}}
{{- if or .Values.s3.bundled.enabled .Values.s3.accessKey .Values.s3.existingSecret }}true{{ end }}
{{- end }}

{{/*
Every secret the chart may need: key, value from values, existing Secret, generated length, and whether it is needed.
secret.yaml writes the ones that are needed and do not come from an existing Secret; the checksum annotation hashes the
inputs (never generated values), so rendering twice does not roll the pods.
*/}}
{{- define "burrowdb.secretSpecs" -}}
{{- $v := .Values -}}
- {key: postgres-password, value: {{ $v.postgres.password | quote }}, existing: {{ $v.postgres.existingSecret | quote }}, len: 32, needed: true, what: "postgres.password"}
- {key: postgres-admin-password, value: {{ $v.postgres.admin.password | quote }}, existing: {{ $v.postgres.admin.existingSecret | quote }}, len: 32, needed: {{ include "burrowdb.dbBootstrap" . | eq "true" }}, what: "postgres.admin.password"}
- {key: encryption-key, value: {{ $v.encryptionKey | quote }}, existing: {{ $v.encryptionKeyExistingSecret | quote }}, len: 32, needed: true, what: "encryptionKey"}
- {key: superuser-password, value: {{ $v.superuser.password | quote }}, existing: {{ $v.superuser.existingSecret | quote }}, len: 24, needed: {{ not (empty $v.superuser.email) }}, what: "superuser.password"}
- {key: s3-access-key, value: {{ $v.s3.accessKey | quote }}, existing: {{ $v.s3.existingSecret | quote }}, len: 20, needed: {{ include "burrowdb.s3Credentials" . | eq "true" }}, what: "s3.accessKey"}
- {key: s3-secret, value: {{ $v.s3.secret | quote }}, existing: {{ $v.s3.existingSecret | quote }}, len: 40, needed: {{ include "burrowdb.s3Credentials" . | eq "true" }}, what: "s3.secret"}
- {key: smtp-password, value: {{ $v.smtp.password | quote }}, existing: {{ $v.smtp.existingSecret | quote }}, len: 0, needed: {{ not (empty $v.smtp.password) }}, what: "smtp.password"}
{{- end }}

{{- define "burrowdb.secretChecksum" -}}
{{- include "burrowdb.secretSpecs" . | sha256sum }}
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
      {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.encryptionKeyExistingSecret "key" "encryption-key") | nindent 6 }}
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
{{- if include "burrowdb.s3Credentials" . }}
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
{{- /* Scheduled backups only where they survive a restart: on S3. Without it they would land in the pod's emptyDir. */}}
{{- with .Values.backups.cron }}
- {name: BURROW_BACKUPS_CRON, value: {{ . | quote }}}
{{- end }}
{{- end }}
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

{{/* /data holds pb_data (local files only when S3 is off) and the backup temp dir; /tmp is the Go temp dir. The root
filesystem stays read-only. */}}
{{- define "burrowdb.volumeMounts" -}}
- {name: data, mountPath: /data}
- {name: tmp, mountPath: /tmp}
{{- if .Values.hooks }}
- {name: hooks, mountPath: /pb_hooks, readOnly: true}
{{- end }}
{{- if .Values.migrations }}
- {name: migrations, mountPath: /pb_migrations, readOnly: true}
{{- end }}
{{- end }}

{{- define "burrowdb.volumes" -}}
- {name: data, emptyDir: {}}
- {name: tmp, emptyDir: {}}
{{- if .Values.hooks }}
- name: hooks
  configMap: {name: {{ include "burrowdb.fullname" . }}-hooks}
{{- end }}
{{- if .Values.migrations }}
- name: migrations
  configMap: {name: {{ include "burrowdb.fullname" . }}-migrations}
{{- end }}
{{- end }}

{{/*
Creates the app role (LOGIN CREATEDB, never superuser) and its two databases with pgcrypto, as the admin role, before
the migrate step. Idempotent; pods that start together may race on CREATE, so it retries. The app role then owns its
databases, which is all migrate, backups and restore need.
*/}}
{{- define "burrowdb.dbBootstrapInit" -}}
- name: db-bootstrap
  image: {{ .Values.postgres.admin.image }}
  command: ["sh", "-c"]
  args:
    - |
      set -eu
      export PGOPTIONS='-c client_min_messages=warning'
      bootstrap() {
        psql -X -q -v ON_ERROR_STOP=1 -v app_user="$APP_USER" -v app_pw="$APP_PASSWORD" \
          -v data_db="$DATA_DB" -v aux_db="$AUX_DB" -d "$ADMIN_DB" <<'SQL'
      SELECT format('CREATE ROLE %I LOGIN CREATEDB', :'app_user')
        WHERE NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = :'app_user') \gexec
      ALTER ROLE :"app_user" WITH LOGIN CREATEDB PASSWORD :'app_pw';
      SELECT format('ALTER ROLE %I NOSUPERUSER', :'app_user')
        WHERE (SELECT rolsuper FROM pg_roles WHERE rolname = :'app_user')
          AND (SELECT rolsuper FROM pg_roles WHERE rolname = current_user) \gexec
      SELECT format('GRANT %I TO current_user WITH SET TRUE', :'app_user')
        WHERE NOT pg_has_role(current_user, :'app_user', 'SET') \gexec
      SELECT format('CREATE DATABASE %I OWNER %I ENCODING ''UTF8'' LC_COLLATE ''C'' LC_CTYPE ''C'' TEMPLATE template0', d, :'app_user')
        FROM unnest(ARRAY[:'data_db', :'aux_db']) AS d
        WHERE NOT EXISTS (SELECT 1 FROM pg_database WHERE datname = d) \gexec
      SQL
        for db in "$DATA_DB" "$AUX_DB"; do
          psql -X -q -v ON_ERROR_STOP=1 -d "$db" -c 'CREATE EXTENSION IF NOT EXISTS pgcrypto'
        done
      }
      for attempt in 1 2 3 4 5; do
        if bootstrap; then echo "app role $APP_USER and its databases are ready"; exit 0; fi
        sleep "$attempt"
      done
      exit 1
  env:
    - {name: PGHOST, value: {{ include "burrowdb.postgresHost" . | quote }}}
    - {name: PGPORT, value: {{ .Values.postgres.port | quote }}}
    - {name: PGSSLMODE, value: {{ include "burrowdb.sslmode" . | quote }}}
    - {name: PGUSER, value: {{ include "burrowdb.adminUser" . | quote }}}
    - name: PGPASSWORD
      valueFrom:
        secretKeyRef:
          {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.postgres.admin.existingSecret "key" "postgres-admin-password") | nindent 10 }}
    - {name: ADMIN_DB, value: {{ .Values.postgres.admin.database | quote }}}
    - {name: APP_USER, value: {{ .Values.postgres.user | quote }}}
    - name: APP_PASSWORD
      valueFrom:
        secretKeyRef:
          {{- include "burrowdb.secretRef" (dict "ctx" . "existing" .Values.postgres.existingSecret "key" "postgres-password") | nindent 10 }}
    - {name: DATA_DB, value: {{ .Values.postgres.dataDB | quote }}}
    - {name: AUX_DB, value: {{ .Values.postgres.auxDB | quote }}}
  volumeMounts:
    - {name: tmp, mountPath: /tmp}
  securityContext:
    {{- include "burrowdb.containerSecurity" . | nindent 4 }}
{{- end }}

{{/* The migrate step, run as an init container by every api and worker pod: idempotent and serialized by a
PostgreSQL advisory lock, so pods that start together apply each migration once. */}}
{{- define "burrowdb.migrateInit" -}}
{{- if include "burrowdb.dbBootstrap" . }}
{{ include "burrowdb.dbBootstrapInit" . }}
{{- end }}
- name: migrate
  image: {{ include "burrowdb.image" . }}
  imagePullPolicy: {{ include "burrowdb.pullPolicy" . }}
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
readOnlyRootFilesystem: true
runAsNonRoot: true
runAsUser: 10001
runAsGroup: 10001
capabilities: {drop: [ALL]}
{{- end }}

{{/* Spread replicas of one component over nodes (and zones) when the scheduler can; never blocks scheduling. */}}
{{- define "burrowdb.spread" -}}
{{- if .ctx.Values.topologySpread }}
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels: {{- include "burrowdb.selector" . | nindent 8 }}
  - maxSkew: 1
    topologyKey: topology.kubernetes.io/zone
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels: {{- include "burrowdb.selector" . | nindent 8 }}
{{- end }}
{{- end }}
