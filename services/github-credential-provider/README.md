# github-credential-provider

Lets git and `gh` in a workspace act as the user without the token ever entering the sandbox. It is a
Substrate CredentialProvider (`FetchSecret`, `credprovider/`, vendored from v1.0.0) that atenet-egress calls when it
MITMs github.com / api.github.com. Each team has its own, from [charts/slipway](../../charts/slipway/values.yaml).

```
actor: git (extraHeader Authorization: Basic placeholder) / gh (GH_TOKEN=placeholder -> Authorization: token placeholder)
  -> atenet-egress https rule (charts/slipway/files/workspaces/egress-policy.yaml), replaceHeaders credentialUri
  -> FetchSecret(uri, actor SPIFFE ID) over mTLS -> github-credential-provider.slipway-<team>:50051
  -> github_tokens (decrypt; refresh if needed) -> header value -> github.com / api.github.com
```

| URI (`ate-secret://<team>.quark8s.internal/...`) | Policy prefix | Returned |
| :-- | :-- | :-- |
| `user-token/git-basic` (github.com) | `Basic ` | `base64("x-access-token:" + ghu_…)` |
| `user-token/api` (api.github.com) | `token ` | `ghu_…` |
| `bob/api-key` (api.us-east.bob.ibm.com) | `apikey ` | the user's Bob API key (saved by workspace-gateway's `/quark8s/bob`) |
| `kiro/api-key` (Kiro's hosts, `charts/slipway/files/workspaces/egress-rules-kiro-api-key.yaml`) | `Bearer ` | the user's Kiro API key (saved by workspace-gateway's `/quark8s/kiro`). Only users who saved one have the rule. |
| `openrouter/api-key` (OpenRouter's hosts, `charts/slipway/files/workspaces/egress-rules-openrouter.yaml`) | `Bearer ` | the user's OpenRouter API key (saved by workspace-gateway's `/quark8s/openrouter`). Only users who saved one have the rule. |
| `anthropic/api-key` (`api.anthropic.com`, `charts/slipway/files/workspaces/egress-rules-anthropic.yaml`) | *(none, `x-api-key`)* | the user's Anthropic API key (saved by workspace-gateway's `/quark8s/anthropic`). Only users who saved one have the rule. |
| `openai/api-key` (`api.openai.com`, `charts/slipway/files/workspaces/egress-rules-openai.yaml`) | `Bearer ` | the user's OpenAI API key (saved by workspace-gateway's `/quark8s/openai`). Only users who saved one have the rule. |

* **Caller.** TLS 1.3, servicedns serving cert (SAN `github-credential-provider.slipway-<team>.svc`, which
  atenet-egress checks against the address in `--credential-provider`), client cert required, chained to the
  podidentity trust bundle and carrying `spiffe://cluster.local/ns/ate-system/sa/atenet-egress`. A NetworkPolicy also
  admits only atenet-egress pods.
* **User.** Only from the actor SPIFFE ID the gateway verified: `spiffe://substrate-actor.local/actor/<team>-u-<id>/<name>`
  → `<id>` (same rule as bedrock-finops-proxy). URIs never name a user. Other atespaces, other teams' included → `PermissionDenied`;
  unknown URI, user not connected, reauthorization needed, or no saved API key → `NotFound`. atenet-egress answers 403 for both.
  Database or GitHub trouble → `Unavailable` (503, retryable).
* **Storage.** The team's PostgreSQL, as login `credentials`: `github_tokens` and `api_keys`, written first by
  workspace-gateway. Values are sealed with AES-256-GCM under the team's key, with the purpose and the user authenticated
  (`services/shared/sealed`), so one copied to another user or purpose doesn't open.
* **Refresh** (GitHub's single-use refresh tokens, docs/github-app.md). With < 30 min left, the token is still
  served and a refresh starts in the background. Only below 1 min does the request wait. One refresh per token
  version across replicas: a lease (`lease_until`, 45 s) on the row's `version`. The refresh runs detached
  from the request and persists the new pair (`version + 1`, conditional on the old one) before anyone uses it.
  The write is retried for the rest of the lease, and SIGTERM waits for it. A reconnect meanwhile bumps the version,
  so the refresh result is dropped. `bad_refresh_token` sets `status = reauth_required`. The user then
  reconnects at `/quark8s/github/connect`.
* **Logs** carry the user id, URI and outcome, never tokens or GitHub response bodies.

`just services-test` runs the tests, and `just team-deploy <team>` deploys it.
