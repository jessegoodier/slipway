# Roadmap

quark8s is in early development. Local kind clusters are tested end to end; the AWS deployments are under active validation. Items are grouped by priority, without dates, and may shift as we learn. See [docs/architecture.md](docs/architecture.md) for how the system works.

## Available today

- **Workspaces:** Quark and coding agents in the browser, in gVisor sandboxes with a persistent `/home/dev`
- **Deployment:** local kind cluster (with optional GitHub App, SSH gateway, and Prometheus)
- **Onboarding:** self-service Quark, T3 Code or Paperclip setup, orchestrator switching, group-based tools and independent Bedrock access, and admin usage/resource dashboards
- **Credentials:** GitHub tokens and Bob, Kiro, and OpenRouter API keys injected at the egress layer; never stored inside the sandbox
- **Cost control:** idle and eviction suspend to object storage with automatic resume on next request

## Now: a dependable managed AWS deployment

- **First AWS deployment:** bring up EKS ([managed or minimal](docs/deployment-options.md)) and validate OIDC SSO and Bedrock spend limits end to end
- **Turnkey configuration:** parameterize OIDC issuer, allowed email domains, sample hostnames, AWS region, and Bedrock inference profile naming through Terraform/config rather than editing manifests, and document clean-account prerequisites (`dns_zone_id` in `example.tfvars`, OIDC provider, Bedrock profiles, Secrets Manager secrets)
- **Durable minimal AWS:** persistent workspace and request storage with conditional writes/transactions, plus persistent application encryption keys with rotation
- **Backup and restore:** prove full recovery of workspace records, PostgreSQL, secrets, and the egress CA into a fresh cluster (`minimal-backup`/`restore`/`sleep`/`wake`)
- **Suspend and resume at scale:** validate node drains, cold restores from S3, and workspace density per node
- **Verified identity:** enforce OIDC ID token verification in `workspace-gateway` (`ID_TOKEN_ENFORCE=true`) after `just gateway-id-token-report` passes on `30m` `cookie_refresh`, and check `email_verified` if emitted by the IdP
- **GitHub App secret split:** separate `agent-platform/github-app` into runtime OAuth credentials (`client_id`, `client_secret`, `slug`) and an operator-only KMS-encrypted secret for `private_key_pem`
- **Edge & browser hardening:** remove `agent-system` from the public Envoy `Gateway` `allowedRoutes` selector, add central security headers (`X-Frame-Options`, `Content-Security-Policy`, `X-Content-Type-Options`, `Referrer-Policy`, HSTS) across all `/quark8s/*` pages, and tighten `sameOrigin` CSRF scheme/component checks
- **Bedrock concurrency & quota enforcement:** close the daily-budget TOCTOU race in `bedrock-finops-proxy` with an atomic per-user `in_flight` concurrency cap and/or cost reservation in DynamoDB
- **Substrate & gVisor security bump:** upgrade Substrate from `v1.0.1` to `v1.1.0` (disabling vulnerable gVisor `20261026.0`/`20261102.0` in favor of `20261207.3` with the `systrap`/DirectFS escape-chain fixes), mirror assets, and roll out across clusters
- **Node & VPC isolation:** split `system` and `workers-gvisor` security groups so worker nodes cannot reach RDS `:5432` or arbitrary ports (`0-65535`) on system nodes, enforce `encrypted = true` on `system` root volumes, and enable VPC Flow Logs
- **Snapshot bucket protection:** versioning already keeps overwritten or deleted snapshots for 30 days, and `atelet` cannot delete versions; still open: a compromised worker node (`atelet`'s bucket-wide Pod Identity role) can silently poison every user's snapshot. Detect or block that (Object Lock, longer retention, or integrity checks on restore), and adopt upstream per-actor/presigned snapshot scoping when available
- **Supply-chain & CI OIDC tightening:** restrict the GitHub Actions ECR OIDC trust from `refs/heads/*` to `main` or a protected environment, pin `QUARK_REF` and `postgres:17` by commit/digest, and harden `oauth2-proxy` Helm values (`automountServiceAccountToken: false`, restricted `securityContext`, resource limits, digest pin)
- **Docs & template alignment:** sync `docs/architecture.md`, `docs/personas.md`, and `k8s/workspaces/template-*.yaml` with current behavior (`/quark8s/setup`, async `waking.go`, OpenRouter keys, `30m` `cookie_refresh`, `prevent_destroy` scope, and workspace egress ports)
- **CI image publishing to ECR:** automate workspace image builds and digest pinning to ECR from GitHub Actions instead of local pushes
- **Offboarding:** cleanly delete a user's workspace, snapshots, and stored credentials

## Next: ready for more teams

- **Production HA and node tuning:** per-AZ NAT gateways, Multi-AZ RDS, dedicated worker snapshot volumes with `noatime`, and tag-prefix ECR lifecycle policies
- **Autoscaling:** scale worker pools and EKS worker nodes up and down with active workspace demand
- **Workspace disk quotas and CA trust:** enforce disk usage limits on `/home/dev` (`durableDir`) and import the Substrate egress MITM CA into Chrome (NSS) and Java trust stores
- **Security hardening:** WAF and rate limits, mTLS across all internal hops, automatic CA bundle reload in `bedrock-finops-proxy`, least-privilege gateway permissions, explicit port allowlist (`{2222}`) on `workspace-pairing`'s `/tcp/<port>` bridge, restricted `atenet-egress` public ports (or explicit documentation of non-443 workspace egress), and default-deny egress for `ate-system` pods beyond `atenet-egress`
- **Worker host hardening & runtime detection:** evaluate Bottlerocket (read-only dm-verity rootfs, SELinux enforcing) for `workers-gvisor` alongside a dedicated `/var/lib/ate` volume, enable GuardDuty EKS Runtime Monitoring (or Falco) on worker nodes, and enforce periodic worker node rotation (max instance lifetime)
- **Observability and alerting:** OTLP/ADOT metrics and traces for Substrate, plus Alertmanager routing for cluster and workspace alerts
- **Tool personas:** expand opt-in Pi, AWS CLI and Google Cloud CLI bundles independently of orchestrators.
- **Role-specific workspaces:** build, test, and wire the `frontend-dev`, `backend-dev`, and `sre-ops` images into CI, persona templates, and local kind
- **Fleet scaling:** batched workspace migrations (avoiding `staleUpdate` timeouts), shared per-persona templates, LRU credential caching in `bedrock-finops-proxy`, optional Valkey/ElastiCache realtime store, and non-streaming Bedrock `Converse` support
- **Unattended run limits:** cap wall-clock duration and spend per unattended run
- **Direct API key metering:** per-user Anthropic, OpenAI and OpenRouter keys (and Bob, Kiro) bypass `bedrock-finops-proxy`, so nothing counts their calls or spend. Count requests per user and provider where the egress proxy swaps in the real key, then add tokens and cost from the responses' usage fields, on the dashboard's "Your usage today" and `/quark8s/admin`
- **Activity history from the request log:** the request log already records claims, updates, failures and `full` (cap reached) denials, but `/quark8s/admin` shows only the newest 50. Add daily counts (sign-ins, new workspaces, failed creates, cap-reached denials) to size `WORKSPACE_CAP` against real demand. On the minimal cluster that log lives in Moto and disappears on a restart, so it needs a durable store there first
- **T3 policy load check:** have the image smoke test run `t3 policy show` in the running workspace to prove `t3 serve` loaded `/etc/t3code/policy.json`, not just that the file is valid

## Later

- **Native apps:** Quark desktop and mobile clients over VPC-level VPN
- **T3 app pairing:** pair the T3 Code desktop and mobile apps with a workspace (the image's T3 policy allows browsers only today)
- **SSH for everyone:** open SSH gateway access beyond admins with granular team controls
- **Multiple workspaces:** let any user run multiple workspaces side by side (e.g., per-workspace subdomains). T3's session cookie is per hostname, so T3 in an extra workspace needs its own hostname (or a new sign-in on every switch)
- **Additional LLM providers:** metering and policy enforcement for non-Bedrock enterprise model endpoints (builds on direct API key metering)
- **Notifications:** Slack or email alerts when unattended runs finish, wait for approval, or reach limits
- **Hardware-virtualized sandboxes (`microvm`):** optional `ateworker-microvm` node group on `.metal` (or nested-virt) instances for higher-risk workloads requiring a hardware isolation boundary beyond gVisor
