# workspace-gateway

The HTTP and WebSocket reverse proxy between oauth2-proxy and each user's workspace actor. Each team has its own, from
[charts/slipway](../../charts/slipway/values.yaml), which sets the environment variables below.

```
browser ─▶ Gateway or Ingress ─▶ oauth2-proxy (SSO) ─▶ workspace-gateway:8080 ─CONNECT-TLS─▶ atenet-router:8444 ─▶ actor :8080 (quarkd serve --hosted-listen :8080)
```

* **Identity.** It trusts exactly one header, `EMAIL_HEADER` (default `X-Forwarded-Email`), which oauth2-proxy sets
  and overwrites (`--pass-user-headers`, on by default). The NetworkPolicy admits only the team's oauth2-proxy pods. With no header it returns 401. A user without a ready
  workspace is redirected to `/quark8s/settings`. The selected orchestrator owns `/settings/*`. The probes use `/quark8s/healthz`.
* **ID token check** (`idtoken.go`). The header alone could be forged by anything that reaches :8080, so oauth2-proxy
  also forwards the user's OIDC ID token (`pass_authorization_header`: `Authorization: Bearer <id_token>`). The gateway
  verifies its signature against the issuer's JWKS (found by OIDC discovery on first use, then cached; `OIDC_ISSUER_URL`),
  `aud` = oauth2-proxy's client id (`OIDC_CLIENT_ID`, from Secret `slipway-oidc`) and requires the token's `email` to equal the header's (case-insensitive). Every group
  in `X-Forwarded-Groups`, which grants admin and picks the persona, must be in the token's groups claim
  (`OIDC_GROUPS_CLAIM`, = oauth2-proxy's `oidc_groups_claim`; exact names), so a real token can't carry a forged
  `quark8s_admins`. The decision is the pure function `idTokenProblem`; `/quark8s/healthz` is exempt. It needs egress to the configured issuer on port 443.
  * **Enforced** by default in the chart (`oidc.enforceIdToken`). **Shadow mode** (`ID_TOKEN_ENFORCE=false`, as on kind): a failure logs `id token check failed` (WARN: reason,
    email, never the token; once a minute per user and reason) and the request continues. Once an hour per user,
    `id token ok` (INFO) logs the token's `lifetime` (`exp - iat`), `age` and `remaining` validity so you can measure
    your provider's real token lifetime. `ID_TOKEN_ENFORCE=true` answers 401 instead, and 401s too while the JWKS can't be fetched
    (fail closed).
  * **Expiry.** oauth2-proxy refreshes the session, and with it the ID token, on the first request after
    `cookie_refresh` (30m), before proxying it, so a forwarded token is at most 30 minutes old and `exp` is checked
    strictly (`ID_TOKEN_EXPIRY_GRACE`, default 0). In enforce mode an expired token on a page load is sent through a
    fresh sign-in once (`reauthOnFailure`: GET/HEAD with `Sec-Fetch-Mode: navigate`, at most every 5 minutes per
    browser via the `t4_reauth` cookie, which is never forwarded); other failures get a 401 page with a sign-in link.
    Checking an issuer: [docs/id-token-enforcement.md](../../docs/id-token-enforcement.md) and
    `just team-id-token-report <team>`.
* **Registry** (`registry.go`; `users` and `workspaces` in the team's PostgreSQL, [schema](../shared/db/migrations/0001_init.sql)).
  A workspace is atespace `<team>-u-<id>`, an actor, and a status (`creating` / `ready` / `failed` / `updating`).
  `<id>` is the email's local part as a DNS label (`jane.doe` → `jane-doe`, then `-2` … `-9` on a clash). Claiming checks
  `WORKSPACE_CAP` and writes in one transaction, so there is at most one main workspace per email, even with double clicks or
  two replicas. Ready mappings are cached for 10 s (`readyTTL`). The gateway owns the schema: it runs the migrations at startup
  and gives the other services' logins what they need (`services/shared/db`).
* **Self-service** (`onboard.go`, `provision.go`).
  * `GET /quark8s/settings` shows the user's state as numbered setup steps: workspace, GitHub (connectable while the
    workspace is still being created), git identity, and the optional Bob and Kiro keys, each checked off when done.
  * `GET /quark8s/settings/advanced` (Quark app pairing, extra workspaces) and its forms are only for
    admins (`ADMIN_GROUPS`, `isAdmin`, from oauth2-proxy's `X-Forwarded-Groups`); everyone else gets 403, and the
    settings nav only links it for admins.
  * **SSH** (`ssh_policy.go`, `ssh_keys.go`): keys and the `~/.ssh/config` block on the settings page, per-group and
    per-person switches on `/quark8s/admin/groups`. `workspace-gateway ssh` (`ssh_gateway.go`) is the SSH gateway, a separate
    Deployment: [docs/architecture.md](../../docs/architecture.md#ssh).
  * **Extra workspaces** (`extra.go`, admins, on the advanced page): any number beside the main one, e.g. one per
    persona. Each is actor `<name>` in the owner's atespace, so Bedrock spend (one daily quota), the GitHub
    token and the Bob and Kiro keys are the owner's; the owner's idle timeout and SSO freshness apply (`idle.go` checks them too), and SSH keys and git identity are pushed to each running one. `<name>` is unique across
    the team's users (it will be a hostname) and counts toward `WORKSPACE_CAP`. Delete removes the actor and its
    egress policy and the record, freeing the name and the slot. Way in: the
    browser, with **Open in this browser** (`POST /quark8s/workspaces/open`): it sets cookie `t4_ws=<name>` and opens
    the selected orchestrator there, and the gateway then proxies the whole host to that workspace (looked up under the signed-in user's own
    id, admins only; anything else clears the cookie) until **Back to main workspace** (`name=""`, or the settings
    page's pair button). Quark can't run under a sub path, so it's one workspace per browser at a time. The cookie is
    stripped before Quark. `/quark8s/admin` lists them, the Groups page has an extra workspaces column, and
    `workspace-gateway migrate` moves them too.
  * `POST /quark8s/create` claims a workspace and provisions it in the background. The page refreshes until it's
    done. Provisioning goes through ate-api as the gateway's own ServiceAccount (projected token, audience
    `api.ate-system.svc`): atespace, the persona's template (below; the base image can be overridden by
    `WORKSPACE_IMAGE`), the actor, the egress policy (`egress-policy.yaml` plus the rules of
    `egress-rules-bedrock.yaml` for granted workspaces and `egress-rules-kiro-api-key.yaml` for saved Kiro keys),
    then resume until RUNNING.
  * **Setup** at `/quark8s/setup` requires an explicit `orchestrator` selection (`quark`, `t3` or `paperclip`).
    The gateway stores it alongside the tool persona and the independent `BEDROCK_GROUPS` grant on each
    workspace record. Only admins can override the group-assigned persona or create extras.
    See [tools and access](../../docs/personas.md).
  * **Switch** via `POST /quark8s/settings/orchestrator` uses the same ownership, group, version and
    update checks as a dashboard upgrade. A successful switch keeps the home and publishes the new
    orchestrator with ready status, clearing the previous app’s wake time. Use `workspace-gateway migrate -assign OLD=NEW` to change tools.
  * `CreateAtespace` needs a Substrate **global owner**, which `just platform-teams` grants to each team in
    `platform.yaml` and takes from teams no longer there.
  * `POST /quark8s/pair` clears the extra-workspace cookie, logs the open, and redirects to `/` for Quark and Paperclip or `/pair#token=…` for T3. quarkd in hosted mode has
    no login, session cookie or pairing token: SSO at the edge plus this gateway are the only authentication. quarkd
    rejects requests whose `Origin` host:port differs from `Host`, so the reverse proxy keeps the original `Host`.
  * `POST /quark8s/git` saves the user's git identity (`users.git_name`, `git_email`) and sets it in the
    workspace (`git config --global` through the same endpoint, `POST /git-identity`). The form is prefilled with the
    GitHub login and `<id>+<login>@users.noreply.github.com` (else the SSO address); a new workspace gets that
    default when it's provisioned.
  * A `GET /` from a browser that has not acknowledged the first-visit notice is sent to `/quark8s/settings`; otherwise it is proxied.
  * `POST /quark8s/bob` saves or removes the user's Bob API key, sealed with the team's key (`ENCRYPTION_KEYS`) in `api_keys`.
    The page only shows when it was saved. github-credential-provider hands it to atenet-egress for
    `api.us-east.bob.ibm.com` (`Authorization: apikey …`); the workspace only has `BOB_API_KEY=placeholder`.
  * `POST /quark8s/kiro` (`kiro.go`) saves or removes the user's Kiro API key (`ksk_…`) the same way. Unlike Bob's, its egress rule
    (`charts/slipway/files/workspaces/egress-rules-kiro-api-key.yaml`, `Authorization: Bearer …` on Kiro's hosts) is only in the
    policies of users who saved a key: egress overwrites the header whatever it holds, which would break `kiro-cli
    login` for everyone else. So saving the key also replaces the egress policy of each of the user's workspaces
    (`UpdateActorEgressPolicy`, running ones included), removing it takes the rules out first, and provisioning adds
    them for a user who has a key. The image's `kiro-cli` wrapper sets `KIRO_API_KEY=ksk_placeholder` only when its
    probe shows a key is put in.
  * **First-visit notice** (`notice.go`). Until a browser has the `t4_notice` cookie (value `noticeVersion`; bump it
    when the text changes), `GET /quark8s/settings` shows the usage and telemetry notice and `GET /` redirects
    there. `POST /quark8s/notice` sets the cookie (1 year, Secure, HttpOnly) and logs `notice-ack`. The cookie is
    stripped before requests reach Quark.
  * `POST /quark8s/idle` saves the user's idle timeout (see **Idle suspend**); shown only while idle suspend is on.
  * The POST forms require `Origin` to match `Host` (CSRF).
  * Every create and pair is logged in the requests table: user, email, action, result, the worker pod and the
    node, kept for 90 days.
* **Router.** For each upstream connection it opens a TLS connection to `atenet-router.ate-system.svc:8444` and sends
  `CONNECT <actor>:8080` with `ate-target-actor: <atespace>/<actor>`. It presents the pod's `podidentity` pod
  certificate, `spiffe://cluster.local/ns/slipway-<team>/sa/workspace-gateway`, which must be on the router's
  `--ingress-allowed-spiffe-ids` (`just platform-teams`). It verifies the router against the `servicedns`
  ClusterTrustBundle. Both files are re-read on every dial, so kubelet rotation needs no restart.
* **Resume.** The router resumes a suspended actor on CONNECT, but it parks the request for only 5s
  (`--parked-request-budget`). The gateway retries 503/504 responses for up to `RESUME_WAIT` (90s).
* **Forwarded to the actor.** The client's `Host` header and Quark's own cookies, so Quark pairing still applies.
  **Stripped** (`stripForwarded`): `Authorization` (oauth2-proxy puts the OIDC ID token
  there), `X-Auth-Request-*`, `_oauth2_proxy*` cookies, `X-Forwarded-Access-Token`, `X-Forwarded-Id-Token`, the gateway's own
  `t4_notice`, `t4_ws` and `t4_reauth` cookies, and any client-sent `ate-target-actor`.
* **Updating.** While an update (the user's own, or `just team-migrate <team>`) moves a workspace to a new
  template its status is `updating`, with the current step, and waits 15 s for the cache, so no replica
  proxies to it. Every request for that workspace, desktop hosts included, then gets a 503 status page with
  `Retry-After: 5` that reloads itself. It's never cached, so it clears as soon as the update sets it back to `ready`.
  If the update died, an `updating` flag older than 30 min (`staleUpdate`) reads as `ready`. Quark tabs that are already
  open show Quark's own reconnecting state until the workspace is back.
* **Idle suspend** (`idle.go`, on unless `IDLE_TIMEOUT=0`). Substrate never suspends an actor by itself, so one replica
  at a time (a row in `leases`, renewed each tick) checks every `ready` workspace each
  `IDLE_CHECK_EVERY` (1m) and suspends a RUNNING actor (`DURABILITY_MODE_SYNCHRONOUS`) once its agents have been quiet
  for its timeout: `IDLE_TIMEOUT` (30m), or the user's choice on `/quark8s/settings` (15 min to 4 h, capped at
  `IDLE_TIMEOUT_MAX`; `users.idle_timeout_min`). Quiet means:
  * no Bedrock request in flight and none for the timeout (bedrock-finops-proxy's `bedrock_activity`; an `in_flight` older than 1 h is a crashed proxy pod);
  * no active work or recent events, SSH input or editor edits from `GET /activity` on port 8081.
    The probe uses quarkd's loopback API, T3's read-only SQLite state or a read-only PostgreSQL transaction
    for Paperclip. Paperclip checks routines, issue monitors, retries and agent heartbeat eligibility.
    Queued and running work, overdue timers or uncertain timer state keep Paperclip awake.
  * the actor has been up for the timeout since the controller first saw it RUNNING (`awake_since`). Substrate has
    no resume time, and a resumed actor would otherwise look idle at once. It also gives every workspace a full
    timeout after the first deploy.

  Open tabs don't keep a workspace up: Quark reconnects, the router resumes the actor and the clock restarts. A probe that
  fails (image 0.3.0 and older have no `/activity`) never suspends. Before suspending, the next enabled scheduled
  task goes into `wake_at`, and the controller resumes the actor 2 min before it (it skips the suspend when one is
  due within 5 min; a wake that fails, e.g. pool full, retries for an hour). `creating`, `failed` and `updating`
  workspaces are left alone. Suspends and wakes go to the request log (`idle-suspend`, `scheduled-wake`, shown on
  `/quark8s/admin`); `idle_suspended` is shown as "Last paused" on the settings page. Suspending only frees the actor's
  worker; worker pods and nodes don't scale down with it yet ([roadmap](../../ROADMAP.md)).
* **Eviction suspend** (`idle.go`, always on, even with `IDLE_TIMEOUT=0`). When a worker goes away (WorkerPool roll or
  scale-down, node drain), Substrate sends SIGTERM to each of its actors, which then has 30 min to be suspended or is
  killed and loses everything since its last snapshot. The workspace's PID1 (`workspace-entrypoint`) traps it without
  exiting, and `GET /eviction` on port 8081 reports when. Each tick the controller asks every RUNNING `ready` workspace
  and sync-suspends one whose SIGTERM came after its last eviction suspend (`workspaces.evicted`: a memory
  snapshot keeps the workspace's record of the old one). It waits for a Bedrock stream to end, for at most 10 min after
  the SIGTERM. A workspace that was working (Quark run or Bedrock request in progress) is resumed on another worker at once;
  if the pool is full, `wake_at` retries it like a scheduled wake, for an hour. One that wasn't stays suspended
  until the user comes back, or wakes for its next scheduled task. Logged as `evict-suspend`. Images 0.3.0 and older
  answer 404 (their PID1 is the old app server, which exits on SIGTERM). On shutdown the controller expires its lease, so the
  other replica takes over at its next tick instead of after 12 min.
* The gateway serves `/quark8s/healthz` directly and accepts `/_gateway/healthz` for older probe manifests.
* **quark8s pages live under `/quark8s/`** and share the theme in `ui.go`. Old `/quark8s/` links redirect to their
  new paths with their query strings. Forms preserve their method and body through a 308 redirect.
  `/github/callback` stays at the URL registered on the GitHub App.
* **Admin** (`admin.go`, always on; Bedrock spend sections appear with the Bedrock add-on). `GET /quark8s/admin` is a dashboard and
  `GET /quark8s/admin/stats.json` the same data: workspaces used against `WORKSPACE_CAP` and their status, GitHub links,
  Bedrock spend today and per day for 7 days (UTC), per model and per user against each daily limit, requests in
  flight, the newest 50 request-log rows, and this replica's settings. It caches the
  result for 30 s per replica. Admins only (`ADMIN_GROUPS`, 403 for anyone else);
  it shows every user's email. `/quark8s/admin/groups` (`groups.go`) is the same data by SSO group: every group and
  its members, and every person seen (workspace users, plus visitors without a workspace, recorded at
  most hourly per replica on a settings visit) with their groups, persona, workspace status, last login and last
  activity. Only groups the settings name, and any called `quark8s_*`, are recorded (`recordsGroup`). Read only; a search box and a column picker (kept in localStorage) run in `groups.js` (CSP `script-src 'self'`).
* **Resources** (`resources.go`, `prometheus.go`, `static/resources.js`; data when `PROMETHEUS_URL` is set, `gateway.prometheusUrl` in the chart). Admins only.
  `/quark8s/admin/resources` shows CPU, memory, estimated on-demand node cost, node CPU utilization/requests, and storage over 24h/7d/30d/90d: usage by workspace (or persona, user,
  node), pod or node; a table of every workspace's peaks against its limits; node disks and volumes, with when they fill
  up. The gateway queries Prometheus with fixed PromQL and the page draws it with uPlot (vendored, `static/vendor`).
  Workspace usage is atelet's (`k8s/platform/monitoring/podmonitors.yaml`), which is per user and persona: a user's two
  workspaces of one persona share a row.
* **Dashboard usage** (`usage.go`, `dashboard.go`). `/quark8s/dashboard` shows the signed-in user's own "Your usage today"
  card since 00:00 UTC across all their workspaces: awake hours and CPU core-hours from Prometheus (when `PROMETHEUS_URL` is
  set), plus Bedrock spend against their daily limit (when Bedrock is enabled for the cluster and at
  least one of their workspaces). Any unavailable or failing source is omitted without failing the page.
* **Quark desktop/phone apps** (`onboard.go`, on when `APP_WORKSPACE_HOST` is set; unset today). `POST /quark8s/pair-desktop` (admins) currently only
  says app pairing is not available with Quark yet: Quark has no pairing tokens (quark-repo-todo.md Q12-Q14). All
  internet-facing workspace routes stay behind `oauth2-proxy`.
* **GitHub admin setup & onboarding** (`github_app.go`, `github.go`). Admins configure the GitHub App at
  `/quark8s/admin/github` (manifest creation or manual credential entry, stored in `github_app` with a sealed
  `client_secret`), or via flat keys (`slug`, `client-id`, `client-secret`) in Secret `slipway-github-app` mounted
  at `GITHUB_APP_SECRET_DIR` (`/run/github-app`, plus optional `GITHUB_APP_SLUG`/`GITHUB_APP_CLIENT_ID` env vars).
  `GET /quark8s/github/connect` redirects to
  GitHub's authorize page with `client_id`, `redirect_uri` = `<PUBLIC_URL>/github/callback` and a `state`. `PUBLIC_URL` may list several addresses, comma-separated: the one
  the browser is using is picked, else the first. The state
  is an HMAC over the SSO email and a 10 min expiry, keyed from the client secret, so it is the same on every replica.
  There is no `scope`. `GET /github/callback` checks the state against the same email, exchanges the code, and stores
  the access and refresh token, sealed, in `github_tokens`. It then probes `/user` and
  every installation of the app the user can reach, and shows a page
  that never contains the token. For each org SAML blocks, the page links `https://github.com/orgs/<org>/sso`
  and says to connect again. If the app is installed nowhere, it links the install page (`slug`). `github-credential-provider` reads and
  refreshes the tokens, reloading app credentials dynamically without restarts.

* **Commands** (`migrate.go`), run in a gateway pod: `workspace-gateway migrate` moves every workspace to its persona's current
  template (`just team-migrate <team>`), and `workspace-gateway suspend` suspends every running one.

`just services-test` runs the tests, and `just team-deploy <team>` deploys it.
