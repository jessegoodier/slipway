# Architecture deep dive

How quark8s fits together on any cluster, with what AWS adds marked as such. Each team is one release of
[charts/slipway](../charts/slipway/values.yaml) in namespace `slipway-<team>`; everything in `ate-system` is shared
([multi-team-helm.md](multi-team-helm.md)). The [README](../README.md) has the high-level overview, each
component's README covers implementation details, and the [roadmap](../ROADMAP.md) covers what comes next.

## Components

```mermaid
flowchart LR
    subgraph Users
        Browser["Browser"]
    end

    Edge["Gateway or Ingress controller"]

    subgraph Team["One team · slipway-&lt;team&gt;"]
        SSO["oauth2-proxy · OIDC"]
        GW["workspace-gateway"]
        SSHGW["ssh-gateway"]
        Cred["github-credential-provider"]
        DB[("PostgreSQL<br/>users, workspaces, sealed tokens, spend")]
        FinOps["bedrock-finops-proxy<br/>(slipway-bedrock add-on)"]
    end

    subgraph Substrate["ate-system · Agent Substrate"]
        Router["atenet-router"]
        Egress["atenet-egress"]
        API["ate-api-server / controller / IdP"]
    end

    subgraph Actor["Workspace actor · gVisor · atespace &lt;team&gt;-u-&lt;id&gt;"]
        Web["workspace-web :8080"]
        Orchestrator["Quark :8082, T3 Code :8083 or Paperclip :8084 · loopback"]
        Editor["VSCodium Web · loopback :8787"]
        Pair["workspace-pairing :8081"]
        SSHD["sshd :2222"]
    end

    State[("PostgreSQL · Substrate state")]
    S3[("S3-compatible storage<br/>snapshots")]
    Bedrock["Amazon Bedrock · application<br/>inference profiles, prompt logs"]

    Browser --> Edge --> SSO --> GW
    GW --> Router
    SSHClient["ssh"] --> SSHGW --> Router
    Router --> Web & Pair
    Web --> Orchestrator & Editor
    Pair --> SSHD
    Actor --> Egress
    Egress --> FinOps --> Bedrock
    Egress <--> Cred
    GW --> API
    GW & FinOps & Cred & SSHGW --> DB
    API --> State & S3
```

Also in the cluster: Prometheus/Grafana (`k8s/platform/monitoring`, `just monitoring`). Admins see usage on `/quark8s/admin/resources`. The landing page (`website/`) is served behind the same edge.

| Component                  | Role                                                                                        | Docs                                                       |
| -------------------------- | ------------------------------------------------------------------------------------------- | ---------------------------------------------------------- |
| workspace-gateway          | SSO identity → workspace, reverse proxy, onboarding, admin pages, idle and eviction suspend | [README](../services/workspace-gateway/README.md)          |
| bedrock-finops-proxy       | Verifies the actor JWT, enforces daily quotas, meters spend, signs Bedrock calls            | [README](../services/bedrock-finops-proxy/README.md)       |
| github-credential-provider | Substrate CredentialProvider: GitHub App user token and Bob key for egress injection        | [README](../services/github-credential-provider/README.md) |
| Agent Substrate            | Actors, router, egress gateway, snapshots                                                   | [k8s/substrate](../k8s/substrate/README.md)                |
| Workspace images           | `base` and `sre` images, personas                                                        | [images](../images/README.md)                              |

## Browser request path

oauth2-proxy sets `X-Forwarded-Email`; the gateway trusts only that header, and checks it two ways: its NetworkPolicy
admits only oauth2-proxy, and oauth2-proxy also forwards the user's OIDC ID token (`Authorization: Bearer`), whose
signature, audience, email and groups the gateway verifies (`idtoken.go`, `oidc.enforceIdToken`, on by default;
[id-token-enforcement.md](id-token-enforcement.md)).
For Paperclip, workspace-web checks the browser origin for writes and WebSockets before substituting
the loopback Host and Origin. Paperclip runs in local trusted mode. Its embedded PostgreSQL listener
is private to the workspace. Only aggregate activity and the next deadline cross the idle probe boundary.

The gateway strips SSO cookies and tokens, `Authorization` included, before forwarding. Quark has no login or pairing of its own: oauth2-proxy and the gateway are the only auth.

```mermaid
sequenceDiagram
    participant B as Browser
    participant O as oauth2-proxy
    participant G as workspace-gateway
    participant D as PostgreSQL
    participant R as atenet-router
    participant A as Actor (workspace-web)

    B->>O: HTTPS / WebSocket
    O->>O: OIDC SSO session
    O->>G: request + X-Forwarded-Email / Groups
    G->>D: email → workspace (cached 10 s)
    alt no ready workspace
        G-->>B: redirect /quark8s/settings
    else ws_status = updating
        G-->>B: 503 status page, Retry-After 5
    else ready
        G->>R: TLS (pod SPIFFE cert) CONNECT actor:8080
        R->>A: resume if suspended
        R-->>G: 503/504 while resuming
        G->>R: retry up to RESUME_WAIT (90 s)
        A-->>B: Selected orchestrator or VSCodium UI / WebSocket
    end
```

## Model calls (Bedrock)

Each workspace stores its orchestrator, tool persona and Bedrock grant separately. The gateway composes an
immutable template from the persona image and a variant prefix (`t3-` or `paperclip-` when selected, followed by `br-` for Bedrock).
The workspace web proxy forwards `/` to the selected app and `/code/` to VSCodium. A switch takes the same
update lock as an image upgrade, suspends the actor, repoints it and records the new app on success.
The next open cold-boots with the same durable home.

With the slipway-bedrock add-on, only membership in `bedrock.groups` at creation enables the Claude Code settings and
`charts/slipway/files/workspaces/egress-rules-bedrock.yaml`. The sandbox holds a placeholder bearer token; the egress gateway swaps it for a short-lived actor JWT.

```mermaid
sequenceDiagram
    participant C as Claude Code
    participant E as atenet-egress
    participant F as bedrock-finops-proxy
    participant Q as PostgreSQL
    participant B as Bedrock (app inference profile)

    C->>E: Authorization: Bearer placeholder
    E->>F: Authorization: actor JWT (aud bedrock-proxy)
    F->>F: verify JWT via Substrate IdP JWKS, team and user from the atespace
    F->>Q: check daily quota, mark in flight
    F->>B: SigV4 as per-user invoker session
    B-->>F: stream
    F->>Q: record tokens and cost
    F-->>C: stream
```

Every model goes through a tagged application inference profile; see [AGENTS.md](../AGENTS.md) for adding one.
Prompt logs go to S3 if `promptLogBucket` is set. The gateway's idle controller reads the proxy's activity table to tell whether agents are busy.

## GitHub, Bob and Kiro credentials

git, `gh` and Bob send placeholder credentials. The egress gateway MITMs `github.com`, `api.github.com` and
`api.us-east.bob.ibm.com` (`charts/slipway/files/workspaces/egress-policy.yaml`) and asks the credential provider for the real header.
The URI names the team's provider (`<team>.quark8s.internal`) but never a user: the provider takes the user from the actor's
SPIFFE ID, and refuses actors of other teams.

```mermaid
sequenceDiagram
    participant W as git / gh / bob
    participant E as atenet-egress
    participant P as github-credential-provider
    participant D as PostgreSQL
    participant H as github.com / Bob API

    W->>E: Authorization: placeholder
    E->>P: FetchSecret(uri, actor SPIFFE ID) over mTLS
    P->>D: load, decrypt, refresh token if needed
    P-->>E: header value (or NotFound → 403)
    E->>H: request with the user's token
```

Users connect GitHub at `/quark8s/github/connect` (callback `/github/callback`, the URL registered on the GitHub
App) and save a Bob key on `/quark8s/settings`.

Kiro API keys, saved on the same page, work the same way with one difference: the egress gateway replaces a header
whatever it holds, and many users sign in with `kiro-cli login` instead. So the Kiro rule
(`charts/slipway/files/workspaces/egress-rules-kiro-api-key.yaml`) is only in the egress policy of a user who saved a key. The gateway
adds it to each of their workspaces when the key is saved or a workspace is created, and takes it out when the key is
removed. In the workspace, the `kiro-cli` wrapper sends `KIRO_API_KEY=ksk_placeholder` only when a probe shows the key
is put in, so kiro-cli's own sign-in is untouched otherwise.

All other egress is TLS passthrough by SNI, with private, link-local
and cluster ranges blocked by the atenet-egress NetworkPolicy (`k8s/platform/network-policy/atenet-egress.yaml`).

## Native apps

No path in today: app pairing is off (`APP_WORKSPACE_HOST` unset on the gateway).

## SSH

`ssh-gateway` (`services/workspace-gateway/ssh_gateway.go`, the gateway's image run as `workspace-gateway ssh`) is a jump host
without a shell. A user puts this in `~/.ssh/config` once; the settings page shows it filled in:

```
Host *.quark8s
  User dev
  ProxyJump jane-doe@<ssh host>:<port>
```

`ssh workspace.quark8s` is then their main workspace and `ssh <name>.quark8s` an extra one, several at once if they like. The
names aren't in DNS: the SSH gateway looks them up under the signed-in user. It reaches sshd through atenet-router (which
resumes a paused workspace) and workspace-pairing's `/tcp/2222` WebSocket, as the router carries only HTTP. The inner session
is encrypted end to end and sshd checks the key again.

**How it is reached.** Off by default. With `ssh.enabled`, `ssh.mode` tells the settings page what to say, and `ssh.service` and
`ssh.from` decide who can connect ([install.md](install.md#ssh) has examples). On kind: `QUARK8S_SSH` in `.env`, then
`just kind-up` and `just kind-ssh`.

| Mode        | Typical exposure                                    | kind                              |
| ----------- | --------------------------------------------------- | --------------------------------- |
| `public`    | internet-facing load balancer                       | every address of the machine      |
| `vpn`       | internal load balancer, from the VPN's range only   | the address of `QUARK8S_SSH_HOST` |
| `tailscale` | tailnet node (Tailscale operator)                   | the machine's tailnet address     |

**Who may use it** (`ssh_policy.go`): users in an `ADMIN_GROUPS` SSO group. The Groups page can disable SSH for
people or groups. A per-person setting takes precedence over group settings for eligible admins. Group
membership is updated on the person's next browser visit. SSH also needs an SSO visit within `SSO_STALE_AFTER`
(24 h). Open connections are checked every minute and closed when any of this stops being true.

**Idle pause.** Input over SSH counts as activity, for at most 8 hours per connection (workspace-pairing). A key added while
a workspace sleeps is pushed within about a minute of its waking.

**Trust.** The SSH gateway's certificate lets it tunnel to any workspace, so it can't manage workspaces (no ate-api), decrypt
anything (no encryption key) or write to the database.

## Workspace lifecycle

```mermaid
stateDiagram-v2
    [*] --> creating: claim on /quark8s/setup
    creating --> ready: actor + egress policy created
    creating --> failed
    ready --> suspended: idle / eviction / stale SSO / just sleep
    suspended --> ready: next request (router resume) or scheduled task
    ready --> updating: own update / just team-migrate
    updating --> ready: on new template, /home/dev kept
```

- **Claim.** One workspace per email (`workspaces.cap`, counted in the claiming transaction). Persona = template
  `template-<persona>.yaml`, rendered by the chart and picked from `personaGroups` by SSO group, else the default ([personas.md](personas.md)). Admins can pick
  any persona and add extra workspaces (`<name>` actors in the same atespace, sharing the owner's quota and tokens).
- **Suspend.** Substrate never suspends on its own. The gateway's idle controller (one leader replica) sync-suspends a
  workspace when Bedrock, orchestrator activity and uptime have all been quiet for its idle timeout, and on worker eviction
  (SIGTERM, reported on `:8081/eviction`). It also hard-sleeps a workspace whose owner has had no SSO visit for
  `SSO_STALE_AFTER` (24 h). Snapshots go to the snapshot storage.
- **State.** `/home/dev` is a Substrate durable directory: repos, config and orchestrator state survive restarts, template
  migrations and `just sleep`. Image tools live under `/usr/local` and `/opt`.

## Network security

Three layers, each enough on its own for the hops that matter:

1. **NetworkPolicy, default deny.** Every namespace we run workloads in denies all ingress and egress except DNS
   (`k8s/platform/network-policy/baseline.yaml`). Each workload gets named allow rules: a team's services in
   `charts/slipway/templates/networkpolicies.yaml`, third-party charts and workspace workers in `k8s/platform/network-policy/`.
   The chart's rules name peers in the same namespace, so nothing in one team reaches another's services or database.
   A new or mislabeled pod gets nothing. Egress to the internet is HTTPS only and excludes private, CGNAT, link-local
   and reserved ranges, so it can't reach the kube API, cloud metadata or the local network. The kube API's addresses are found by
   `just platform` (`network.kubeApi`), and only pods that need it get them. Only the Bedrock proxy gets the EKS Pod Identity
   agent, when it uses it. Workspace workers can dial only atenet-egress and the kube API, so a gVisor escape
   lands in a pod with no path anywhere else. `just netpol` applies everything; `scripts/netpol-probe.py` dials
   each flow in its table from inside the real pods, for every team, and fails if any differs.
2. **Caller identity in the protocol, not the source IP.** A server that acts on a caller's say-so checks who the caller
   is cryptographically: mTLS with the caller's SPIFFE ID pinned (podidentity certificate, see the table), an actor JWT,
   an HMAC, or the OIDC ID token. NetworkPolicy is then the second layer.
3. **Encryption on the wire.** Plain HTTP hops between pods rely on the network: use a CNI that encrypts traffic between nodes, or
   a network you trust. On AWS, the m7i and r7a nodes are Nitro types that encrypt instance-to-instance traffic in the
   VPC in hardware, so pod-to-pod across nodes is encrypted even where the protocol is plain HTTP. That does not cover
   traffic through a load balancer, so the NLB re-encrypts to Envoy: browsers get the ACM wildcard certificate from the
   NLB, and the NLB speaks TLS to Envoy's `https` listener (self-signed `edge-backend-tls` from `just edge`; the NLB
   doesn't verify target certificates).

"Network" below means that encryption. The NLB and SSM rows are AWS only.

| Hop                                        | Transport                                  | Caller authenticated by                                                                                              |
| :----------------------------------------- | :----------------------------------------- | :------------------------------------------------------------------------------------------------------------------- |
| Browser → NLB                              | TLS 1.3/1.2 (ACM)                          | oauth2-proxy session (OIDC SSO)                                                                                        |
| NLB → Envoy                                | TLS (self-signed, not verified by the NLB) | none: public listener                                                                                                |
| Envoy → oauth2-proxy                       | plain HTTP (network)                         | NetworkPolicy (only Envoy reaches oauth2-proxy)                                                                      |
| oauth2-proxy → workspace-gateway           | plain HTTP (network)                         | OIDC ID token checked against `X-Forwarded-Email` (`idtoken.go`) + NetworkPolicy |
| gateway → atenet-router → actor            | mTLS                                       | podidentity cert, router allowlist                                                                                   |
| gateway → ate-api                          | TLS                                        | projected ServiceAccount token                                                                                       |
| gateway → Prometheus :9090                 | plain HTTP (network)                         | NetworkPolicy (only Grafana and the gateway; read-only metrics)                                                      |
| atenet-egress → github-credential-provider | mTLS                                       | podidentity cert pinned to atenet-egress                                                                             |
| atenet-egress → bedrock-finops-proxy       | plain HTTP (network)                         | actor JWT                                                                                                            |
| services → the team's bundled PostgreSQL   | plain (network)                            | password per service + NetworkPolicy |
| services → an external PostgreSQL          | TLS `verify-full`                          | password per service |
| ate-api-server → RDS                       | TLS `verify-full`                          | password                                                                                                             |
| operator → EKS API                         | TLS through an SSM tunnel                  | IAM twice: to start the SSM session (bastion.tf), then by the EKS API; no public endpoint                            |

Not yet covered: ate-system's egress (Substrate-managed; its ingress is default deny), and kube-system. No service
mesh: its identities would be the same `spiffe://cluster.local/ns/…/sa/…` names Substrate's signer issues, from a
second CA, and sidecars can't run inside gVisor actors anyway.

## Data

| Store | What | Owner |
| --- | --- | --- |
| The team's PostgreSQL | Users, workspaces, request log, Bedrock spend; GitHub tokens, API keys and SSH keys encrypted with the team's key | workspace-gateway owns the schema ([0001_init.sql](../services/shared/db/migrations/0001_init.sql)); each service has a login limited to what it needs ([db.go](../services/shared/db/db.go)) |
| The team's Secrets | Encryption key, database passwords, OIDC client, GitHub App, SSH host key | `just team-secrets`, or your secret tool |
| Snapshot storage | Workspaces' files and memory | Substrate |
| Substrate's PostgreSQL | Which workspace is where | Substrate |
| S3 prompt logs (Bedrock add-on) | Prompts and answers | bedrock-finops-proxy |

On AWS, data stores and keys carry `prevent_destroy`. `just sleep` saves the teams' Secrets and databases, then destroys only EKS
and the NAT gateway.
