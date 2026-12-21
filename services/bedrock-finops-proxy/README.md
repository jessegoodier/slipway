# bedrock-finops-proxy

Claude Code (Bedrock mode) in each user's Substrate actor calls Bedrock through this service. It is the only part of quark8s that
uses AWS, and an add-on: one per team, from [charts/slipway-bedrock](../../charts/slipway-bedrock/values.yaml)
([setup](../../docs/install.md#bedrock)). Its AWS side: `infra/terraform/envs/eks-quark8s-1/finops.tf`.

```
actor (Claude Code) --Authorization: placeholder--> atenet-egress (http rule: replace with actor JWT)
  --> bedrock-proxy.slipway-<team>:8080 (verify JWT, quota, SigV4 as per-user invoker session) --> bedrock-runtime us-east-1
```

## Auth

The egress gateway mints an actor JWT natively via `EgressPolicy` `replaceHeaders[].actorJwt` (no external credential provider is required for Bedrock calls).

* Claims: `iss` = `https://idp.ate-system.svc` (live `ATE_API_ACTOR_JWT_ISSUER`), `sub` = `actor/<atespace>/<name>`,
  `aud` = the audiences the policy names (always an array), `exp`/`nbf`/`iat`/`jti`, and `actor.ate.dev` {atespace, actorName, actorUID}.
  ES256 by default. Lifetime 300 to 3600 s; the gateway reuses a token until a third of its life is left.
* Keys: `https://idp.ate-system.svc/openid/v1/jwks` (Service `ate-system/idp:443`). Its cert is from the
  `servicedns.podcert.ate.dev/identity` signer; the Deployment projects that ClusterTrustBundle.
* The proxy accepts only `aud` ∋ `bedrock-proxy`, `sub` = `actor/<team>-u-<id>/<name>` of its own team that matches `actor.ate.dev`
  (this rejects `worker-for-actor/...` tokens), ES256/RS256. User id = atespace minus `<team>-u-`. Headers are never echoed back.

The rule `workspace-gateway` adds to a granted actor's `EgressPolicy` (`charts/slipway/files/workspaces/egress-rules-bedrock.yaml`):

```yaml
- http:
    hostnames: ["bedrock-proxy.slipway-<team>.svc.cluster.local"]
    ports: {numbers: [8080]}
    effects:
      replaceHeaders:
        - header: Authorization
          prefix: "Bearer "
          actorJwt: {audiences: ["bedrock-proxy"], expirationSeconds: 900}
```

Claude Code env (ActorTemplate/supervisor): `CLAUDE_CODE_USE_BEDROCK=1`, `AWS_REGION=us-east-1`,
`ANTHROPIC_BEDROCK_BASE_URL=http://bedrock-proxy.slipway-<team>.svc.cluster.local:8080`,
`AWS_BEARER_TOKEN_BEDROCK=placeholder` (makes Claude Code send `Authorization: Bearer placeholder`),
`ANTHROPIC_MODEL=us.anthropic.claude-sonnet-5-5`, plus `ANTHROPIC_DEFAULT_{SONNET,OPUS,HAIKU}_MODEL` so aliases and
background calls stay on the allowlist.

No image sets Pi up for this proxy any more, but it works by hand: Pi's native `amazon-bedrock` provider takes the same
`AWS_BEARER_TOKEN_BEDROCK=placeholder` and `AWS_REGION`, plus `AWS_BEDROCK_FORCE_HTTP1=1` (the AWS SDK defaults to an HTTP/2
handler; this service and the egress `http` rule speak HTTP/1.1) and this service as
`providers["amazon-bedrock"].baseUrl` in `~/.pi/agent/models.json`. It calls only `ConverseStream`.

## Routes

Claude Code sends the first four through `ANTHROPIC_BEDROCK_BASE_URL` (read from its bundle); `converse-stream` is for Pi:

| Route | Proxy behaviour |
| :-- | :-- |
| `POST /model/{id}/invoke`, `/invoke-with-response-stream` | auth, allowlist, quota, SigV4, metering, ledger, prompt log |
| `POST /model/{id}/converse-stream` | same as invoke. 400 for `serviceTier` other than `default`, `performanceConfig.latency` other than `standard`, or any `guardrailConfig` (Converse takes these in the body, not as headers) |
| `POST /model/{id}/count-tokens` | auth, allowlist, SigV4 pass-through; no quota or metering. AWS lists CountTokens as **unsupported** on bedrock-runtime for these models, so Bedrock answers with an error and Claude Code falls back on its own. |
| `GET /inference-profiles` | Claude Code's control-plane `ListInferenceProfiles` also uses the base URL; answered locally with the two allowed profiles |
| anything else (non-streaming `converse`, ...) | 404 |

Allowed models: families that are priced (`meter.go`) and have an application inference profile in
`MODEL_PROFILES` (claude-sonnet-5-5, claude-opus-5-5, claude-haiku-5-5). Clients may send `us.anthropic.<family>`,
`global.anthropic.<family>` or `anthropic.<family>`; the proxy always calls the profile ARN (AGENTS.md). Others get 403
`AccessDeniedException`. `service_tier` other than `default` gets 400. Only `Content-Type`/`Accept`
are forwarded upstream; `X-Amzn-Bedrock-*` (guardrails, tier) are dropped.

## Quota, metering, data

* Pre-flight: the user's spend today (UTC) `>= limit` returns **403**, `X-Amzn-Errortype: DailyQuotaExceeded`,
  body `{"message":"DailyQuotaExceeded: ... Do not retry."}`. Never 429. Limit = `users.daily_limit_usd`, else `DEFAULT_DAILY_LIMIT_USD` (10).
  Overshoot by in-flight turns is accepted.
* Streams: every chunk is decoded. `amazon-bedrock-invocationMetrics` (in the final chunk) gives the token counts;
  the 1h/5m cache-write split comes from the Anthropic `usage.cache_creation`. If the client hangs up first, the
  proxy charges what `message_start`/`message_delta` reported and marks the ledger row `partial`.
* ConverseStream: only the closing `metadata` event carries usage (`inputTokens` excludes cache tokens, as with
  invocationMetrics; `cacheDetails[].ttl` gives the 1h/5m split). A stream that ends before it is recorded with zero
  cost and `partial`.
* Pricing (`meter.go`, `pricingVersion`) uses Global CRIS = first-party rates, Geo (`us.`) +10%, cache write 1.25x/2x,
  and cache read 0.05x. Verify rates against the current AWS Bedrock pricing page.
* Database: the team's PostgreSQL, as login `bedrock` ([schema](../shared/db/migrations/0001_init.sql)): `bedrock_spend` per user
  and day, `bedrock_activity` per actor (`in_flight`, `last_at`), `bedrock_ledger` per call, and reads `daily_limit_usd` and
  `prompt_log_opt_out` from `users`. A crashed pod leaks `in_flight` +1, so the idle controller treats `in_flight > 0` with an
  old `last_at` as stale.
* Prompt logs, when `promptLogBucket` is set: `s3://<bucket>/prompts/date=YYYY-MM-DD/user=<id>/<hhmmss>-<reqid>.json`
  (request body + response body or decoded stream events, capped at 16 MiB), encrypted and expired by the bucket's own settings (Terraform: SSE-KMS, 90 days). On unless
  `prompt_log_opt_out`. Account-wide Bedrock invocation logging stays off.

## Billing attribution (CUR 2.0)

Each call is signed as a session of `eks-quark8s-1-bedrock-invoker` (`BEDROCK_INVOKER_ROLE_ARN`), assumed from the
proxy's own AWS identity (an access key, web identity or EKS Pod Identity) once per user per hour with session name `<id>` and session tag `user-id=<id>`. The trust
policy rejects an AssumeRole without the tag. Only the user id reaches AWS billing; map it to an email through the users
table (`users.email`). The AWS-side setup is manual (payer account, Billing console):

1. CUR 2.0 data export: tick **Include caller identity (IAM principal) allocation data**. Rows then carry
   `line_item_iam_principal` = `arn:aws:sts::<acct>:assumed-role/eks-quark8s-1-bedrock-invoker/<id>`.
2. Cost allocation tags: activate the IAM principal tag `user-id` (it appears in the console only after a tagged call
   has been billed). CUR then has `iamPrincipal/user-id`, and Cost Explorer can group by it.

Expect attribution only from when both are on (backfill unverified).

## Run

`just services-test` runs the tests, and `just team-deploy <team>` installs the add-on when `teams/<team>-bedrock.yaml` exists.
