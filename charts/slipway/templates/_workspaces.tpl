{{/* Files workspaces are made from (files/workspaces), with the CAPITALS filled in. */}}
{{- define "slipway.fill" -}}
{{- .text
  | replace "CREDENTIAL_HOST" (printf "%s.quark8s.internal" .root.Values.team)
  | replace "BEDROCK_PROXY_HOST" (printf "bedrock-proxy.%s.svc.cluster.local" .root.Release.Namespace)
  | replace "BEDROCK_REGION" .root.Values.bedrock.region -}}
{{- end }}

{{/*
ActorTemplate of persona .persona. Its name ends in a number: the image version as MAJOR*10000+MINOR*100+PATCH (0 without
one), then five digits of the template's checksum. Templates are immutable in Substrate, so every change needs a new name.
The gateway reads the version back from it (services/workspace-gateway/changelog.go imageOf).
*/}}
{{- define "slipway.workspaceTemplate" -}}
{{- $w := .root.Values.workspaces -}}
{{- $i := index $w.images (index $w.personas .persona) -}}
{{- $image := printf "%s:%s" $i.repository ($i.tag | default $w.version) -}}
{{- if $i.digest }}{{ $image = printf "%s@%s" $i.repository $i.digest }}{{ end -}}
{{- $body := .root.Files.Get "files/workspaces/template.yaml"
  | replace "WORKSPACE_IMAGE" $image
  | replace "CPU_MILLICORES" (printf "%d" (int64 $w.cpuMillicores))
  | replace "MEMORY_BYTES" (printf "%d" (int64 $w.memoryBytes))
  | replace "ATESPACE" (printf "%s-u-x" .root.Values.team) -}}
{{- $n := 0 -}}
{{- if $w.version -}}
{{- $v := splitList "." $w.version -}}
{{- $n = add (mul (index $v 0 | int) 10000) (mul (index $v 1 | int) 100) (index $v 2 | int) -}}
{{- end -}}
{{- $sum := mod (int64 (printf "0x%s" (toJson (fromYaml $body) | sha256sum | trunc 12))) 100000 -}}
{{- $body | replace "TEMPLATE_NAME" (printf "workspace-%s-v%d%05d" .persona $n $sum) -}}
{{- end }}
