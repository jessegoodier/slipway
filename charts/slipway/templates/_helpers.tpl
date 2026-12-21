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

{{/* Substrate's identities. router-client: this pod's client certificate for atenet-router, and the CA of Substrate's servers. */}}
{{- define "slipway.routerVolume" -}}
- name: router-client
  projected:
    sources:
      - podCertificate:
          signerName: podidentity.podcert.ate.dev/identity
          keyType: ECDSAP256
          credentialBundlePath: credential-bundle.pem
      - clusterTrustBundle:
          signerName: servicedns.podcert.ate.dev/identity
          labelSelector:
            matchLabels:
              podcert.ate.dev/canarying: live
          path: router-ca.pem
{{- end }}

{{/* What the schema can't say. */}}
{{- define "slipway.validate" -}}
{{- $v := .Values -}}
{{- if ne .Release.Namespace (printf "slipway-%s" $v.team) -}}
{{- fail (printf "install team %s in namespace slipway-%s, not %s: Substrate knows its services by that name" $v.team $v.team .Release.Namespace) -}}
{{- end -}}
{{- if and $v.oidc.enforceIdToken (not $v.oidc.issuerUrl) -}}
{{- fail "set oidc.issuerUrl" -}}
{{- end -}}
{{- if $v.oauth2Proxy.enabled -}}
{{- if not (and $v.oidc.issuerUrl $v.hostname $v.oidc.allowedGroups) -}}
{{- fail "set hostname, oidc.issuerUrl and oidc.allowedGroups: without groups, everyone the issuer knows could sign in" -}}
{{- end -}}
{{- end -}}
{{- if and (ne $v.route.type "none") (not $v.network.routeFrom) -}}
{{- fail "set network.routeFrom to your Gateway's or Ingress controller's pods: nothing else may reach oauth2-proxy" -}}
{{- end -}}
{{- if not $v.adminGroups -}}
{{- fail "set adminGroups" -}}
{{- end -}}
{{- if not $v.postgres.bundled -}}
{{- if not (and $v.postgres.external.host $v.postgres.external.cidrs) -}}
{{- fail "postgres.bundled is false: set postgres.external.host and .cidrs" -}}
{{- end -}}
{{- end -}}
{{- if and $v.ssh.enabled (not $v.ssh.host) -}}
{{- fail "ssh.enabled: set ssh.host" -}}
{{- end -}}
{{- $personas := $v.workspaces.personas -}}
{{- if not (hasKey $personas $v.workspaces.defaultPersona) -}}
{{- fail "workspaces.defaultPersona is not in workspaces.personas" -}}
{{- end -}}
{{- range $v.personaGroups -}}
{{- if not (hasKey $personas .persona) -}}
{{- fail (printf "personaGroups: no persona %s in workspaces.personas" .persona) -}}
{{- end -}}
{{- end -}}
{{- range $p, $image := $personas -}}
{{- if not (hasKey $v.workspaces.images $image) -}}
{{- fail (printf "workspaces.personas.%s: no image %s in workspaces.images" $p $image) -}}
{{- end -}}
{{- end -}}
{{- end }}
