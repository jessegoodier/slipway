{{/* The team, from the namespace: both releases must be in slipway-<team>. */}}
{{- define "bedrock.team" -}}
{{- $team := trimPrefix "slipway-" .Release.Namespace -}}
{{- if or (eq $team .Release.Namespace) (not (regexMatch "^[a-z0-9]{1,12}$" $team)) -}}
{{- fail (printf "install this next to a team's slipway release, in slipway-<team>, not %s" .Release.Namespace) -}}
{{- end -}}
{{- $team -}}
{{- end }}

{{- define "bedrock.validate" -}}
{{- $v := .Values -}}
{{- if not $v.modelProfiles -}}
{{- fail "set modelProfiles: without an application inference profile no model is allowed" -}}
{{- end -}}
{{- range $family, $arn := $v.modelProfiles -}}
{{- if not (regexMatch "^arn:[a-z-]+:bedrock:[a-z0-9-]+:[0-9]{12}:application-inference-profile/" $arn) -}}
{{- fail (printf "modelProfiles.%s: %s is not an application inference profile" $family $arn) -}}
{{- end -}}
{{- end -}}
{{- if not $v.invokerRoleArn -}}
{{- fail "set invokerRoleArn" -}}
{{- end -}}
{{- if and (eq $v.credentials.type "webIdentity") (not $v.serviceAccount.annotations) -}}
{{- fail "credentials.type webIdentity: set serviceAccount.annotations" -}}
{{- end -}}
{{- if and (not $v.postgres.bundled) (not (and $v.postgres.external.host $v.postgres.external.cidrs)) -}}
{{- fail "postgres.bundled is false: set postgres.external.host and .cidrs" -}}
{{- end -}}
{{- end }}
