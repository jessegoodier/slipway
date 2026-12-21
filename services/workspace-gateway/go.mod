module workspace-gateway

go 1.27.4

require (
	github.com/coreos/go-oidc/v3 v3.22.0
	github.com/go-jose/go-jose/v4 v4.1.9
	github.com/jackc/pgx/v5 v5.13.0
	go.ate.dev/substrate v1.1.0
	golang.org/x/crypto v0.62.0
	golang.org/x/net v0.65.0
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
	rsc.io/qr v0.2.0
	shared v0.0.0
	sigs.k8s.io/yaml v1.6.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	go.yaml.in/yaml/v2 v2.4.4 // indirect
	golang.org/x/oauth2 v0.37.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	google.golang.org/genproto/googleapis/rpc v0.0.0-20261019180522-ce908d29299b // indirect
)

replace shared => ../shared
