# Multiple teams on one cluster: the design

Why quark8s is split the way it is. To install it, see [install.md](install.md).

## Goals

- Install quark8s several times on one cluster, one Helm release per team.
- Install it on an existing cluster that already runs, or can run, Agent Substrate. On-prem comes first. Kind is the
  test target.
- No AWS in the chart or in the services it runs. AWS becomes one optional way to build a cluster, plus an optional
  Bedrock add-on.

## Decisions

| Topic | Decision |
| --- | --- |
| Trust | One platform team operates every install. NetworkPolicy is enough separation between teams' services |
| Sandbox runtime | Substrate is required. Plain gVisor RuntimeClass pods are not supported |
| Storage | PostgreSQL, one database per team. Bundled by default, external supported |
| Encryption | A key in a Kubernetes Secret |
| Workers | One shared worker pool, with a workspace cap per team |
| Deployment | Helm, or Argo CD using the same chart |
| Access | Each team has its own hostname and SSO settings |
| Images | `ghcr.io/jessegoodier/slipway`, overridable in the values |

## Layers

| Layer | Scope | Installed with | Contains |
| --- | --- | --- | --- |
| `infra/terraform` (optional) | Cluster | Terraform | AWS only: VPC, EKS, RDS, S3, ECR, DNS, load balancer |
| Platform | Cluster | `just platform` | Substrate, WorkerPool, cluster NetworkPolicies, shared Gateway, team list |
| `charts/slipway` | Team | Helm or Argo CD | Gateway, credential provider, oauth2-proxy, Postgres, optional SSH, route, NetworkPolicies |
| `charts/slipway-bedrock` (optional) | Team | Helm or Argo CD | `bedrock-finops-proxy`. The only chart that uses AWS |

Substrate has no Helm chart: its `ate-setup` tool installs it. The platform layer therefore stays a script that reads
one file, and Argo CD manages only the team charts.

## Team identity

A team has an ID matching `[a-z0-9]{1,12}`. Hyphens are not allowed, so a workspace name can be split without
ambiguity. The ID sets every name that Substrate shares across the cluster:

| Object | With team `acme` |
| --- | --- |
| Namespace | `slipway-acme` |
| Atespace | `acme-u-jane` |
| Credential provider | `acme.quark8s.internal` |
| Gateway SPIFFE ID | `spiffe://cluster.local/ns/slipway-acme/sa/workspace-gateway` |

- Atespace names are limited to 63 characters.
- **Never reuse a team ID.** Substrate's permissions are keyed by atespace name, and its docs warn against reusing one.
- Someone in two teams gets two separate workspaces, with separate credentials.
- The credential provider rejects actors outside its own team's atespaces. The gateway refuses to act on one.

## Platform layer

`platform.yaml` ([example](../platform.example.yaml)) is the only place teams are registered, next to the worker pool, the
snapshot storage and the cluster's addresses.

`just platform` turns its team list into:

1. The router's allowed clients: each team's gateway and SSH gateway.
2. Substrate's credential provider list, one per team.
3. The global access policy, with each team's gateway as an owner. Creating an atespace requires global owner.
4. Each team's namespace, labeled `slipway.dev/team`, `ate.dev/api-access` and the restricted Pod Security level.

Cluster NetworkPolicies select on the `slipway.dev/team` label and the Gateway's routes on `slipway.dev/public-routes`, so they
don't change when a team is added.

**Adding a team changes the egress gateway's arguments and restarts it.** Open outbound connections drop in every
team's workspaces. Workspaces themselves keep running. Add teams in a quiet period, or register several at once.

## Team chart

### Services

The chart creates everything in the team's namespace, including its default-deny and DNS policies. It creates no
cluster-scoped objects. [values.yaml](../charts/slipway/values.yaml) lists every setting.

- `values.schema.json` rejects unknown fields and missing required ones.
- oauth2-proxy is a template in this chart, so the hostname, issuer and groups are set once for it and the gateway.
- ID token enforcement is on by default. Kind turns it off because `dev-sso` sends no token.
- Workspace templates and egress rules are in the chart (`files/workspaces`). The gateway creates ActorTemplates at runtime: they are Substrate API records, not Kubernetes
  objects.

### Secrets

The chart only references Secrets. It never generates them: Helm's usual `lookup` trick returns nothing when Argo CD
renders a chart, so every sync would produce new passwords. `just team-secrets acme` creates any that are missing and
never replaces one.

**Back up the encryption key separately from the database.** Losing it makes every saved GitHub token and API key
unreadable, and users must reconnect them.

### Postgres

The bundled database is one replica of the official image, pinned by digest, with a persistent volume that survives
`helm uninstall`. A daily `pg_dump` CronJob writes to a second volume and is on by default, because losing the database
orphans the team's workspaces. Copying those dumps off the cluster is the operator's job. An external database must use
`sslmode=verify-full`.

Each service has its own login:

| Login | May |
| --- | --- |
| `gateway` | Own the schema and run migrations |
| `credentials` | Read and refresh GitHub tokens, read API keys |
| `ssh` | Read only, without encrypted columns |
| `bedrock` | Read limits, write spend and activity |

Only the gateway and credential provider mount the encryption key.

The gateway runs migrations at startup under an advisory lock, and its leader replica deletes expired rows.

### Encryption

AES-256-GCM from the Go standard library. The purpose and user are authenticated with each value, so one user's ciphertext can't be used for another. Each value records its key ID, and the Secret
may hold several keys: the first encrypts, all decrypt. That allows rotation without downtime.

### Bedrock

The proxy stores spend in the team's database and gets AWS credentials from a Secret or the cluster's workload
identity. The inference profile rules in [AGENTS.md](../AGENTS.md) are unchanged. Without the add-on, the Bedrock egress
rule, settings and usage panels are absent.

## Isolation

| Between teams | Enforced by |
| --- | --- |
| Services and databases | NetworkPolicy and separate database logins |
| Saved credentials | Separate databases, separate encryption keys, and the provider's team check |
| Workspaces | gVisor and Substrate, as between users today |
| Usage pages | Metrics queries limited to the team's atespaces. Node and cluster totals are for the platform team's Grafana |

**Accepted risk: gateways trust each other.** Every gateway is a Substrate global owner, and the router lets any allowed
client reach any workspace. A compromised team gateway could therefore control other teams' workspaces. The same is
true of the SSH gateway's route to workspaces. NetworkPolicy does not prevent either. This is acceptable because
the platform team runs all of these services. Revisit it before giving a team control of its own release.

Also shared by all teams:

- **Capacity.** Caps limit the number of workspaces, but a busy team can still slow others down on the same workers.
  The caps can add up to more than the pool holds; that is the platform team's choice.
- **Private network access.** The egress gateway's NetworkPolicy is cluster-wide. Opening an internal address for one
  team's workspaces opens it for all, unless each team's egress rules also block it.
- **Snapshots.** All teams use one bucket and one set of Substrate credentials.

## What differs on-prem

- **Kubernetes API address.** Some CNIs check a connection after translating the Service, so policies name both the Service's
  address and the API servers'. `just platform` finds them. `network.kubeApi` overrides them.
- **Private identity providers.** Policies allow only public HTTPS. `network.extraEgress` opens a private issuer, and
  `oidc.caConfigMap` trusts its CA.
- **Private image registries.** Substrate pulls workspace images without a login, except from ECR on EKS.
- **Traffic between nodes.** EKS relies on Nitro hardware encryption for plain HTTP hops. On-prem needs encryption in the CNI,
  such as WireGuard, or a trusted network.

## Tests

| Test | Covers |
| --- | --- |
| `just charts-test` | Both charts render, refuse unsafe values, and contain nothing cluster-scoped or from AWS (in CI) |
| `just kind-test` | The two-team test below, then the network probes |
| `just onprem-test` | `just preflight`, `platform.yaml`, S3 storage and a real OIDC sign-in, with the chart's defaults |

### Two-team test

Kind installs `acme` and `globex`, each with a user named `jane`, and checks that:

- Both get a workspace, and their atespaces, files and saved credentials differ.
- Each credential provider refuses the other team's actors.
- No pod in one team can connect to the other team's services or database, using `scripts/netpol-probe.py`.
- Usage pages show only their own team.
- Upgrading or uninstalling one team doesn't restart or change the other.
- The egress gateway restart from adding a team doesn't stop running workspaces.

The kind pre-release workflow runs it. It is too slow for CI's five-minute limit.
