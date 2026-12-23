# Workspace images

Container images for the per-user coding-agent workspaces.
Ubuntu 24.04 is used so workspaces have a full shell, package manager, and official Playwright/Chromium support.

```
ubuntu:24.04@sha256:…            (pinned by digest)
└── base                         Quark, T3 Code, Paperclip, VSCodium Web, Claude Code, Codex, Kiro CLI, Bob, Node, Python/uv/ruff/pre-commit, git/gh,
    │                            CLI tools, mise, Chrome for Testing + chrome-devtools-mcp,
    │                            base/mise.toml: IT tools (kubectl, helm, kustomize, terraform, shellcheck,
    │                            hadolint, trivy, crane, sops, vault) and workspace tools (Go,
    │                            golangci-lint, goreleaser, Python 3.14, Java 21, Maven, protoc, buf, pnpm,
    │                            bun, zig, cargo-zigbuild), Rust (rustup)       (persona base)
    ├── sre                      + Pi, AWS CLI, Google Cloud CLI, Azure CLI         (opt-in SRE persona)
    ├── frontend-dev             + yarn (mise), Playwright + Chromium/Firefox/WebKit
    ├── backend-dev              + Gradle, grpcurl (mise),
    │                              local PostgreSQL + Redis, psql/mysql/redis-cli
    └── sre-ops                  + kubeconform, tofu, tflint, shfmt, cosign, skopeo, promtool,
                                   actionlint.  No credentials.
No kind/docker/podman: gVisor actors are unprivileged and have no container runtime (CI builds).
```

## Layout

| Path | Purpose |
| :--- | :--- |
| `base/Containerfile` | Two targets: `base` and `sre` (`FROM base`, adds Pi and the cloud CLIs). Every version is an `ARG`; `IMAGE_VERSION` (the published semver tag of both) is a global `ARG` each stage takes in only before its last layer, so bumping it rebuilds only that layer. |
| `base/rootfs/` | Common image configuration, including Claude's Chrome DevTools MCP seed, the Kiro wrapper, defaults and agent seed, the Quark managed policy and workspace startup scripts. |
| `base/sre-rootfs/` | Pi settings seeded in SRE workspaces. Bob's policy and seed live under `base/rootfs/`. |
| `base/scripts/fetch-verified.sh` | Downloads a URL and checks it against its committed sha256 in `base/scripts/sha256sums.txt`; a URL with no line fails the build. |
| `base/scripts/sha256sums.txt` | Committed sha256 of every file the build (and CI's actionlint) downloads by URL. Written by `scripts/image-checksums.py`, never by hand. |
| `base/mise.toml` | Toolchains for every profile, copied to `/etc/mise/config.toml`: IT tools first, then workspace tools (languages and build tools). |
| `<persona>/mise.toml` | The persona's extra toolchains, copied to `/etc/mise/conf.d/<persona>.toml` (mise merges it with the base file). |
| `images.just` | `images-build`, `images-lint` (import from the root justfile). |

## Build

EKS workers are `linux/amd64`, so everything that ships targets that. On an arm64 Mac this runs under emulation and is slow (the base takes several minutes, personas longer).

`images/base/Containerfile` also builds for `linux/arm64`, for a local kind cluster on an arm64 Mac (gVisor can't run amd64 binaries there). Each download names its release asset through `images/base/scripts/arch.sh`, and Kiro's two zips are pinned as `KIRO_SHA256` and `KIRO_SHA256_ARM64`. The `ci-workspace-image-build` workflow builds and smoke-tests both images on amd64 for pull requests. On `main`, or when run by hand on any branch, it builds on native amd64 and arm64 runners and publishes the multi-arch `workspace-base:<IMAGE_VERSION>` and `workspace-sre:<IMAGE_VERSION>` under `ghcr.io/<owner>/<repo>/` (once per `IMAGE_VERSION`). `update-workspace-images` opens a daily PR with new agent releases and starts that build on it. Locally: `scripts/image-build-test.py --platform linux/arm64 --target base`.

For the first full EKS rollout, apply Terraform to create `workspace/sre` before pushing the images. The first push
registers the digest-pinned SRE template for Advanced settings. Existing engineering and Bedrock workspaces switch
to the base image when they migrate.

```sh
docker buildx build --platform linux/amd64 --target base -f images/base/Containerfile -t workspace/base:dev --load images/base
docker buildx build --platform linux/amd64 --target sre -f images/base/Containerfile -t workspace/sre:dev --load images/base

# Persona images take the base through BASE_IMAGE.
docker buildx build --platform linux/amd64 -f images/frontend-dev/Containerfile \
    --build-arg BASE_IMAGE=workspace/base:dev -t workspace/frontend-dev:dev --load images/frontend-dev
```

Or `just images-build` / `just images-lint` after importing `images/images.just`.
mise downloads tools from GitHub releases; to avoid API rate limits pass a token as a build secret:
`GITHUB_TOKEN=… docker buildx build --secret id=github_token,env=GITHUB_TOKEN …`.

`.github/workflows/workspace-image-build.yml` publishes the images to GHCR. To use your own registry, see
[install.md](../docs/install.md#use-your-own-registry).

## Runtime conventions (what the supervisor and templates can rely on)

* **User:** `dev`, uid/gid 1000, `/home/dev` (a `durableDir`, mounted over the image). The directory exists but is **empty** (no skel). The supervisor must create/chown it and seed dotfiles on first boot.
* **Shell:** bash is the login shell of `dev` and `root` (passwd) and the `useradd` default; sshd and Quark terminals start it (Quark takes `$SHELL`, unset in the image, then passwd). `/etc/bash/workspace.bash` (sourced from `/etc/bash.bashrc` after `10-workspace.sh`, interactive TTY shells only) sets history, `dircolors` colors, Ubuntu's default aliases plus `ll`, `la`, `l`, completion options, the starship prompt (`starship` from `mise.toml`, config `/etc/starship.toml`: workspace label from `/etc/machine-info`, path, git; a user's `~/.config/starship.toml` wins), and [ble.sh](https://github.com/akinomyoga/ble.sh) (syntax highlighting, history autosuggestions; installed to `/usr/share/blesh` from a pinned, checksummed release, configured in `/etc/blerc`; `export WORKSPACE_BLE=0` in `~/.bashrc` falls back to plain readline). Nothing is cloned or built at runtime. The entrypoint creates `~/.bashrc` and `~/.bash_profile` if missing (no skel; a login shell does not read `~/.bashrc` otherwise); `~/.bashrc` runs after the defaults, so users override there. zsh is not installed.
* **Nothing user-specific in `/home/dev` at build time.** System tools live in `/usr/local` and `/opt`.
* **mise:** the image's tools are installed to `/opt/mise/installs` (build-time `MISE_DATA_DIR=/opt/mise`) and exposed at runtime via `MISE_SHARED_INSTALL_DIRS`. `MISE_DATA_DIR` is *not* set at runtime, so tools users add land in `~/.local/share/mise` and persist. Shims: `/opt/mise/shims` (image) and `~/.local/share/mise/shims` (user) are on `PATH`.
* **Trust bundle:** `TRUST_BUNDLE_PATH` (default `/run/ate/egress-trust-bundle/trust-bundle.pem`, upstream's documented path; the ActorTemplate's `systemInfo` volume with `trustBundle` names `egress-mitm.ate.dev` + `system-roots.ate.dev` puts one file there holding the MITM CA and public roots, see `charts/slipway/files/workspaces/template.yaml`) feeds `SSL_CERT_FILE`, `NODE_EXTRA_CA_CERTS`, `GIT_SSL_CAINFO`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `AWS_CA_BUNDLE`. Change it with `--build-arg TRUST_BUNDLE_PATH=…` or override the env in the template. **Outside Substrate (e.g. `docker run` locally) the file does not exist and TLS clients fail**; mount a bundle (`-v /etc/ssl/certs/ca-certificates.crt:/run/ate/egress-trust-bundle/trust-bundle.pem:ro`) or `-e SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt …`.
* **Git/GitHub:** `/etc/gitconfig` carries a placeholder `Authorization: Basic …` header for `https://github.com/` and rewrites SSH remotes to HTTPS; `GH_TOKEN=placeholder`. The egress gateway swaps in the user's GitHub App token (github-credential-provider); until the user connects GitHub, github.com answers 403.
* **Kiro CLI (`kiro-cli`, base):** the single binary from the pinned release zip (`KIRO_VERSION`, `KIRO_SHA256` from the stable channel's `index.json`). No credentials in the image. Each user either runs `kiro-cli login` (`--license pro --use-device-flow` works headless; the token stays in `/home/dev` and its traffic uses the open `tls_passthrough` rule) or saves a Kiro API key on `/quark8s/settings`. The key never enters the workspace: the binary is in `/usr/local/libexec/kiro-cli/`, and `/usr/local/bin/kiro-cli` (`rootfs`) is a wrapper that sets `KIRO_API_KEY=ksk_placeholder` when egress replaces Kiro's `Authorization` with the saved key (`charts/slipway/files/workspaces/egress-rules-kiro-api-key.yaml`, in the user's policy only while a key is saved). It finds out by sending the placeholder to Kiro's GetProfile (200 only with a key; cached for a minute in `~/.cache/quark8s/kiro-api-key`), and leaves alone a `KIRO_API_KEY` the user set and `login`/`logout`/`settings`/`--version`; tested in `base/tests/test_kiro_wrapper.py`. A `kiro-cli login` sign-in still wins over the key. Billed to the user's Kiro subscription, not Bedrock. The entrypoint seeds the `quark8s` agent (`~/.kiro/agents/quark8s.json`) as `chat.defaultAgent` once: reads, writes, shell, web and MCP run without prompts; a `deny` rule list blocks destructive or hard-to-reverse commands (`rm` with any flag, force push, `git reset --hard`, `kubectl delete/apply`, `terraform apply`, `sudo`, ..., tested in `base/tests/test_kiro_agent.py`), which the user runs instead. Deny, not ask: Quark's full-access mode answers every Kiro permission request with allow, so an `ask` rule would not stop anything.
* **Telemetry and updates.** The base image sets per-tool controls in the Containerfile, including the Claude Code opt-outs, `DO_NOT_TRACK`, Terraform Checkpoint, Pi, Trivy, frontend tools, Chrome DevTools MCP, and npm/gh update checks. `/etc/codex/config.toml` (no analytics, feedback or update check), `/etc/kiro/default-settings.json` (via `KIRO_DEFAULT_SETTINGS`: no telemetry or auto-update). The Codex and Kiro files are defaults a user can override. Quark sends no telemetry and does not update itself; it changes only with a new image (tools are updated through the daily image-bump workflow).
* **Claude Code (`claude`):** installed from npm, auto-update and telemetry disabled. No credentials: each user runs `claude` once and signs in with their own account, and the token stays in `/home/dev`. The independent Bedrock grant configures Claude Code for the proxy. `chrome-devtools` (headless, `--no-sandbox`, `--disable-dev-shm-usage`, isolated profile in `/tmp`) is **seeded into user scope** (`~/.claude.json`) once on first boot by `/usr/local/bin/workspace-entrypoint`, so users can add or remove MCP servers. No managed (exclusive) MCP config is installed.
* **Bob (`bob`, base):** `@ibm/bob` from npm (what bob.ibm.com's `bobshell.sh` runs), without its optional `@officecli/officecli` (it downloads a binary). `/etc/bob/policy.json` turns off auto-update, forces telemetry off and pins the gateway URL to `api.us-east.bob.ibm.com`. `BOB_API_KEY=placeholder`: egress swaps in the user's own key, saved on `/quark8s/settings` (`charts/slipway/files/workspaces/egress-policy.yaml`). The entrypoint seeds `~/.bob/settings/settings.json` once: telemetry and the folder-trust prompt are off. Bob asks the user to accept its license on first launch.
* **Codex (`codex`):** `@openai/codex` from npm (native binary via its per-platform optional dependency). No credentials: each user runs `codex login --device-auth` and signs in with their own account.
* **Pi (`pi`, SRE):** `@earendil-works/pi-coding-agent` from npm, installed with `--ignore-scripts` in its own layer. No credentials: each user runs `/login` inside `pi` and signs in with their own account. The entrypoint seeds `~/.pi/agent/settings.json` once with `cacheWarming: "off"`, because the default re-sends prompts for up to 30 min between runs. `PI_SKIP_VERSION_CHECK=1`, `PI_TELEMETRY=0`.
* **`/versions.txt`:** `<name> <version>` per line, sorted, generated in the last layer by `workspace-versions` from what is installed (npm globals by package name, binaries' `--version`, the image semver and Ubuntu digest). Persona images run it again in their last layer, adding their mise tools (`mise:<tool> <version>`) and npm globals.
* **Entrypoint:** `workspace-entrypoint` seeds user config, starts the pairing endpoint (:8081), the editor, workspace-web (:8080) and one orchestrator selected by `WORKSPACE_UI`, `quarkd serve` (loopback :8082, full API :7380), `t3 serve` (loopback :8083) or Paperclip (loopback :8084), then waits as PID1. On SIGTERM (Substrate eviction) it does not exit: it records the time in `/tmp/workspace-sigterm`, served as `GET /eviction`, and workspace-gateway sync-suspends the actor.
* **Postgres/Redis (backend-dev):** no cluster is pre-created. Example: `initdb -D /tmp/pg && pg_ctl -D /tmp/pg -o "-k /tmp" -l /tmp/pg.log start`; `redis-server --daemonize yes --dir /tmp`.
* **Rust (base):** toolchain is read-only in `/opt/rustup`; `CARGO_HOME` is `~/.cargo`. `rustup toolchain install` of another version is not possible without overriding `RUSTUP_HOME`.
* **Playwright (frontend-dev):** browsers are in read-only `/opt/playwright`. A project that pins a different Playwright version must use its own `PLAYWRIGHT_BROWSERS_PATH`.

## Bumping versions

1. **Base OS:** `crane digest ubuntu:24.04`, update `UBUNTU_IMAGE` in `base/Containerfile`.
2. **Base tools:** edit the `ARG`s at the top of `base/Containerfile` (`NODE_VERSION`, `UV_VERSION`, `RUFF_VERSION`, `PRE_COMMIT_VERSION`, `JUST_VERSION`, `YQ_VERSION`, `GH_VERSION`, `MISE_VERSION`, `CLAUDE_CODE_VERSION`, `BOB_VERSION`, `CHROME_VERSION`, `CHROME_DEVTOOLS_MCP_VERSION`). Then run `scripts/image-checksums.py`: it downloads each new asset for amd64 and arm64, checks it against upstream's checksum file (Chrome for Testing publishes none: its first download is pinned) and records the sum in `base/scripts/sha256sums.txt`. The build never trusts a checksum fetched at build time, and pre-commit (`image-checksums.py --check`) fails while a pinned URL has no sum. `RUSTUP_VERSION` pins rustup-init's versioned archive URL the same way. Latest versions: `npm view <pkg> version`, `gh api repos/<o>/<r>/releases/latest -q .tag_name`, Chrome for Testing: `curl -s https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions.json`.
   **Quark:** built from source in the Containerfile's `quark-build` stage (`scripts/build-quark.sh`) from `QUARK_REPO` at `QUARK_REF` (a branch or tag, resolved at build time). The revision is recorded in `/opt/quark/COMMIT`. It installs `/opt/quark/bin/quarkd` and `/opt/quark/web`.

   **Paperclip** uses the pinned `@paperclipai/server` package with its bundled UI. The entrypoint
   runs it on loopback port 8084 only for `WORKSPACE_UI=paperclip`. Embedded PostgreSQL uses loopback
   port 54329. The database and agent signing key persist in `~/.paperclip`. Telemetry is disabled with
   `PAPERCLIP_TELEMETRY_DISABLED=1` and `DO_NOT_TRACK=1`. Check the server's timer helpers and schema
   against `base/paperclip/activity.mjs` when changing `PAPERCLIP_VERSION`. The image smoke test boots
   Paperclip and verifies the wake time through `/activity`. The workspace proxy waits for a successful
   loopback `/api/health` response and reports it to Substrate at `/quark8s/ready` on port 8080. Short
   Substrate checks can finish independently while the database initializes.

   **T3 Code:** upstream's Linux CLI archive from the `pingdotgg/t3code` release (`T3_VERSION`, stable releases only;
   the daily tool bump tracks it), unpacked into `/opt/t3` with `/usr/local/bin/t3`. It bundles its own Node runtime.
   When selected, the entrypoint runs `t3 serve` on loopback :8083 with its state in `~/.t3`. `/etc/t3code/policy.json` is its managed
   policy, which users cannot override: no telemetry (analytics and T3 Connect relay traces; `T3CODE_TELEMETRY_ENABLED=false`
   and `DO_NOT_TRACK=1` too), no T3 Connect, browsers only (no desktop or phone app pairing), no preview tunnel to the
   workspace's loopback ports, no repo-defined worktree setup commands, no webhook tasks, no browser cookie import, and
   no self-update or update check (its own, or the agent CLIs': `enableProviderUpdateChecks` is locked off). It is checked with `t3 policy check` at build because T3 refuses to start on a
   policy it cannot enforce. T3 still downloads public JSON without user data and falls back to a bundled copy when it
   can't: its model list (raw.githubusercontent.com, pingdotgg/t3code) and LiteLLM's model prices.
   On first boot the entrypoint seeds Kiro and Bob (`bob acp`) as T3 providers into `~/.t3/userdata/settings.json`
   (`seed/t3-settings.json`, once; existing settings win). T3 counts toward idle suspend: `/activity` on :8081 reads
   T3’s state database read-only in T3 mode. Quark mode probes only quarkd. The selected app serves the root path.

   **VSCodium Web:** the Linux `reh-web` release and Jesse Goodier's Good Branch Manager VSIX are pinned by version
   and SHA-256 in the Containerfile. The workspace serves `/code/` behind the same SSO as Quark. VSCodium defaults
   to Dark 2026 and respects user theme settings. VSCodium telemetry is off. Recent text edits count toward the idle
   timeout, and editor settings and user-installed extensions live in the durable home.
3. **Toolchains:** `just images-bump-tools` (`scripts/image-bump-tools.py`) moves every plain-version pin in `base/mise.toml` and each `<persona>/mise.toml`, and the tool `ARG`s in `base/Containerfile` (VSCodium and the vendored npm packages patched in VSCodium and npm included; majors too, except npm's own tar, which breaks npm on 8.x) to the newest release at least 2 days old (`--min-age`) and then records the new sha256s (`scripts/image-checksums.py`); `--check` only reports. `update-workspace-images` runs it daily. When its trivy scan of the published image finds a fixable CRITICAL (findings go to the `image-vulns` issue), only the tool that installed the vulnerable file skips the cooldown (`--urgent`, from `scripts/image-scan.py --critical-paths`). A CRITICAL in a file no pin installs, such as a dependency vendored inside an upstream binary, waits for that upstream release. Two exceptions: `crane` and `sops` are built from source with minimum dependency versions set in the Containerfile (`base/scripts/go-install-min-deps.sh`), and findings accepted for now, with the reason and an expiry, are in `trivyignore.yaml`. `RUST_VERSION` is an `ARG` in `base/Containerfile`; Playwright and Postgres major are `ARG`s in the persona Containerfiles.
4. Rebuild, run the smoke test, then publish by digest. A new digest means a new ActorTemplate version (keeping the same volumes and mounts).
5. **Agents:** `just images-bump` (`scripts/image-bump-versions.py`) sets `CLAUDE_CODE_VERSION`, `BOB_VERSION`, `CODEX_VERSION` and `PI_VERSION` (npm `latest`) and `KIRO_VERSION`/`KIRO_SHA256` (Kiro's stable manifest), and raises the patch of `IMAGE_VERSION` on **every** run, even with no agent change (published tags are never overwritten; skipped versions are fine). Minor/major bumps of `IMAGE_VERSION` are by hand. `--check` only reports. Quark is whatever `QUARK_REF` points at when that image is built.

## Smoke test

`just images-base-test` (`scripts/image-build-test.py`) builds `workspace/base:<IMAGE_VERSION>` and
`workspace/sre:<IMAGE_VERSION>`, checks that `quark`, `claude` and `codex` report the
pinned versions in both images, and that Bob runs in both images and Pi and the cloud CLIs run in SRE, and that the other tools run; that `/versions.txt` lists the
image version and the pinned agents (printed as a markdown table, appended to `$GITHUB_STEP_SUMMARY` when set); then
starts the entrypoint and checks Quark and VSCodium Web on :8080, `/activity` on :8081 for idle suspend,
that SIGTERM leaves the container and Quark running and shows on `/eviction`, the Bob, Kiro and Quark settings seeds, the chrome-devtools MCP seed in `~/.claude.json` and, in SRE, the Pi seed. `--target base|sre` limits it to one
image; `--no-build` tests existing tags.
CI publishes a tested `IMAGE_VERSION` to GHCR, and `scripts/image-pin.py` writes its digests into the chart's values. For your own
registry, `just images-push <registry>` pushes both and prints the Helm values that use them. A tag that already exists is not
overwritten, so bump first.
