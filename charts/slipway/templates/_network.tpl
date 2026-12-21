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
{{- define "slipway.toRouter" }}
# mTLS tunnels to workspaces.
- to:
    - namespaceSelector:
        matchLabels: { kubernetes.io/metadata.name: ate-system }
      podSelector:
        matchLabels: { app: atenet-router }
  ports:
    - { port: 8444, protocol: TCP }
{{- end }}
