# Team agents: GitHub webhook triage

**Status: proposed, not built.** This is the design for agents that belong to a team, not to one user. The first one is
a triage agent: when an issue is opened in an enabled repository, GitHub sends a webhook, and a sandboxed agent proposes
labels and a triage comment. [team-agents.html](team-agents.html) shows the same design as a diagram.

It uses the parts quark8s already runs (Substrate actors, atenet-egress, github-credential-provider,
bedrock-finops-proxy, workspace-gateway) and adds two small services. It does not use kagent: its controller does no
authorization (anyone who reaches it is an administrator), and it would bring its own copy of Substrate.

## The rule

**The agent reads and proposes. Deterministic code decides what happens on GitHub.**

The agent's input is an issue body that anyone who can open an issue wrote. Prompt injection is assumed to succeed. The
design does not depend on the model ignoring instructions; it depends on what the agent cannot do:

- It holds no credential. Its GitHub token is read-only, scoped to the one repository of its task, and injected outside
  the sandbox.
- It can reach four hostnames and nothing else.
- Its output is a JSON proposal. `agent-tasks` checks it against a per-repository policy table and applies only what
  passes, with its own token.
- Every task runs in a fresh actor that is deleted afterwards, so one poisoned issue cannot leave anything behind for
  the next.

## Goals and non-goals

Goals:

- Triage `issues.opened` and `issues.reopened` in repositories an admin enabled: labels from an allowed set, a likely
  duplicate, and one comment.
- Same security bar as user workspaces: default-deny network, caller identity in the protocol, credentials never in the
  sandbox, cost metered through application inference profiles.
- A design that later carries other team agents (PR review, CI failure summaries) by adding a template, an egress policy
  and a proposal schema.

Non-goals for the first version:

- Writing code, pushing branches, or opening pull requests.
- Assigning people, closing, locking or transferring issues, editing issue bodies.
- Triggers other than issue events (comments, `/triage` commands, schedules).

## Components

```mermaid
flowchart LR
    subgraph External
        GHE["GitHub · triage App webhooks"]
        GHA["api.github.com"]
        BR["Bedrock"]
    end
    subgraph Edge["envoy-gateway-system"]
        ENV["Envoy edge<br/>Exact /github/webhook, no oauth2-proxy"]
    end
    subgraph Platform["agent-system"]
        WH["github-webhook (new)<br/>HMAC check, intake policy"]
        Q[("DynamoDB agent-tasks (new)")]
        GW["workspace-gateway<br/>team task controller (new)"]
        AT["agent-tasks (new)<br/>task API, proposal policy, apply"]
        CP["github-credential-provider<br/>team-token rule (new)"]
        FP["bedrock-finops-proxy<br/>team principal (new)"]
    end
    subgraph Substrate["ate-system"]
        API["ate-api"]
        EG["atenet-egress"]
    end
    subgraph Sandbox["atespace t-triage · gVisor"]
        A["actor task-&lt;id&gt;<br/>triage runner"]
    end

    GHE -->|1 signed delivery| ENV --> WH
    WH -->|2 conditional put| Q
    GW -->|3 poll queued| Q
    GW -->|4 create actor| API --> A
    A -->|5 get task, post proposal<br/>actor JWT| EG --> AT
    A -->|6 read issue, placeholder token| EG -->|read-only token| GHA
    EG <-->|mTLS| CP
    A -->|7 model calls| EG --> FP --> BR
    AT -->|8 apply allowed actions<br/>issues:write, one repo| GHA
    GW -->|9 delete actor| API
```

| Component | New or changed | Holds | Cannot |
| --- | --- | --- | --- |
| `github-webhook` | new service, `agent-system`, public route | the triage App's webhook secret | reach ate-api, KMS, GitHub, any actor; read task results |
| `agent-tasks` (DynamoDB table) | new | tasks, per-repo settings, counters, the kill switch | (data) |
| `workspace-gateway` | adds a team task controller and `/quark8s/admin/agents` | its existing ate-api access | (unchanged) |
| team actor `t-triage/task-<id>` | new template and egress policy | nothing: placeholder tokens only | reach anything but its four hostnames; outlive its deadline |
| `agent-tasks` (service) | new, `agent-system` | the triage App private key | be reached by anything but atenet-egress |
| `github-credential-provider` | adds a team-token rule | the triage App private key | give a team actor a user's token, or a user actor a team token |
| `bedrock-finops-proxy` | accepts `t-<team>` atespaces as team principals | (unchanged) | (unchanged) |

`atenet-router`'s allowlist (`INGRESS_SPIFFE_IDS` in `scripts/install_substrate.py`) does not change. Every caller on
it can reach every actor, user workspaces included, so the design keeps new services off it: the actor pulls its task
through atenet-egress instead of being pushed one through the router.

## Flow

```mermaid
sequenceDiagram
    participant G as GitHub
    participant W as github-webhook
    participant Q as DynamoDB agent-tasks
    participant C as workspace-gateway (team controller)
    participant A as actor t-triage/task-<id>
    participant E as atenet-egress
    participant T as agent-tasks
    participant P as github-credential-provider

    G->>W: POST /github/webhook (X-Hub-Signature-256)
    W->>W: verify HMAC on raw body, run intake policy
    W->>Q: put TASK (if delivery and issue event are new)
    W-->>G: 202
    C->>Q: queued tasks (leader replica)
    C->>Q: claim TASK, set deadline
    C->>A: ate-api: create actor task-<id> from template-team-triage
    A->>E: GET /v1/task (placeholder bearer)
    E->>T: actor JWT (aud agent-tasks)
    T-->>A: {repo, issue} for this actor's task only
    A->>E: GET api.github.com/repos/{repo}/issues/{n} (placeholder)
    E->>P: FetchSecret(team-token/api, actor SPIFFE ID) over mTLS
    P-->>E: installation token, issues:read + contents:read, this repo only
    A->>E: model calls via bedrock-finops-proxy (team quota, per-task cap)
    A->>E: POST /v1/task/proposal {labels, duplicate_of, comment}
    E->>T: actor JWT
    T->>T: validate against repo policy (fail closed)
    T->>G: apply: add labels, post or edit one comment (issues:write, this repo)
    C->>A: ate-api: delete actor (done, failed or past deadline)
```

1. **Intake.** GitHub posts to `https://<host>/github/webhook`. The path is outside `/quark8s/` because it is
   registered with GitHub, like `/github/callback`; the route says so. `github-webhook` verifies the signature, runs the
   intake policy and writes a task. It stores `{installation, repo, issue number, action, delivery id}`, never the
   issue text.
2. **Schedule.** The gateway's leader replica already runs the idle controller. A team task controller next to it
   claims a queued task with a conditional update (`queued` to `running`, deadline 15 minutes) and creates the actor
   `task-<task id>` in atespace `t-triage` from `k8s/workspaces/template-team-triage.yaml`, with
   `k8s/workspaces/egress-policy-team-triage.yaml`.
3. **Run.** The triage runner in the actor fetches its task, reads the issue and repository through the injected
   read-only token, calls the model, and posts a proposal.
4. **Apply.** `agent-tasks` validates the proposal and applies what the policy allows. Anything invalid is recorded as
   rejected and nothing is applied.
5. **Clean up.** When the task is done, failed or past its deadline, the controller deletes the actor. A task whose
   actor died is retried once.

## Security mechanisms

### Inbound: is this delivery real, and do we act on it?

The signature check and intake policy are pure functions in `github-webhook`, each rule with its reason, unit-tested at
every boundary.

| Check | Rule | Why |
| --- | --- | --- |
| Secret present | refuse to start without it | fail closed; an empty secret would verify anything signed with "" |
| Body size | at most 1 MiB, read before verifying | issue events are small; bounds memory before any parsing |
| Signature | `X-Hub-Signature-256` = HMAC-SHA256(secret, raw body), constant-time compare | only GitHub (and whoever holds the secret) can create a delivery |
| Event | `issues` with action `opened` or `reopened` | nothing else creates work in this version |
| Installation | `installation.id` is a configured triage installation | a delivery for another installation of the App is ignored |
| Repository | `REPO#<owner>/<name>` exists with `enabled = true` | admins opt repositories in on `/quark8s/admin/agents` |
| Sender | not the triage App's bot account | the agent's own actions can never trigger another run |
| Duplicate delivery | conditional put on `DELIVERY#<X-GitHub-Delivery>` | GitHub redelivers; each delivery makes at most one task |
| Duplicate issue event | conditional put on `ISSUEEVT#<repo>#<number>#<action>#<issue.updated_at>` | `X-GitHub-Delivery` is not covered by the signature, so a replayed body with a new delivery id must still be a no-op |
| Rate | per-repo daily cap and per-sender hourly cap (counters with TTL) | anyone can open issues on a public repository; this bounds spend |
| Kill switch | `CONFIG#global.enabled` and the repo's `enabled` | one switch stops intake |

Deliveries that fail a check get `202` with nothing stored, except a bad signature, which gets `401`; both are logged
with the delivery id and the failing rule, never the body.

### Containment: what the agent can reach

- **Sandbox.** A Substrate actor under gVisor in its own atespace `t-triage`, on the same workers as workspaces.
  Workspace workers can dial only atenet-egress and the kube API (existing NetworkPolicy).
- **Fresh per task.** One actor per task, no durable directory. Nothing an issue makes the agent write survives the
  task.
- **Egress allowlist.** Unlike user workspaces, the team egress policy has no `tlsPassthrough "*"` rule. It has exactly:
  - `api.github.com`: MITM, `Authorization` replaced with `ate-secret://github.quark8s.internal/team-token/api`
  - `github.com`: MITM, `Authorization` replaced with `.../team-token/git-basic` (read-only clone)
  - the bedrock-finops-proxy host: placeholder bearer swapped for an actor JWT (same rule as the `bedrock-users` persona)
  - the agent-tasks host: placeholder bearer swapped for an actor JWT with audience `agent-tasks`
- **Run limits.** 15-minute deadline enforced by the controller deleting the actor; per-task spend cap in the FinOps
  proxy (the actor name is the task, so the proxy can cap per actor); team daily quota.
- **Runner.** The triage runner is fixed code that does the I/O. The model gets only read tools (read issue, list
  labels, search issues, read files from the clone) and returns the proposal as structured output. No shell tool.

### Credentials: what each token can do

A second GitHub App, `quark8s-triage`, separate from the workspace App. Its permissions are the ceiling for every token
it can mint, so a bug in token narrowing cannot exceed them:

| Permission | Level | Why |
| --- | --- | --- |
| `metadata` | read | mandatory |
| `issues` | write | labels and comments; read issues |
| `contents` | read | read code and docs to triage |

No `contents:write`, `pull_requests`, `workflows`, `actions` or org permissions. Org owners install it only on the
repositories they want triaged, separately from the workspace App. Its secret `agent-platform/github-triage-app`
(Secrets Manager) holds the private key and the webhook secret.

| Token | Minted by | Narrowed to | Used by |
| --- | --- | --- | --- |
| agent read token | github-credential-provider | `repositories: [<task repo>]`, `permissions: {issues: read, contents: read, metadata: read}`, 1 hour | injected by atenet-egress into the actor's GitHub calls |
| apply token | agent-tasks | `repositories: [<task repo>]`, `permissions: {issues: write, metadata: read}`, 1 hour | agent-tasks only |

The credential provider maps the caller as it does today, from the actor's SPIFFE ID
(`spiffe://substrate-actor.local/actor/<atespace>/<name>`), with an explicit table:

| Actor | URIs it may fetch | Why |
| --- | --- | --- |
| `u-<id>/*` | `user-token/*`, `bob-key`, `kiro-key` | unchanged |
| `t-triage/task-<id>` with a `running` task | `team-token/*` for that task's repo | read access for the one task |
| `t-*` | not `user-token/*` | a team actor never acts as a user |
| `u-*` | not `team-token/*` | a user never gets the bot's identity |
| anything else | nothing | fail closed |

Because the token reaches only the task's repository and the comment goes back to the same repository, the agent cannot
move content across repository visibility, for example from a private repository into a comment on a public one.

### Output: what reaches GitHub

The proposal schema:

```json
{
  "labels": ["bug", "area/gateway"],
  "duplicate_of": 1234,
  "comment": "Markdown, at most 4000 characters"
}
```

`agent-tasks` applies it through a policy table, pure and unit-tested:

| Field | Rule | Why |
| --- | --- | --- |
| whole proposal | valid JSON matching the schema, unknown fields rejected | fail closed |
| `labels` | each in the repo's allowed set, at most 5; labels are only added, never removed | the agent cannot relabel security or release issues |
| `duplicate_of` | an existing issue in the same repo, not the issue itself; rendered as a sentence in the comment, never acted on | a wrong guess costs a sentence, not a closed issue |
| `comment` | at most 4000 characters; one bot comment per issue (edited on re-run); fixed header naming it as automated triage | bounded noise, clear provenance |
| mentions | every `@name` and `#team` rendered as code | the agent cannot page people |
| images | removed | a Markdown image to an outside URL is an exfiltration channel |
| links | kept only for `https://github.com/<same owner>/<same repo>/...`; others rendered as code | no outbound links planted by the issue author |
| HTML | removed | GitHub sanitizes it, but nothing needs it |
| everything else | not possible: the schema has no close, lock, assign, transfer or edit | the apply token could do some of it; the code never asks |

### Platform: caller identity on every new hop

| Hop | Transport | Caller authenticated by |
| --- | --- | --- |
| GitHub → Envoy → github-webhook | TLS to the NLB, then as today | HMAC signature (above); NetworkPolicy admits only edge-proxy |
| github-webhook → DynamoDB | HTTPS | Pod Identity role: put/update on `agent-tasks`, get on the webhook secret |
| gateway → ate-api | TLS | projected ServiceAccount token (unchanged) |
| actor → atenet-egress → agent-tasks | MITM at egress, then HTTP (Nitro) | actor JWT, audience `agent-tasks`, verified against the Substrate IdP JWKS; atespace must be `t-triage` and the actor name must be the task's |
| atenet-egress → github-credential-provider | mTLS | podidentity cert pinned to atenet-egress (unchanged) |
| actor → atenet-egress → bedrock-finops-proxy | as today | actor JWT; `t-<team>` maps to a team principal |
| agent-tasks → api.github.com | HTTPS | the apply token |

### Network policy

- `github-webhook`: ingress from edge-proxy pods on its container port; egress to DynamoDB and Secrets Manager (public
  443 with the usual `except` list) and the Pod Identity agent. Add it to edge-proxy's egress rule
  (`k8s/platform/network-policy/envoy-gateway.yaml`). `agent-system` is already in the edge listener's namespace
  selector, so no namespace is added there; the HTTPRoute matches only `Exact /github/webhook`.
- `agent-tasks`: ingress from atenet-egress pods only; egress to DynamoDB, Secrets Manager, `api.github.com` (public
  443) and the Pod Identity agent.
- workspace-gateway: egress to DynamoDB already allowed.
- Both go in the `netpol` recipe. `scripts/netpol-probe.py` gets rows for each allow and for the denies that matter:
  github-webhook to ate-api, to KMS, to the router and to a workspace actor; agent-tasks from any pod but atenet-egress;
  a team actor to an arbitrary internet host (denied by its egress policy).

### Abuse, cost and audit

- Spend: per-repo daily task cap at intake, per-task cap and team daily quota in the FinOps proxy, models only through
  tagged application inference profiles (`AGENTS.md`).
- Audit: every task keeps its delivery id, actor, proposal, policy decisions, what was applied and its cost. Prompts are
  in the FinOps proxy's S3 log, as for users. Task items expire after 90 days.
- Kill switch: `CONFIG#global.enabled = false` stops intake (github-webhook), scheduling (controller) and applying
  (agent-tasks); each checks it independently.

## Data

DynamoDB table `agent-tasks`, KMS-encrypted, `prevent_destroy`:

| Item | Fields | Writer |
| --- | --- | --- |
| `TASK#<id>` | repo, issue, action, delivery, status (`queued`, `running`, `proposed`, `applied`, `rejected`, `failed`), deadline, attempts, proposal, decisions, applied, cost, TTL | webhook (create), controller (claim, fail), agent-tasks (proposal, applied) |
| `DELIVERY#<id>`, `ISSUEEVT#...` | TTL 7 days | webhook |
| `REPO#<owner>/<name>` | enabled, allowed labels, daily cap | admin page |
| `COUNT#<repo>#<date>`, `COUNT#<sender>#<hour>` | counter, TTL | webhook |
| `CONFIG#global` | enabled | admin page |

## Changes to existing code

- `services/bedrock-finops-proxy/auth.go`: `identityFromClaims` accepts `u-<id>` (user) and `t-<team>` (team) from an
  explicit table, with tests for both and for everything else. Quota and metering key on the principal; per-actor cap.
- `services/github-credential-provider/server.go`: the actor-to-URI table above, with a test for every row.
- `services/workspace-gateway`: the team task controller (leader only, beside the idle controller), and
  `/quark8s/admin/agents` (`isAdmin`, `adminBar`, settings theme): enabled repos, allowed labels, caps, recent tasks with
  proposal and decisions, the kill switch. The idle controller ignores `t-` atespaces.
- New: `services/github-webhook`, `services/agent-tasks` (each in the CI `go` matrix), `images/team-triage` (base image
  plus the runner), `k8s/workspaces/template-team-triage.yaml`, `k8s/workspaces/egress-policy-team-triage.yaml`.
- Terraform: the `agent-tasks` table, Pod Identity roles, the `agent-platform/github-triage-app` secret, the model's
  application inference profile.
- `scripts/github_app_setup.py`: a `--triage` manifest (permissions above, webhook URL, `issues` event).

## Local kind cluster

GitHub cannot reach a kind cluster. `just kind-triage-replay <owner/repo> <issue>` (planned) signs a synthetic
`issues.opened` delivery with the local webhook secret and posts it, so the whole path runs locally. With
`just kind-github-app`, the triage App can be registered for kind the same way.

## Rollout

1. **Dry run.** Intake, scheduling and the agent run; proposals and policy decisions show on the admin page; nothing
   is applied.
2. **Labels only** on one pilot repository.
3. **Comments**, after reviewing a week of dry-run comments.
4. Other team agents reuse the same intake, controller and apply path with their own template, egress policy and
   proposal schema.

## Open questions

- Actor creation time: if a fresh actor per task is too slow, keep one warm actor per team and reset it between tasks
  (no durable directory, runner restarted), and record that the fresh-actor guarantee became a reset guarantee.
- Whether Substrate's egress denies a hostname with no matching rule when there is no `tlsPassthrough "*"` rule, or the
  policy needs an explicit deny; check before relying on the allowlist, and add a probe either way.
- Runner: Quark's headless task mode or `claude -p` with a fixed tool list.
- Whether the gateway's resume path and the idle controller need changes to tolerate a non-`u-` atespace.
- SAML SSO orgs: installation tokens are not subject to user SSO sessions, but confirm with the org's settings.
