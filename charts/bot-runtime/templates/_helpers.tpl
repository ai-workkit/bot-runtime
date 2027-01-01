{{- define "bot-runtime.labels" -}}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{- /* 태그에서 커밋 12자를 꺼냄. 워커와 게시기의 빌드 id */ -}}
{{- define "bot-runtime.build" -}}
{{- regexFind "[0-9a-f]{12}" . -}}
{{- end -}}

{{- define "bot-runtime.databaseEnv" -}}
- {name: PGHOST, value: {{ .root.Values.database.host | quote }}}
- {name: PGPORT, value: {{ int .root.Values.database.port | quote }}}
- {name: PGDATABASE, value: {{ .root.Values.database.name | quote }}}
- {name: PGUSER, value: {{ .user }}}
- {name: PGSSLMODE, value: verify-full}
- {name: PGSSLROOTCERT, value: /etc/bot-runtime/database-ca.crt}
{{- end -}}

{{- define "bot-runtime.temporalEnv" -}}
- {name: TEMPORAL_ADDRESS, value: {{ .Values.temporal.address | quote }}}
- {name: TEMPORAL_NAMESPACE, value: {{ .Values.temporal.namespace | quote }}}
- {name: TEMPORAL_TLS_SERVER_CA_CERT_PATH, value: /etc/bot-runtime/temporal/ca.crt}
- {name: TEMPORAL_TLS_CLIENT_CERT_PATH, value: /etc/bot-runtime/temporal/tls.crt}
- {name: TEMPORAL_TLS_CLIENT_KEY_PATH, value: /etc/bot-runtime/temporal/tls.key}
- {name: TEMPORAL_TLS_SERVER_NAME, value: {{ .Values.temporal.serverName | quote }}}
- {name: TEMPORAL_CODEC_KEYRING_FILE, value: /etc/bot-runtime/keyring.json}
{{- end -}}

{{- /* Temporal에 접속하는 역할이 붙일 파일. 인자는 (루트, TLS Secret 이름) */ -}}
{{- define "bot-runtime.temporalFiles" -}}
{{- $keyring := (index . 0).Values.codecKeyring -}}
{{- $tls := index . 1 -}}
- {secret: {{ $keyring.name | quote }}, key: {{ $keyring.key | quote }}, path: keyring.json}
- {secret: {{ $tls | quote }}, key: ca.crt, path: temporal/ca.crt}
- {secret: {{ $tls | quote }}, key: tls.crt, path: temporal/tls.crt}
- {secret: {{ $tls | quote }}, key: tls.key, path: temporal/tls.key}
{{- end -}}

{{- define "bot-runtime.databaseFiles" -}}
{{- $ca := (index . 0).Values.database.caSecret -}}
{{- $password := index . 1 -}}
- {secret: {{ $ca.name | quote }}, key: {{ $ca.key | quote }}, path: database-ca.crt}
{{- with $password }}
- {secret: {{ .name | quote }}, key: {{ .key | quote }}, path: database-password}
{{- end }}
{{- end -}}

{{- define "bot-runtime.otlpEnv" -}}
- {name: OTEL_EXPORTER_OTLP_TRACES_ENDPOINT, value: {{ .Values.otlp.tracesURL | quote }}}
- {name: OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE, value: /etc/bot-runtime/otlp-ca.crt}
{{- with .Values.otlp.environment }}
- {name: LANGFUSE_TRACING_ENVIRONMENT, value: {{ . | quote }}}
{{- end }}
{{- end -}}

{{- define "bot-runtime.claimEnv" -}}
{{- with .Values.claimS3 -}}
{{- if eq .dispatcherAccount.name .workerAccount.name }}{{ fail "claimS3: dispatcherAccount와 workerAccount의 Secret이 같음. 워커가 쓰고 지우는 권한을 받게 됨" }}{{ end -}}
- {name: CLAIM_S3_ENDPOINT, value: {{ .endpoint | quote }}}
- {name: CLAIM_S3_BUCKET, value: {{ .bucket | quote }}}
{{- with .region }}
- {name: CLAIM_S3_REGION, value: {{ . | quote }}}
{{- end }}
- {name: CLAIM_S3_ACCESS_KEY_FILE, value: /etc/bot-runtime/claim-s3/access-key}
- {name: CLAIM_S3_SECRET_KEY_FILE, value: /etc/bot-runtime/claim-s3/secret-key}
{{- end -}}
{{- end -}}

{{- /* 인자는 그 역할의 계정. dispatcherAccount나 workerAccount */ -}}
{{- define "bot-runtime.claimFiles" -}}
- {secret: {{ .name | quote }}, key: {{ .accessKey | quote }}, path: claim-s3/access-key}
- {secret: {{ .name | quote }}, key: {{ .secretKey | quote }}, path: claim-s3/secret-key}
{{- end -}}

{{- define "bot-runtime.egressEnv" -}}
{{- /* gRPC도 HTTPS_PROXY를 따르므로 Temporal의 호스트를 뺀다 */ -}}
{{- $noProxy := printf "%s,%s" .root.Values.noProxy (regexReplaceAll ":[0-9]+$" .root.Values.temporal.address "") -}}
{{- with .root.Values.otlp.tracesURL }}{{- $noProxy = printf "%s,%s" $noProxy (urlParse .).hostname }}{{- end -}}
{{- if .claims }}{{- $noProxy = printf "%s,%s" $noProxy (urlParse .root.Values.claimS3.endpoint).hostname }}{{- end -}}
- {name: EGRESS_ALLOW, value: {{ join "," .egress.allow | quote }}}
- {name: HTTPS_PROXY, value: {{ .egress.proxy | quote }}}
- {name: NO_PROXY, value: {{ $noProxy | quote }}}
{{- end -}}

{{- /*
Deployment 하나. root, name, command, env(문자열), files(목록)는 필수.
files의 secret이 없는 항목은 이 차트의 ConfigMap에서 읽음. 역할의 파드에는 여기에 적은 키만 붙음
*/ -}}
{{- define "bot-runtime.deployment" -}}
{{- $root := .root -}}
{{- $labels := merge (dict) (.labels | default dict) (include "bot-runtime.labels" . | fromYaml) -}}
apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{ .fullname | default .name }}
  namespace: {{ $root.Release.Namespace }}
  labels: {{- toYaml $labels | nindent 4 }}
spec:
  replicas: {{ int (.replicas | default 1) }}
  strategy: {{- toYaml (.strategy | default (dict "type" "RollingUpdate" "rollingUpdate" (dict "maxSurge" 1 "maxUnavailable" 0))) | nindent 4 }}
  # Temporal과 DB에 닿지 못한 프로세스는 이 안에 끝남. 지표 주소는 그보다 먼저 열림
  minReadySeconds: 10
  selector:
    matchLabels: {{- toYaml $labels | nindent 6 }}
  template:
    metadata:
      labels: {{- toYaml (merge (dict) $labels (.podLabels | default dict)) | nindent 8 }}
      annotations:
        checksum/config: {{ include (print $root.Template.BasePath "/configmap.yaml") $root | sha256sum }}
    spec:
      automountServiceAccountToken: false
      enableServiceLinks: false
      terminationGracePeriodSeconds: {{ .grace | default 30 }}
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: {{ .name }}
          image: {{ printf "%s:%s" $root.Values.image.repository (.tag | default $root.Values.image.tag) | quote }}
          command: {{- toJson .command | nindent 12 }}
          env: {{- .env | trim | nindent 12 }}
          ports:
            {{- if .http }}
            - {name: http, containerPort: 8080}
            {{- end }}
            {{- if .metrics }}
            - {name: metrics, containerPort: 9090}
            {{- end }}
          readinessProbe: {{- toYaml .probe | nindent 12 }}
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
          resources: {{- toYaml .resources | nindent 12 }}
          volumeMounts:
            - {name: files, mountPath: /etc/bot-runtime, readOnly: true}
      volumes:
        - name: files
          projected:
            defaultMode: 0440
            sources:
              {{- range .files }}
              {{- if .secret }}
              - secret: {name: {{ .secret | quote }}, items: [{key: {{ .key | quote }}, path: {{ .path | quote }}}]}
              {{- else }}
              - configMap: {name: bot-runtime, items: [{key: {{ .path | quote }}, path: {{ .path | quote }}}]}
              {{- end }}
              {{- end }}
{{- end -}}
