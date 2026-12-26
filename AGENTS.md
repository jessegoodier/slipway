# Agent notes

## Layout: platform, team, add-ons

Design and reasons: docs/multi-team-helm.md. Installing: docs/install.md.

- **`charts/slipway` is one team.** It creates only namespaced objects, never generates a Secret, and neither it nor the services
  it runs may use a cloud provider. `scripts/chart_test.py` enforces this. AWS belongs in `charts/slipway-bedrock`,
  `services/bedrock-finops-proxy`, `infra/terraform` and the recipes that use Terraform's outputs.
- **`scripts/slipway_platform.py` is the cluster**: Substrate, team registration, the worker pool and cluster NetworkPolicies,
  from `platform.yaml`. Anything cluster-scoped goes there, not in a chart.
- **Every name that Substrate shares across the cluster comes from the team id**: namespace, atespace, credential host, SPIFFE id.
  Use `services/shared/team` in Go and `Team` in slipway_platform.py; they must agree. Code that takes an atespace or a SPIFFE id
  from outside must refuse other teams'.
- **Images default to `ghcr.io/jessegoodier/slipway`** and every one can be overridden in values.
- `platform.yaml` and `teams/` are the operator's and git-ignored. Don't commit them.
- The database schema is `services/shared/db/migrations`, owned by workspace-gateway. Add a migration, never edit one. Each login's
  rights are in `services/shared/db/db.go`. Secrets are stored only through `services/shared/sealed`.
- A change to a service or chart ships only with a higher `appVersion` / `version` in its `Chart.yaml`: `publish.yml` never
  overwrites a published one. CI fails a PR that forgets (`scripts/chart-version.py check`, which also lists what doesn't
  ship); `scripts/chart-version.py bump` raises them. Renovate PRs raise their own (`bumpVersions` in renovate.json).

## Bedrock models: always through an application inference profile

Never call a Bedrock model directly or through a system profile (`us.`/`global.`). Every call goes through a
tagged application inference profile, so cost is attributed by tag:

- `owner=engineering`, `workload=quark8s`, `github-org=<your GitHub org>`
- copied from the `global.` system profile; name `anthropic-<family>-engineering-quark8s-t4`

Create a missing one with `scripts/aws-create-inference-profiles.py` (one `--model` per model), e.g.:

```
./scripts/aws-create-inference-profiles.py --github-org my-org --owner engineering \
  --workload quark8s-t4 --geo global --model global.anthropic.claude-haiku-5-5 --profile default
```

Then add the family to `bedrock_families` (infra/terraform/envs/eks-quark8s-1/bedrock_models.tf) and its price to
`services/bedrock-finops-proxy/meter.go`. The proxy rejects any model without both, and IAM only allows the profiles.

## quark8s pages: under /quark8s/, in the settings theme

Every page quark8s serves itself (settings, admin, notices, errors, anything new) follows these rules:

- **Path:** under `/quark8s/` (`/quark8s/settings`, `/quark8s/admin`, ...). The rest of the host
  belongs to the selected orchestrator, which owns `/settings/*` and other top-level paths. When a page moves, add its old path to
  `legacyRedirect` (services/workspace-gateway/gateway.go). The one exception is a URL registered with an outside
  service, like the GitHub App's `/github/callback`; leave it where it is and note why next to the route.
- **Theme:** the one `/quark8s/settings` uses, from services/workspace-gateway/ui.go: `pageHead` + `pageBar` (or
  `adminBar(<path>)` for admin pages) + content + `pageEnd`, with `pageCSS` classes (`.box`, `.btn`, `.flash`, `.pill`,
  `.desc`, ...) and the Primer dark palette variables, not a page-local palette. Page-specific CSS may add layout but uses
  those variables.
- **Admin pages** check `isAdmin` in the gateway: membership in an `ADMIN_GROUPS` SSO group (`adminGroups` in the
  chart; oauth2-proxy's `allowedGroups` let others in too, so being signed in is not enough).
  They get a link in the Admin section of the settings nav and in `adminBar`.
- **Advanced settings** (`/quark8s/settings/advanced`: Quark app pairing, creating extra workspaces, SSH keys) are admins
  only, the same `isAdmin` check (`adminGroups`, services/workspace-gateway/persona.go). Whether to open app pairing to all
  users (`quark8s_users`) is TBD; don't widen or drop that gate until it is decided.
- **Extra workspaces** that already exist (listing, opening, updating, deleting) follow `mayUseExtraWorkspaces`
  (`extraWorkspaceAccess`, persona.go): admins, plus `MULTI_WORKSPACE_GROUPS` (`multiWorkspaceGroups` in the chart). Code that lists or acts on a user's workspaces must handle more than one for any user, not only admins.
- **Dashboard** (`/quark8s/dashboard`, where `/quark8s` lands): each workspace's orchestrator, tools, persona and version, and a self-service
  update to the version its persona pins (services/workspace-gateway/dashboard.go). Its notes come from
  `charts/slipway/files/workspaces/changelog.yaml` (drafted by `scripts/image-changelog.py` in each image bump; edit it for users)
  and the chart's `workspaces.version` (written by `scripts/image-pin.py`).
- **SSH gateway access** also requires admin membership. Group and user settings can further restrict access.
  `ssh.enabled` in the chart turns it on (off by default), and `ssh.service` and `ssh.from` decide who can connect.

## Provisioning rules

- New users land on `/quark8s/setup`. Require an explicit `quark`, `t3` or `paperclip` orchestrator for **every** new
  workspace, including admin-created extras. Store it per workspace. Start only the selected orchestrator.
  Switch from Dashboard or Settings with a same-origin POST, the existing update lock and a durable home.
  Preserve the choice on retries, image updates and persona changes. Only T3 needs browser pairing.
- Personas describe installed tools only. Show the team assignment and tools read-only to regular users.
  Keep `PERSONA_GROUPS` ordered, admin overrides and extra-only SRE. Never add an orchestrator or access
  entitlement as a persona. Keep the tool summary in setup.go aligned with the images.
- Bedrock is a separate SSO grant. At claim time check `BEDROCK_GROUPS` against authenticated groups,
  default deny. Only granted workspaces get both `bedrock-env.yaml` and `egress-rules-bedrock.yaml`.
  Never infer a grant from admin access, tool selection, a submitted form or an orchestrator.
- Every persona's template is rendered from `charts/slipway/files/workspaces/template.yaml`, and its name ends in a checksum of
  the result, so any change gives a new name. The gateway adds a variant prefix: optional `t3-` or `paperclip-`, then optional
  `br-`. See docs/personas.md.
- Paperclip runs privately on loopback with its own embedded PostgreSQL under the workspace home.
  Keep the read-only probe in `images/base/paperclip/activity.mjs` aligned with the pinned server.
  Use `/quark8s/ready` for Paperclip readiness. Verify wake deadlines with the image smoke test. Send only aggregate activity and deadlines to
  the gateway. A failed probe must prevent idle suspension. Clear stale wakes on orchestrator switches.

## Workspace telemetry: off

Disable tool telemetry in the workspace images using tool settings and environment variables. Bob telemetry
is forced off in `/etc/bob/policy.json`. Kiro CLI defaults to telemetry off, and the entrypoint applies the opt-out
once to existing workspace settings. Keep the first-visit notice (services/workspace-gateway/notice.go) and
`scripts/image-build-test.py` aligned with the image settings.

## Security policies in code: optimize for readability

Security-sensitive policy code (access control, port/routing rules, peer/identity checks, SSH key and token validation,
SSO freshness gates, IAM/NetworkPolicy/egress rules) must be as readable and auditable as possible:

- Express allow/deny decisions as explicit, declarative policy tables or named guard functions with plain-English names
  and comments stating *why* each rule exists, failing closed by default.
- Avoid clever shortcuts, dense regexes, or buried inline conditionals for security decisions—a reviewer should be able
  to verify the entire policy in one glance.
- Keep policy evaluation pure (no I/O or hidden state) and unit-test every allow/deny boundary case directly.

## Network policy: default deny, named allow rules, caller identity in the protocol

Every namespace we run workloads in is default deny, ingress and egress, except DNS
(k8s/platform/network-policy/baseline.yaml). Model in docs/architecture.md "Network security". When you add or change a
workload:

- **New namespace:** copy a `default-deny` + `allow-dns` pair in baseline.yaml for it. Not for a team's (its release brings
  them), ate-system (Substrate's) or kube-system.
- **New service of ours:** a policy in the chart's `templates/networkpolicies.yaml`, `policyTypes: [Ingress, Egress]`, a
  comment listing every peer and why. Ingress names the caller by pod labels, plus namespace if it is outside the team. Egress
  names in-cluster peers the same way, plus only what it needs of public HTTPS (the helper in `_network.tpl`, which leaves out
  private and link-local ranges). No addresses of one cluster or cloud: what differs per cluster is a value. Never a whole
  network or namespace unless the comment says why (Prometheus scraping, API-server webhooks). Update the caller's egress rule
  too: both ends must allow a flow.
- **Cluster-wide rules** are in k8s/platform/network-policy. `KUBE_API` and `CLUSTER_NETWORK` in them are placeholders that
  slipway_platform.py fills in.
- **Third-party chart:** its rules go in k8s/platform/network-policy/. Find what it dials before writing them (netstat
  from an ephemeral container in the pod, as scripts/netpol-probe.py does) and note the date you observed it.
- **Ports are the pod's container port,** not the Service port (`idp:443` is pod `:8443`). CNIs differ in
  whether an `ipBlock` is checked before or after a ClusterIP is translated, so name both addresses.
- **A server that acts on what the caller says** (identity headers, enrollment, credentials) must also authenticate the
  caller in the protocol, not just by NetworkPolicy: mTLS with the caller's SPIFFE ID pinned (copy
  services/github-credential-provider/main.go `serverTLS`: servicedns serving cert + podidentity trust bundle, files re-read per handshake,
  fail closed at startup), an actor JWT, an HMAC, or a verified ID token. No service mesh (docs/architecture.md says why).
- **Verify:** `just netpol`, then `scripts/netpol-probe.py`. Add rows to its `PROBES` table for every new allow and the
  denies that matter (it is the policy written as tests); change the table with the policy, never to make a run pass.
  It needs a live cluster, so it is not in CI.
- **Public routes:** the edge Gateway is in k8s/platform/edge/gateway.yaml. It admits namespaces labelled
  `slipway.dev/public-routes: "true"`, which makes their routes public: give them their own auth, and add a new backend to
  the `edge-proxy` egress rule.

## CI runners: self-hosted, `[self-hosted, quark8s-builder]`

Every workflow runs on the self-hosted runners from github.com/jessegoodier/gh-hosted-runner (private; one always-on VM,
16 CPUs). A new job uses `runs-on: [self-hosted, quark8s-builder]`, not `ubuntu-*`. What differs from GitHub-hosted:

- **No sudo, no apt.** Jobs run as an unprivileged user inside rootless Docker's namespaces. Install tools with a setup
  action or a checksummed download into `$RUNNER_TEMP`; ask for a host package in gh-hosted-runner's `config.env`.
- **No host network.** A job reaches the internet, and ports its own containers publish on its `localhost`. It cannot
  reach the VM, its LAN, Tailscale or metadata. Don't add a step that needs them.
- **One shared Docker daemon and build cache** across concurrent jobs. That's what makes image rebuilds fast (no
  `type=gha` cache). Tag local images per run (`workspace-image-build.yml` uses `LOCAL_SUFFIX`), never
  `docker system prune`, and serialize anything with fixed container names or ports (`kind-pre-release.yml`).
- **arm64 builds run under QEMU** on the same amd64 VM: correct but several times slower than native.
- **Fork PRs need approval** (repo setting: all external contributors) before they run here.

## Before pushing or creating a PR: run what CI runs

`.github/workflows/ci.yml` must stay green and under 5 minutes, with no AWS access. Before pushing or opening a PR:

- Run the pre-commit hooks: `SKIP=terraform_fmt,terraform_validate uvx pre-commit run --all-files` (ruff, gofmt, yaml,
  whitespace, secret scan, and Python tests). Plain `ruff check .` skips extensionless Python like
  `images/base/rootfs/usr/local/bin/workspace-pairing`; pre-commit finds it by shebang.
- Run `just services-test`: `go vet` and the race tests in every `services/<go module>`, with a PostgreSQL in Docker. Without
  `TEST_DATABASE_URL` the database tests are skipped. A new Go service goes in the `go` job's matrix; a new kustomization
  under `k8s/platform/` is picked up automatically.
- Run `just charts-test` after changing a chart, and `terraform fmt -check -recursive infra/terraform`.
- Consider running `just kind-test` (two teams end to end) before opening the PR, and `just onprem-test` after changing sign-in,
  `platform.yaml` or the Substrate overlay.

If the commit hook's terraform steps fail because mise has no version set, prefix the command with an installed
one (1.11 or later; `mise ls terraform`): `MISE_TERRAFORM_VERSION=<version>`. Don't skip the hooks.

Install the local hooks with `uvx pre-commit install`. Gitleaks scans staged changes at commit time.
CI scans Git history. Run that scan locally with `uvx pre-commit run gitleaks-history --hook-stage manual --all-files`.

## Local cluster (kind)

- **`just kind-up` installs this checkout; `just kind-up-all` the published chart**, with its own service images: the newest
  `publish.yml` build of the branch's unmerged commits, else the release. Unpublished edits are not in it. To run them with
  the dashboards: `just kind-up-all "" "" local`.
- **Port 8080:** `kind-up-all` stops whatever is listening and serves in the foreground. A systemd user service is stopped,
  not killed (systemd would restart it), and started again at the end. `kind-open` takes no port; it fails if it is in use.
- **A 503 on every page** is kind-open's own "waiting" answer: it can't reach `dev-sso`. A few seconds of it after each
  kind-up is normal. If it stays, something may be running an old copy of kind-open: compare
  `go version -m <binary>` and its `--namespace` (`slipway-<team>`) with `services/workspace-gateway/cmd/kind-open`.
- **Who sent a page?** `kubectl --context kind-quark8s -n slipway-<team> logs deploy/dev-sso` lists every request. If a
  browser's isn't there, it opened another address or port. T3 Code running on the same machine (its own port, or the
  tailnet name without quark8s's port) shows its own `/pair` page; the gateway sends only T3 workspaces to `/pair`, always
  with a `#token`.
- **Everyone is one identity** (`QUARK8S_EMAIL`), so a workspace made while testing is the user's: they get no orchestrator
  choice. Test as someone else (`just kind-as`, then switch back), or say what you left.
- `kind-monitoring` downloads its chart from GitHub on every run. A timeout there is the network; run it again.
- Match processes by pid or exact name, not `pkill -f`: the pattern also matches the shell that runs it.

## Clean up local branches after PRs merge

After a PR merges, run `git fetch --prune` and delete its local branch once you confirm the final PR changes
landed in the target branch and the local branch has no additional work. Check linked worktrees first. Switch a
clean worktree off the merged branch when it is safe to do so, and leave branches with uncommitted changes or
active worktrees for review.

Use `git branch -d <branch>` for normal deletion. For a squash or rebase merge, confirm the PR is marked merged
and verify the local tip matches the final PR head or that its changes are included in the merge before using
`git branch -D <branch>`. A missing upstream alone is insufficient.

## Rolling out merged changes

- **The EKS API is private by default.** `just kubeconfig` sets up a context that tunnels through SSM (scripts/eks_tunnel.py; needs
  `session-manager-plugin`). If the tunnel fails, fix it; don't open a public endpoint for operators. `api_public_cidrs` is only for a read-only scanner's fixed addresses.
- **Cluster asleep?** `aws eks describe-cluster --name eks-quark8s-1` says ResourceNotFound. A fresh worktree has no
  `.terraform/`: run `just tf-init` first (state is in S3). Before `just wake yes`, review
  `terraform plan -var hibernate=false`; `yes` auto-approves both applies.
- **Service and chart changes:** `publish.yml` publishes them after the merge. Then `just team-deploy <team>` per team. To
  test before merging, push the branch and run `gh workflow run publish.yml --ref <branch>`: its versions end in
  `-sha-<commit>`, so they never take a release's. GitHub dispatches only workflows that are already on main, so a new one
  needs its own PR first.
- **Image changes:** anything under `images/` merged after the current `IMAGE_VERSION` isn't live until a new image is
  built: `gh workflow run update-workspace-images -f force=true`. It pins the new digests in the chart. Then `just kind-up` and
  `just kind-migrate`, or `just team-deploy <team>` and `just team-migrate <team>`. A PR that changes `images/` should
  say so in its rollout steps.
- **Image run failed?** Pushes to GHCR sometimes time out, and arm64 takes about an hour. Read the log, then
  `gh run rerun <run> --failed` on the `update-workspace-images` run: it finishes the publishing and merges its own PR.
- **Substrate changes:** the release is pinned in `k8s/substrate/release.json` (commit, image digests, gVisor sums),
  written only by `scripts/substrate-bump.py`. A merged bump isn't live until `just platform` on each cluster; on EKS run
  `just substrate-mirror` and `terraform apply` (`substrate_image_tag`) first.
- **Downloads by URL** (image build, CI tools) are checked against `images/base/scripts/sha256sums.txt`. After moving a
  version `ARG` by hand, run `scripts/image-checksums.py`; never edit the sums or fetch a checksum at build time.
- **Verify:** nodes and the WorkerPool are Ready (`kubectl get workerpools -A`), and the gateway logs show no
  `idle probe; not suspending` or `eviction probe` warnings a minute after rollout (those mean the image lacks
  `/activity` or `/eviction`).
