# quark8s

quark8s runs browser-accessible coding workspaces on Kubernetes. Each user chooses Quark, T3 Code or Paperclip to orchestrate coding agents. Agent Substrate runs the workspaces in gVisor sandboxes and keeps their files across restarts.

One cluster can hold several teams, each with its own address, sign-in and database. It runs on any Kubernetes cluster that can
run Substrate, on-prem included, and on a laptop with kind. AWS is optional.

- **Try it:** [local kind cluster](#local-kind-cluster), below.
- **Install it:** [docs/install.md](docs/install.md), with Helm or Argo CD, on your own cluster or on AWS.

## Choose your orchestrator

At `/quark8s/setup`, pick one app for your workspace. Only the selected app starts.

| ◯ **Quark** | ◯ **T3 Code** | ◯ **Paperclip** |
| :---: | :---: | :---: |
| Organize projects and coordinate agents across tasks. | Start a conversation with a coding agent, with or without a project. | Build a team of agents, assign issues and schedule recurring work. |
| ![Quark project list](services/workspace-gateway/static/quark-preview.png) | ![T3 Code conversation setup](services/workspace-gateway/static/t3-preview.png) | ![Paperclip organization setup](services/workspace-gateway/static/paperclip-preview.png) |
| ↓ **Create Quark workspace** | ↓ **Create T3 Code workspace** | ↓ **Create Paperclip workspace** |

Use **Switch orchestrator** in Dashboard or Settings to change apps later. Save your work first.
The switch stops running tasks and keeps your files in `/home/dev`. Each app keeps its own history
and schedules. Your [persona and Bedrock access](docs/personas.md) stay the same.

## Local kind cluster

You can try quark8s locally without AWS, a registry login, or a GitHub App. Install `just`, `uv`, Go, `kubectl`, `helm`, and Docker with Buildx. On macOS, also install Colima. The default workspace includes Claude Code and Codex.

- **Linux:** it runs in the local Docker. By default pods get all but 2 of the host's CPUs and half its memory; change that in `just install`, and `just kind-up` resizes the live cluster.
- **macOS:** it needs Colima and runs in its own VM (profile `quark8s-kind`, 8 CPU / 16 GiB, created on first run), so the default Colima VM and its containers are untouched.

Your current Docker and kubectl contexts are restored afterwards. Use `kubectl --context kind-quark8s` to inspect the cluster
(`kind-<name>` if you set `QUARK8S_CLUSTER` in `.env`).

```sh
just install                    # asks for your settings, saves them in .env, and offers to run kind-up
just kind-up                    # creates the cluster, builds the services from this checkout and pulls the workspace images
just kind-up-all                # kind-up with the published chart and images + Prometheus/Grafana usage dashboards + kind-open until Ctrl-C
just kind-open                  # http://localhost:8080/quark8s/dashboard (Chrome or Firefox), until Ctrl-C
just kind-as jane@example.com quark8s_users   # until the next kind-up, sign every browser in as someone else (here: not an admin)
just kind-ssh                   # optional: SSH to workspaces, once QUARK8S_SSH is set (`just install`) and kind-up has run
just kind-monitoring            # optional: Prometheus + Grafana usage dashboards (/quark8s/admin/resources, kind-grafana)
just kind-grafana               # forward Grafana usage dashboards to http://localhost:3000 and print the admin password
just kind-migrate               # after an image change and kind-up: move existing workspaces to the new image
just kind-down                  # delete the cluster (macOS: stop the VM); `just kind-down all` deletes the cached images too
```

Open the dashboard URL, accept the first-visit notice, then select Quark, T3 Code or Paperclip and create your workspace. Open it from the dashboard. Kind uses a fixed local identity. Keep this endpoint private.

- **Startup screen.** Keep `just kind-open` running while you start or update the cluster in another terminal. It holds the browser port open and reconnects to dev-sso. During a restart the dashboard shows which connection is pending and retries automatically every three seconds. Tailscale Serve can keep pointing at the same port. If `kind-open` itself is stopped, Tailscale can still return a 502.
- **Settings.** `just install` saves them in `.env` (not in git); re-run it to change them. [.env-template](.env-template) lists them all.
- **Personas.** Which tools a workspace has, by group: [docs/personas.md](docs/personas.md).
- **Identity.** `dev-sso` ([k8s/kind/dev-sso.yaml](k8s/kind/dev-sso.yaml)), an nginx in the team's namespace, stands in for oauth2-proxy: it overwrites `X-Forwarded-Email`, `-User` and `-Groups` with the identity you gave (`QUARK8S_EMAIL` and `QUARK8S_GROUPS` in `.env`). There is no login and no ID token; the gateway's ID token check is in shadow mode, so it only logs `no Authorization header`. dev-sso exists only under `k8s/kind/`.
- **Teams.** `QUARK8S_TEAMS=acme,globex` installs one quark8s per team, in namespaces `slipway-acme` and `slipway-globex`. The
  default is one team, `dev`. `just kind-open acme` picks which one to serve.
- **What's real.** Substrate (kind profile: bundled Postgres, rustfs for snapshots, gVisor without KVM, from the released
  `ghcr.io/agent-substrate/substrate` images), the Helm chart with its database, encryption and NetworkPolicies, the services, all personas, idle and eviction suspend.
- **What's smaller.** One worker, with room for two workspaces of 2 CPU / 4 GiB for all teams together, and one replica of
  each service.
- **Chart and services.** `just kind-up` uses this checkout's. `just kind-up-all` uses what `publish.yml` pushed to ghcr.io: the
  newest build of this branch, else the release. `just kind-up-all "" "" local` uses the checkout.
- **Images.** Workspace images come from `ghcr.io/jessegoodier/slipway`. Set `QUARK8S_IMAGES` to another registry, or to `local` to
  build them from this checkout, which takes about an hour the first time.
- **Not here.** The Bedrock add-on, oauth2-proxy and a Gateway or Ingress.
- **GitHub (optional).** Open `/quark8s/admin/github` to create or connect a GitHub App in the browser
  ([docs/github-app.md](docs/github-app.md)), or set `QUARK8S_GITHUB_APP_SLUG`, `QUARK8S_GITHUB_APP_CLIENT_ID`, and
  `QUARK8S_GITHUB_APP_CLIENT_SECRET` in `.env`.
- `just kind-demo` checks Substrate alone: upstream's counter actor is incremented, sync-suspended to rustfs and resumed with its memory intact. `just kind-up-substrate` installs only Substrate.

For other ways to run it, see [Deployment options](docs/deployment-options.md). For what comes next, see the [roadmap](ROADMAP.md).

## How it works

```mermaid
flowchart LR
    User["Browser"] -->|SSO| Gateway["workspace-gateway"]
    Gateway -->|resume and route| Workspace["Per-user workspace<br/>Quark, T3 Code or Paperclip + agents · gVisor<br/>persistent /home/dev"]
    Workspace --> Egress["Substrate egress gateway"]
    Egress -->|actor JWT| FinOps["Bedrock FinOps proxy"] --> Bedrock["Amazon Bedrock"]
    Egress -->|user token injected| GitHub["GitHub"]
    Egress --> Internet["Internet"]
```

1. Sign in through your team's SSO. `workspace-gateway` maps your identity to your workspace and serves the setup pages under `/quark8s/` (workspace creation, GitHub connection, git identity, Bob and Kiro keys).
2. Substrate's router connects to that workspace, resuming it if suspended. HTTP and WebSocket traffic reach the selected orchestrator through `workspace-web` on port 8080; agents and tools run in the container. SSH goes through its own gateway ([docs/architecture.md](docs/architecture.md#ssh)) and is off until set up.
3. With the Bedrock add-on, for workspaces granted access, the egress gateway swaps the placeholder token for an actor JWT. The FinOps proxy checks quotas, records usage, and calls Bedrock through tagged application inference profiles.
4. GitHub and Bob requests get the user's token injected at the egress layer by `github-credential-provider`. The sandbox only holds placeholders; tokens and AWS credentials stay outside it.
5. The gateway suspends idle workspaces to S3-compatible storage; the next request resumes them.

`/home/dev` is a Substrate durable directory. It holds repositories, user configuration, and orchestrator state across workspace restarts and image upgrades. Tools baked into the image live under `/usr/local` and `/opt`.

## Repository map

| Path | Purpose |
| --- | --- |
| [docs/](docs/README.md) | Installation, architecture, GitHub App, personas |
| [charts/slipway/](charts/slipway/values.yaml) | One team: the services, database, network rules, workspace templates and egress policies |
| [charts/slipway-bedrock/](charts/slipway-bedrock/values.yaml) | Optional Bedrock add-on for a team |
| [images/](images/README.md) | Workspace images, installed tools, and smoke checks |
| [services/workspace-gateway/](services/workspace-gateway/README.md) | User routing, onboarding, pairing, GitHub OAuth, admin pages, idle suspend |
| [services/github-credential-provider/](services/github-credential-provider/README.md) | GitHub token and API key retrieval for egress injection |
| [services/bedrock-finops-proxy/](services/bedrock-finops-proxy/README.md) | Bedrock authentication, quotas, metering, and logging |
| [k8s/](k8s/) | Cluster-wide manifests: network policies, edge, monitoring, and kind's extras |
| [k8s/substrate/](k8s/substrate/README.md) | Substrate release and installation |
| [scripts/slipway_platform.py](scripts/slipway_platform.py) | `just preflight`, `just platform`: what a cluster needs before its teams |
| [infra/terraform/](infra/terraform/envs/eks-quark8s-1/) | Optional AWS infrastructure |
| [website/](website/) | Landing page (`just website-deploy`) |

## Common commands

`just --list` shows them all.

```sh
just platform              # install or update Substrate and register the teams of platform.yaml
just team-deploy acme      # install or upgrade a team
just team-migrate acme     # move its workspaces to the images it deploys
just services-test         # vet and race-test the services (starts PostgreSQL in Docker)
just charts-test           # lint and render both charts
just kind-test             # two teams end to end on kind, with network probes
just images-build          # build the workspace images locally
```

## Updating the workspace image

The `update-workspace-images` workflow does this daily: it raises the tool versions and `IMAGE_VERSION`, tests the images,
publishes them to GHCR, writes their digests into [charts/slipway/values.yaml](charts/slipway/values.yaml) and merges.

A team gets the new images when its release is upgraded:

1. Update your checkout, then run `just team-deploy <team>`. New workspaces use the new images.
2. Run `just team-migrate <team>` to move the existing ones. Files in `/home/dev` are kept; anything running stops. Without it,
   people update their own workspace from the dashboard.

On kind, run `just kind-up` and `just kind-migrate`. To check a release by hand before that, use `just images-update` (bump,
build and test) with `QUARK8S_IMAGES=local`.

The `base` image ships Quark, T3 Code, Paperclip, Claude Code, Codex, Kiro and Bob. The `base` and `engineering` personas use it. The Bedrock add-on grants access separately, by group. The opt-in `sre` persona adds Pi and the AWS, Google Cloud and Azure CLIs. An admin can create an extra SRE workspace under Advanced settings. See [personas](docs/personas.md).

## Pre-release check

Run **Kind pre-release check** from GitHub Actions on the release candidate. It builds the images from that ref, installs two
teams on kind, creates workspaces in both, and checks that neither team reaches the other.
