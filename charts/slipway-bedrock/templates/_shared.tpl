{{/* Copied from charts/slipway/templates/_helpers.tpl and _network.tpl; scripts/chart_test.py checks that they agree. */}}
{{/* Image of component .name: images.<name>.repository, or image.registry/<name>; then its digest, tag or appVersion. */}}
{{- define "slipway.image" -}}
{{- $v := .root.Values -}}
{{- $i := index $v.images .name | default dict -}}
{{- $i.repository | default (printf "%s/%s" $v.image.registry .name) -}}
:{{ $i.tag | default .root.Chart.AppVersion }}
{{- with $i.digest }}@{{ . }}{{ end -}}
{{- end }}

{{- define "slipway.labels" -}}
app: {{ .name }}
app.kubernetes.io/name: {{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | quote }}
helm.sh/chart: {{ .root.Chart.Name }}-{{ .root.Chart.Version }}
{{- end }}

{{/* Pod settings every stateless Deployment shares. Never on the gVisor workers; spread over nodes when there are several. */}}
{{- define "slipway.pod" -}}
automountServiceAccountToken: false
{{- with .root.Values.image.pullSecrets }}
imagePullSecrets:
  {{- range . }}
  - name: {{ . }}
  {{- end }}
{{- end }}
affinity:
  nodeAffinity:
    requiredDuringSchedulingIgnoredDuringExecution:
      nodeSelectorTerms:
        - matchExpressions:
            - { key: ate.dev/sandboxClass, operator: DoesNotExist }
  {{- with .beside }}
  podAffinity: # on the node of the pod it shares a volume with
    requiredDuringSchedulingIgnoredDuringExecution:
      - topologyKey: kubernetes.io/hostname
        labelSelector:
          matchLabels:
            app: {{ . }}
  {{- end }}
topologySpreadConstraints:
  - maxSkew: 1
    topologyKey: kubernetes.io/hostname
    whenUnsatisfiable: ScheduleAnyway
    labelSelector:
      matchLabels:
        app: {{ .name }}
{{- end }}

{{- define "slipway.podSecurity" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "slipway.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end }}

{{/* Database connection of login .login (a key of postgres.users), as libpq's environment variables. */}}
{{- define "slipway.dbEnv" -}}
{{- $pg := .root.Values.postgres -}}
- name: PGHOST
  value: {{ $pg.bundled | ternary "postgres" $pg.external.host }}
- name: PGPORT
  value: {{ $pg.bundled | ternary 5432 $pg.external.port | quote }}
- name: PGDATABASE
  value: {{ $pg.database }}
- name: PGUSER
  value: {{ index $pg.users .login }}
- name: PGPASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ $pg.existingSecret }}
      key: {{ .login }}-password
{{- if $pg.bundled }}
- name: PGSSLMODE # never leaves the namespace
  value: disable
{{- else }}
- name: PGSSLMODE
  value: verify-full
- name: PGSSLROOTCERT
  value: {{ if $pg.external.caConfigMap }}/var/run/postgres-ca/ca.crt{{ else }}system{{ end }}
{{- end }}
{{- end }}

{{- define "slipway.dbMount" -}}
{{- if and (not .Values.postgres.bundled) .Values.postgres.external.caConfigMap }}
- name: postgres-ca
  mountPath: /var/run/postgres-ca
  readOnly: true
{{- end }}
{{- end }}

{{- define "slipway.dbVolume" -}}
{{- if and (not .Values.postgres.bundled) .Values.postgres.external.caConfigMap }}
- name: postgres-ca
  configMap:
    name: {{ .Values.postgres.external.caConfigMap }}
{{- end }}
{{- end }}

{{/* Egress rules several NetworkPolicies share. */}}
{{- define "slipway.publicHTTPS" }}
# Public HTTPS only: no private, CGNAT, link-local (cloud metadata), loopback, multicast or reserved addresses.
- to:
    - ipBlock:
        cidr: 0.0.0.0/0
        except: [0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4]
  ports:
    - { port: 443, protocol: TCP }
{{- end }}
{{- define "slipway.toPostgres" }}
{{- if .Values.postgres.bundled }}
- to:
    - podSelector:
        matchLabels: { app: postgres }
  ports:
    - { port: 5432, protocol: TCP }
{{- else }}
- to:
    {{- range .Values.postgres.external.cidrs }}
    - ipBlock: { cidr: {{ . }} }
    {{- end }}
  ports:
    - { port: {{ .Values.postgres.external.port }}, protocol: TCP }
{{- end }}
{{- end }}
