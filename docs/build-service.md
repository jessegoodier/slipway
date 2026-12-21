# Shared build service: BuildKit and Harbor for workspaces

**Status: proposed, not built.** It was written for the earlier AWS-only layout: namespace `agent-system`, DynamoDB and KMS are
now a team's namespace, PostgreSQL and the team's encryption key ([multi-team-helm.md](multi-team-helm.md)).

This is a future goal: container image builds from workspaces, on shared builders that
are fast because they keep a warm cache and build each architecture on native hardware, pushing to an in-cluster Harbor
registry. [build-service.html](build-service.html) shows the same design as a diagram.

## Why

Every choice below is judged on three things: build performance, efficient use of resources (memory first), and
security.

**Build performance.** Builds run on native amd64 and arm64 nodes, so neither architecture is emulated (an arm64 build
under QEMU is slow, [images/README.md](../images/README.md)). Each group's builder keeps a warm cache on local NVMe, so
an unchanged step doesn't run again for anyone in the group. Harbor sits in the same cluster as the builders, so pushes,
pulls and cache imports stay inside the VPC.

**Less memory, better use of nodes.** Workspace memory is reserved, not overcommitted: 19 workspaces of 6 GiB fill each
r7a.4xlarge worker's 116 GiB (`workers` in `platform.yaml`). Builds are the spikiest memory users there are
(compilers, linkers, bundlers, package installs). Making room for them inside every workspace is expensive:

| Workspace memory limit | Workspaces per worker | Workers for 57 workspaces | Extra cost, on demand |
| --- | --- | --- | --- |
| 6 GiB (today) | 19 | 3 | (baseline) |
| 8 GiB | 14 | 5 | +2 r7a.4xlarge, ~$1,780/month |
| 10 GiB | 11 | 6 | +3 r7a.4xlarge, ~$2,670/month |

A builder pair costs ~$660 to ~$1,220 a month (see [Sizing and cost](#sizing-and-cost)) and serves a whole group,
because builds are short bursts. Workers also overcommit CPU 4.75x, so builds on them would slow every agent on the node.
On builders they don't. Harbor stores each layer once across all groups, and its proxy cache keeps base image pulls off
the NAT gateway.

**Security.** Build steps run on dedicated nodes away from workspaces and their snapshots, not in the workspace sandbox.
Each group gets its own builders, so one team can't poison another's cache. Harbor's token auth lets atenet-egress inject
the registry credential the same way it injects GitHub tokens, so **no registry credential enters the workspace**.
Harbor also scans every push, stores SBOMs and provenance next to the image, enforces tag immutability and per-group
quotas, and logs every push and pull.

## The rule

**A builder is shared only by people who already trust each other, and nothing it builds ships to production.**

BuildKit has no tenancy. Everyone who can reach a daemon shares its cache, and its cache can be poisoned (see
[Tenancy](#tenancy-why-one-builder-per-group)). So the unit of sharing is a **build group** (a team), each group gets its
own builders and its own Harbor project, and images that ship are still built in CI from reviewed code.

## Goals and non-goals

Goals:

- **Performance:** `docker buildx build --platform linux/amd64,linux/arm64 --push` from a workspace, built natively,
  with a warm cache that survives `just sleep` (registry cache in Harbor).
- **Resources:** workspaces stay at their current memory limit and density; build capacity is shared per group and
  sized for bursts; layers stored once; base images pulled once per cluster.
- **Security:** default-deny network, caller identity in the protocol, no registry or AWS credentials in the sandbox,
  scanned and attested images, per-group isolation of cache and storage.

Non-goals for the first version:

- Running the built image in the workspace (`--load`, `docker run`): actors have no container runtime. Preview
  environments are a separate design.
- Production or release builds. Those stay in GitHub Actions.
- Private dependencies fetched by `RUN` steps on the builder (see [Private dependencies](#private-dependencies)).
- Autoscaling builders to zero.

## How a user builds

Once per workspace (seeded by the image, refreshed by a helper every few hours):

```sh
workspace-build-login            # actor JWT → 12 h client certificate for this user's build group
docker buildx create --name quark8s --driver remote --platform linux/amd64 \
  --driver-opt cacert=…,cert=…,key=…,servername=build-amd64.agent-system.svc.cluster.local \
  tcp://build-amd64.agent-system.svc.cluster.local:8443
docker buildx create --name quark8s --append --driver remote --platform linux/arm64 \
  --driver-opt cacert=…,cert=…,key=…,servername=build-arm64.agent-system.svc.cluster.local \
  tcp://build-arm64.agent-system.svc.cluster.local:8443
```

Then, for every build:

```sh
docker buildx build --builder quark8s --platform linux/amd64,linux/arm64 \
  --sbom=true --provenance=mode=max \
  -t harbor.<domain>/<group>/<name>:<tag> --push .
```

buildx sends each platform to the node that matches it. Both daemons push their layers and per-platform manifests to
Harbor, and buildx then pushes the multi-arch index. That is the same result `workspace-image-build.yml` gets today with
two runners and `buildx imagetools create`. The workspace's Docker config holds only a placeholder for Harbor; the real
credential is added at egress.

## Components

```mermaid
flowchart LR
    subgraph Sandbox["workspace actor · gVisor"]
        B["buildx (remote driver)<br/>client cert, 12 h<br/>no registry credential"]
    end
    subgraph Substrate["ate-system"]
        EG["atenet-egress"]
    end
    subgraph Platform["agent-system"]
        BG["build-gateway (new)<br/>cert issuance, group → builder"]
        CP["github-credential-provider<br/>Harbor robot secret (new rule)"]
        DB[("DynamoDB users<br/>groups, build access, robot secret")]
    end
    subgraph Builders["build-system · tainted builder nodes"]
        A["buildkitd amd64 (new)<br/>NVMe cache"]
        R["buildkitd arm64 (new)<br/>NVMe cache"]
    end
    subgraph Registry["harbor · system nodes"]
        H[("Harbor (new)<br/>project per group, proxy cache,<br/>Trivy, S3 storage")]
    end
    NET["public internet<br/>apt, npm, PyPI, …"]

    B -->|1 cert request, actor JWT| EG --> BG
    BG -.->|group lookup, robot| DB
    B -->|2 mTLS, passthrough by SNI| EG -->|3| BG
    BG -->|4 mTLS| A & R
    A & R -->|5 RUN steps| NET
    A & R -->|6 layers, cache, base images| H
    B -->|7 token request, index push| EG -->|robot injected| H
    EG <-->|mTLS| CP
```

| Component | New or changed | Holds | Cannot |
| --- | --- | --- | --- |
| `build-gateway` | new service, `agent-system` | the build CA key; the client cert the builders trust; a Harbor robot that can only manage robots in build projects; KMS encrypt | reach ate-api or any actor; decrypt stored secrets |
| `buildkitd` per group and architecture | new StatefulSets, `build-system` | that group's build cache | reach the kube API, Pod Identity, IMDS, the VPC or any cluster service but Harbor |
| builder node groups | new, `builders-amd64` and `builders-arm64` | the node role (CNI) | run anything but builders: own taint, so `atelet` and workspaces stay off |
| Harbor | new, `harbor` namespace, on system nodes | images, cache, SBOMs; S3 storage; a database on the existing RDS instance | reach workspaces, ate-api or the builders |
| `github-credential-provider` | adds a Harbor robot rule | (KMS decrypt, as today) | give one user's robot to another actor |
| workspace image | adds buildx and `workspace-build-login` | a 12 h client key and cert; Harbor's short-lived bearer tokens | (unchanged otherwise: no runtime, no registry or AWS credentials) |
| workspace egress policy | adds an `http` rule for `build-gateway` and an `https` rule for Harbor | (data) | (data) |
| `workspace-gateway` | adds `/quark8s/admin/builds` and `BUILD_GROUPS` | its existing access | (unchanged) |

### Why a gateway, and why a certificate

The obvious path is the one Bedrock uses: the workspace sends a placeholder `Authorization` header and atenet-egress
swaps in an actor JWT. That doesn't work for the build connection. Substrate replaces a header only when the request
already carries it (Substrate `docs/guides/egress-credential-injection.md`), and buildx's remote driver sends no
`Authorization` header. BuildKit's API is also long-lived bidirectional gRPC streams, which is a poor fit for an HTTP
rule.

What does work with stock buildx is TLS: a `tls_passthrough` rule relays any TLS by SNI on the port the actor dialed
(Substrate `docs/guides/egress-traffic.md`), and the workspace egress policy already has `tlsPassthrough "*"`. So the
workspace makes **one** HTTP call with an actor JWT to get a short-lived client certificate, and every build connection
is then mTLS that `build-gateway` verifies. The private key is generated in the workspace and never leaves it.

`build-gateway` terminates that TLS, checks the certificate against its policy, and relays the bytes to the group's
`buildkitd` over a second mTLS connection with its own client certificate. The daemons trust only the gateway, so the
gateway is the single place that decides who builds where. It doesn't parse BuildKit's gRPC in the first version, so it
adds almost no CPU or memory to the path.

## Flow

```mermaid
sequenceDiagram
    participant W as workspace (buildx)
    participant E as atenet-egress
    participant G as build-gateway
    participant P as github-credential-provider
    participant K as buildkitd (group, arch)
    participant H as Harbor

    W->>E: POST /v1/cert (CSR, Authorization: placeholder)
    E->>G: actor JWT (aud build-gateway)
    G->>G: user, group, access; ensure the user's Harbor robot (rotated secret, KMS-encrypted on USER#id)
    G-->>W: client cert: user, group; 12 h
    W->>E: TLS, SNI build-amd64.agent-system.svc.cluster.local, client cert
    E->>G: passthrough (bytes unread)
    G->>G: verify cert, re-check access (cached 1 min), pick builder by group + SNI
    G->>K: mTLS (gateway cert), relay
    W->>K: Solve + session: context, secrets
    K->>K: RUN steps (sandboxed in the daemon's user namespace)
    K->>W: session: need a token for harbor push
    W->>E: GET /service/token (Authorization: Basic placeholder)
    E->>P: FetchSecret(harbor/robot, actor SPIFFE ID) over mTLS
    E->>H: Basic robot credentials
    H-->>W: bearer token, scoped to the group's project, ~30 min
    W-->>K: token (through the session)
    K->>H: push layers and platform manifest, export cache
    W->>E: push multi-arch index (same token flow)
    E->>H: index
```

## Security mechanisms

### Who may build: certificate issuance

`POST /v1/cert` on `build-gateway`, reached only through atenet-egress with an actor JWT. A pure policy function,
unit-tested at every boundary:

| Check | Rule | Why |
| --- | --- | --- |
| Token | actor JWT verified against the Substrate IdP JWKS, audience `build-gateway`, `sub` starts with `actor/` | the caller is a real actor, not a pod that reached the port |
| Principal | atespace is `u-<id>`, and `USER#<id>` exists with a ready workspace | only user workspaces build; team agents and anything else fail closed |
| Group | the user's stored SSO groups map to a build group in `BUILD_GROUPS` | sharing is per group, decided by SSO, not by the user |
| Access | admins only at first, the same `isAdmin` check as SSH; the Groups page can disable builds for a person or group | start narrow, like SSH gateway access |
| SSO freshness | an SSO visit within `SSO_STALE_AFTER` (24 h) | the same gate SSH uses for a long-lived credential |
| CSR | ECDSA P-256 key, no requested names or extensions honored | the gateway writes every field of the certificate itself |
| Certificate | subject = user id, build group, actor; 12 h; client-auth only | short enough that losing a snapshot doesn't matter for long |
| Kill switch | `CONFIG#builds.enabled` | one switch stops new certificates and new connections |
| Anything else | refuse | fail closed |

### Who may build: every connection

| Check | Rule | Why |
| --- | --- | --- |
| Certificate | chains to the build CA, client-auth usage, not expired | only issued certificates connect |
| Still allowed | the issuance checks re-run on connect (cached for 1 minute) | removing someone from a group takes effect within a minute, not 12 hours |
| Builder | SNI names a known architecture, and a builder exists for (group, architecture) | the user cannot pick another group's builder |
| Concurrency | at most N open connections per user and M per group | one runaway agent can't starve the group |
| Anything else | close the connection | fail closed |

### Tenancy: why one builder per group

A shared `buildkitd` is shared trust. Anyone who can submit a build to it can affect everyone else's builds:

- **Cache poisoning.** BuildKit leaves the proxy environment out of a step's cache key (`op.Meta.ProxyEnv = nil` in
  BuildKit `solver/llbsolver/ops/exec.go`), so one user can run `RUN curl … | sh` through a proxy they control and
  leave a cached layer that another user's identical step reuses. Imported registry cache (`--cache-from`) is trusted
  the same way.
- **Cache mounts are shared.** `RUN --mount=type=cache` is keyed by its ID, which defaults to the target path, so
  `/root/.cache/go-build` or `~/.npm` is one directory for everyone. `BUILDKIT_CACHE_MOUNT_NS` namespaces it, but the
  client sets it, so it's a convenience, not a boundary.
- **Build history is readable.** The daemon serves build history and its content store to every client (BuildKit
  `control/control.go`), including other users' build arguments and logs. Within a group, pass secrets with `--secret`,
  never `--build-arg`.

So: one pair of daemons and one Harbor project per group, sharing within a group is by design, and anything that ships
is built in CI. A group can be a single person when that's the right answer. Per-group daemons cost more than one shared
daemon; the trade is deliberate, and several small groups can share a node with one daemon each to keep it down.

### Containment: builder nodes

`RUN` steps are arbitrary code from a workspace, and they run as ordinary containers sharing the builder node's kernel.
The node is the boundary, so builder nodes get nothing worth stealing:

- **Own node groups, own taint** (`quark8s.dev/builder=true:NoSchedule`). `atelet` tolerates only `ate.dev/sandboxClass`
  (Substrate `manifests/ate-install/atelet.yaml`), so it never lands on a builder. It matters: `atelet`'s role can read
  and write every workspace snapshot in S3.
- **User namespace.** `buildkitd` runs with `hostUsers: false`, so it is root only inside its own user namespace
  (BuildKit `examples/kubernetes/*.userns.yaml`). Root in a step isn't root on the node.
- **No credentials in the pod.** No ServiceAccount token (`automountServiceAccountToken: false`), no Pod Identity
  association, IMDSv2 with hop limit 1 (already the node default, `imds_locked`).
- **Registry credentials come from the client,** per build, as a short-lived Harbor bearer token through BuildKit's
  session. The daemon holds none.
- **No kube API, no VPC, no cluster services** but Harbor (NetworkPolicy below).

A kernel exploit on a builder reaches the node role and that group's cache. It doesn't reach workspace snapshots, other
groups' caches, Harbor's storage or the control plane.

### Builder egress

`RUN` steps share the daemon's network, so the builder's NetworkPolicy is what every build step can reach. That
also means builds don't pass through atenet-egress: no per-actor egress policy, and no GitHub token injection.

| Destination | Allowed | Why |
| --- | --- | --- |
| Harbor | yes | push, cache, and base images through its proxy cache |
| public internet, TCP 443 | yes | package indexes and downloads |
| public internet, TCP 80 | yes | `apt` and other package mirrors still use plain HTTP; without it most Dockerfiles fail |
| cluster DNS | yes | name resolution |
| VPC, Service CIDR, IMDS, Pod Identity, link-local | no | the usual `except` list; a build step must not reach the cluster |
| `build-gateway` | ingress only | the daemons accept connections, never dial it |

### Private dependencies

The workspace's GitHub token is injected at atenet-egress, and builds don't pass through it, so a `RUN go mod download`
of a private module fails on the builder. In the first version, fetch private dependencies in the workspace (where the
token works) and `COPY` them in, or vendor them. A build-side credential path is an open question.

### Registry: Harbor

Harbor runs in the cluster (official Helm chart) on the system nodes, never on builder nodes. Storage is an S3 bucket
reached through the existing S3 gateway endpoint; its database is a separate database and login on the existing RDS
instance, so there is no database pod to size.

**Projects.** One private project per build group, created by Terraform or the gateway, with:

- **Quota:** a storage limit per group, so one group can't fill the bucket.
- **Tag immutability** for release-style tags, and a **retention policy** (keep the last N per repository, drop
  untagged), with Harbor garbage collection on a schedule.
- **Scan on push** with Trivy, and **"prevent vulnerable images from running"**: pulls of images above a chosen severity
  are refused.
- **SBOM and provenance:** `--sbom=true --provenance=mode=max` attestations are stored and shown with the image.
- **Signatures:** a cosign signature policy can be turned on per project later.

Proxy-cache projects mirror Docker Hub, `public.ecr.aws`, `ghcr.io` and `quay.io`, and `buildkitd.toml` points its
`mirrors` at them (`harbor.<domain>/dockerhub-proxy`). Every builder egresses through the one NAT gateway, so this keeps
anonymous Docker Hub pulls under its rate limit and pulls each base layer once per cluster.

**Credentials, without putting one in the workspace.** Harbor uses registry token auth: a client presents credentials to
`/service/token` and gets a short-lived bearer token scoped to the repositories and actions it asked for. That exchange
is an HTTPS request the egress gateway can rewrite, like `github.com`:

| Piece | What it does | Why |
| --- | --- | --- |
| Robot account per user | `build-gateway` creates `robot$<group>+<user>` in the group's project (push and pull on that project only) and rotates its secret on every certificate issuance | per-user attribution in Harbor's audit log; a leaked secret stops working within 12 h |
| Secret storage | KMS-encrypted on `USER#<id>`; the gateway can encrypt but not decrypt | same pattern as the GitHub token |
| Egress rule | `https` (MITM) on `harbor.<domain>`, `Authorization` replaced with `Basic ` + `ate-secret://github.quark8s.internal/harbor/robot` | the workspace sends `Basic placeholder`; the real secret never enters the sandbox |
| Credential provider | maps the actor's SPIFFE ID to its user and returns that user's robot | the URI names no user |
| What the workspace holds | Harbor bearer tokens, ~30 minutes, scoped to its group's project | handed to the daemon through BuildKit's session for the push |

BuildKit first tries the OAuth POST (secret in the body, here a placeholder that Harbor refuses) and falls back to a GET
with a `Basic` header when the POST returns 401, 404 or 405 (BuildKit `session/auth/authprovider/authprovider.go`). The
GET is the one egress rewrites. The spike has to prove this end to end (see open questions); the fallback is a
short-lived robot secret handed to the workspace by `build-gateway`.

### Platform: caller identity on every new hop

| Hop | Transport | Caller authenticated by |
| --- | --- | --- |
| actor → atenet-egress → build-gateway `:8080` (`/v1/cert`) | HTTP (Nitro) | actor JWT, audience `build-gateway` |
| actor → atenet-egress → build-gateway `:8443` | mTLS end to end (passthrough) | client certificate from the build CA |
| build-gateway → buildkitd `:1234` | mTLS | gateway client certificate; the daemon's `--tlscacert` trusts only it |
| build-gateway → Harbor API | HTTPS | a Harbor robot that can only manage robots in build projects |
| build-gateway → DynamoDB, KMS (encrypt) | HTTPS | Pod Identity role |
| atenet-egress → github-credential-provider | mTLS | podidentity cert pinned to atenet-egress (unchanged) |
| actor → atenet-egress → Harbor | HTTPS, MITM at egress | robot credentials injected at egress, then Harbor's bearer token |
| buildkitd → Harbor | HTTPS | the client's bearer token, per build |
| Harbor → S3, RDS | HTTPS, TLS `verify-full` | Pod Identity role; database password |

### Network policy

- New namespaces `build-system` and `harbor`: a `default-deny` + `allow-dns` pair each in
  `k8s/platform/network-policy/baseline.yaml`.
- `build-gateway` (`k8s/platform/build-gateway/networkpolicy.yaml`): ingress from atenet-egress pods on `:8080` and
  `:8443`; egress to the builders on `:1234`, Harbor, DynamoDB and KMS (public 443 with the usual `except` list) and the
  Pod Identity agent.
- `buildkitd` (`k8s/platform/builders/networkpolicy.yaml`): ingress from `build-gateway` only; egress per the table
  above.
- Harbor (`k8s/platform/network-policy/harbor.yaml`, third-party chart): ingress to its proxy from the builders,
  atenet-egress and `build-gateway`; egress to S3 (public 443), the RDS subnets on 5432 only, the Pod Identity agent,
  and public 443 for proxy-cache upstreams and Trivy's database. Find what it dials in the spike and note the date.
- `atenet-egress` (`k8s/platform/egress/networkpolicy.yaml`): add `build-gateway` `:8080` and `:8443`, and Harbor.
- Add them to the `netpol` recipe. `scripts/netpol-probe.py` gets rows for each allow and for the denies that matter: a
  workspace worker and any new pod to `buildkitd` and Harbor's internals; `buildkitd` to the kube API, IMDS, Pod
  Identity, ate-api, `bedrock-proxy` and a workspace; `build-gateway` and Harbor to ate-api.

### Abuse, cost and audit

- Every build connection is logged with user, group, architecture, duration and bytes; Harbor's audit log records every
  push and pull by robot (so by user). The admin page shows recent builds per group.
- Builders are always on while the cluster is awake and go away with it on `just sleep`. Harbor's storage is in S3 and
  its database in RDS, so images and cache survive.
- buildkitd's garbage collection keeps each cache within its NVMe disk; Harbor quotas, retention and GC bound storage
  per group.
- One kill switch, `CONFIG#builds.enabled`, checked on issuance and on every connection.

## What makes it fast

| Layer | Effect | Note |
| --- | --- | --- |
| Native nodes per architecture | no QEMU; arm64 builds as fast as amd64 | the biggest win for multi-arch |
| Warm local cache on NVMe | unchanged steps don't run again, for anyone in the group | one daemon per (group, architecture), so every build hits the same cache |
| Concurrent builds share work | two people building the same base at once run its steps once | BuildKit deduplicates in-flight steps |
| Registry cache in Harbor | a cold daemon (after `just sleep` or a node replacement) starts warm | `--cache-to type=registry,mode=max` exports intermediate layers too |
| In-cluster registry | pushes, pulls and cache imports stay inside the VPC, a hop from the builders | no NAT, no internet round trips |
| Proxy cache | base images pulled once per cluster, then served locally | and off Docker Hub's rate limits |
| Cache mounts | package manager caches persist between builds in the group | shared within the group by design |
| Incremental context | buildx sends only files that changed since the last build | build contexts still pass through atenet-egress; see open questions |

## Sizing and cost

One builder per node, with the NVMe instance store as the BuildKit root (RAID0 via nodeadm local storage). Nitro
instances, so traffic between nodes is encrypted in the VPC like the rest of the cluster. On-demand list prices, from:

| Per group (amd64 + arm64) | Per node | NVMe | Hourly | ~Monthly, always on |
| --- | --- | --- | --- | --- |
| m6id.2xlarge + m7gd.2xlarge | 8 vCPU, 32 GiB | 474 GB | $0.47 + $0.43 | ~$660 |
| c8id.4xlarge + c8gd.4xlarge | 16 vCPU, 32 GiB | 950 GB | $0.89 + $0.78 | ~$1,220 |

amd64 only halves it. Several small groups can share a node with one daemon each (separate caches, shared kernel).
Harbor adds its own pods (core, registry, jobservice, portal, Redis, Trivy) on the system nodes, plus S3 storage; size
them in the spike. Compare with the [Why](#why) table: raising every workspace's memory for builds costs more than a
builder pair and Harbor together, and gives no warm cache or native arm64.

## Data

| Store | What | Writer |
| --- | --- | --- |
| DynamoDB users | `CONFIG#builds` (enabled, group map overrides), per-user build disable flags, the user's Harbor robot (KMS ciphertext) | workspace-gateway admin pages; build-gateway |
| Secrets Manager | build CA key, gateway client key for the daemons, Harbor admin and database passwords, proxy-cache upstream credentials | Terraform (`prevent_destroy`) |
| S3 | Harbor blobs | Harbor; bucket by Terraform (`prevent_destroy`) |
| RDS | Harbor's database | Harbor |
| builder NVMe | local BuildKit cache | buildkitd; lost when the node goes |

## Changes to existing code

- `images/`: buildx (standalone or the Docker CLI plugin, no daemon) in `base/mise.toml`;
  `/usr/local/bin/workspace-build-login`; the entrypoint seeds the `quark8s` builder and a placeholder Harbor login.
  `images/README.md`'s "no container runtime" stays true.
- `charts/slipway/files/workspaces/egress-policy.yaml`: an `http` rule for `build-gateway.agent-system.svc.cluster.local:8080` with
  `actorJwt` audience `build-gateway`, and an `https` rule for `harbor.<domain>` replacing `Authorization` with the
  robot credential. The `:8443` connections already match `tlsPassthrough "*"`.
- `services/github-credential-provider`: the `harbor/robot` URI, mapped from the actor's SPIFFE ID to its user, with a
  test for every row of its table.
- New: `services/build-gateway` (CI `go` matrix), `k8s/platform/build-gateway/`, `k8s/platform/builders/` (StatefulSet
  per group and architecture, `buildkitd.toml` with Harbor mirrors and CA, NetworkPolicy), `k8s/platform/harbor/`
  (chart values: external database, S3 storage, internal TLS).
- `services/workspace-gateway`: `BUILD_GROUPS` (SSO group → build group, like `PERSONA_GROUPS`), build access on the
  Groups page, and `/quark8s/admin/builds` (`isAdmin`, `adminBar`, settings theme): groups, builders, recent builds, the
  kill switch.
- Terraform (`infra/terraform/envs/eks-quark8s-1`): `builders-amd64` and `builders-arm64` node groups (taint, label,
  NVMe local storage, `imds_locked`), the Harbor S3 bucket and Pod Identity role, the Harbor database and login on RDS,
  the `build-gateway` Pod Identity role (DynamoDB, KMS encrypt), secrets.
- `scripts/netpol-probe.py` rows and the `netpol` recipe in `ate.just`.

## Local kind cluster

One `buildkitd` for the host's architecture, privileged inside kind, no second architecture (on an arm64 Mac, amd64
would need QEMU and isn't offered). Harbor is optional in kind; without it builds push to `kind-registry`, and the rest
of the path (gateway, certificates, egress rule) is the same.

## Rollout

1. **Spike, nothing merged.** One amd64 `buildkitd` on a temporary tainted node, Harbor from its chart, a certificate
   issued by hand, buildx in one workspace. Prove: a 30-minute build survives the path through atenet-egress;
   `hostUsers: false` works on the AL2023 nodes; Harbor credential injection works end to end; warm-cache timings
   against GitHub Actions; atenet-egress CPU during a large context upload; Harbor's memory footprint.
2. **amd64, admins only,** one build group, one Harbor project.
3. **arm64 and multi-platform builds.**
4. **More groups,** registry cache, proxy cache, scanning policies.
5. **Later:** scale builders to zero when idle, build-side private dependencies, per-user ephemeral builders for
   untrusted groups, signature enforcement.

## Open questions

- **Trust groups.** Which SSO groups map to which build group? Is anyone's group a single person?
- **Harbor's certificate and name.** atenet-egress re-originates TLS to `harbor.<domain>` and must trust Harbor's
  serving certificate. Either a publicly trusted certificate on a name that resolves inside the cluster (CoreDNS rewrite
  or a private zone), or a way to give the egress gateway an extra CA. Builders must use the same name, so image
  references match everywhere.
- **Credential injection end to end.** Does every request to Harbor tolerate the header rewrite? The egress rule
  replaces `Authorization` on every request to that host, including bearer-token registry calls, so either Harbor
  accepts the robot's Basic credentials there too, or the rule needs to be limited to `/service/token`. If neither works,
  fall back to a short-lived robot secret in the workspace.
- **Harbor footprint and HA.** One replica of each component on the system nodes, or a dedicated small node group?
  Is Trivy on by default?
- **Running images.** Do users need to run what they build? If so, that is a preview-environment design, not this one.
- **Private dependencies.** Is "fetch in the workspace, `COPY` in" enough, or do builds need a token?
- **arm64.** EKS nodes are all amd64; arm64 images are used only for kind on arm64 Macs. Who needs it on day one?
- **Throughput through atenet-egress.** Every build context and index push passes through it (one replica by default).
  Measure in the spike; it may need more replicas or resources.
- **Idle suspend mid-build.** A build started by an agent counts as activity; one started by hand in a terminal doesn't
  (`/activity` sees Quark runs and SSH input). The idle controller could suspend the workspace and cut the build.
- **Concurrency limits.** Per-user and per-group connection caps, and `max-parallelism` per daemon.

## Alternatives considered

- **Bigger workspaces that build themselves.** Needs a container runtime in gVisor (slow and fragile) and build-peak
  memory reserved in every workspace (see [Why](#why)).
- **One shared daemon for everyone.** Fastest cache, but one workspace could poison every other user's builds
  ([Tenancy](#tenancy-why-one-builder-per-group)).
- **ECR instead of Harbor.** Nothing to run in the cluster, and it has pull-through caches and scanning. But ECR's auth
  is Basic with a 12 h token, so a real AWS-derived credential has to sit in the workspace; there are no per-group
  storage quotas; and pushes and API calls go out through the NAT gateway (the VPC has an S3 gateway endpoint, but no
  ECR endpoint).
- **buildx's `kubernetes` driver.** It creates builder pods through the kube API, which workspaces can't reach.
- **One builder pod per build** (kaniko style). Isolated, but every build starts cold, which defeats the goal.
- **A managed service** (Depot, Docker Build Cloud). Quickest to adopt and fast, but source code leaves the VPC, and
  access is checked outside quark8s's SSO.
