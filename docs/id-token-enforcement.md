# ID token enforcement

The gateway trusts `X-Forwarded-Email` from oauth2-proxy. Its NetworkPolicy admits only oauth2-proxy, and
`idtoken.go` also requires proof in the protocol: the user's OIDC ID token, which oauth2-proxy forwards as
`Authorization: Bearer`, must verify against the issuer's keys, name oauth2-proxy's client as audience, be unexpired
and carry the same email, and its groups claim (`oidc.groupsClaim`) must contain every group in `X-Forwarded-Groups`.

**The chart turns this on by default** (`oidc.enforceIdToken: true`). With it off the check only logs (shadow mode), so a pod
that got past the NetworkPolicy could sign in as anyone, and as an admin, by sending the headers. This page is for an issuer
whose tokens the check refuses: how to see why, and fix it without locking people out.

## Why the session refresh matters

oauth2-proxy forwards the ID token stored in the session. It replaces it only when it refreshes the session, on the
first request after `cookie_refresh`. Providers issue ID tokens for about 1 to 2 hours, so that must be well under an hour, or
the forwarded token is past its `exp` for most of the day and a strict check refuses it.

## How it is set up

| Piece | Setting | Effect |
| :-- | :-- | :-- |
| oauth2-proxy `cookie_refresh` | `30m` | oauth2-proxy refreshes the session, and with it the ID token, on the first request after 30 minutes, **before** it proxies that request (`storedSessionLoader.refreshSessionIfNeeded`, v7.15.6). A forwarded token is therefore at most 30 minutes old, inside any provider's lifetime of 1h or more. A refresh the issuer answers with `invalid_grant` (user disabled, session revoked) clears the session, so access ends within 30 minutes. |
| oauth2-proxy `cookie_expire` | `13h` | A session unused for a working day signs in again. Each refresh renews the cookie. |
| `ID_TOKEN_EXPIRY_GRACE` | `0` | `exp` is checked strictly. |
| Gateway, enforce mode | `reauthOnFailure` (idtoken.go) | If a token is expired anyway, a page load (GET or HEAD with `Sec-Fetch-Mode: navigate`) is sent to `/oauth2/start?rd=<same page>` for a fresh sign-in, at most once every 5 minutes per browser (cookie `t4_reauth`, never forwarded to the workspace). fetch, XHR and WebSocket requests get 401 because they can't follow a redirect to the identity provider; the page's next load signs in. Any other failure (no token, bad signature, wrong email, JWKS unreachable) gets a 401 page with a sign-in link. |
| kind | `oidc.enforceIdToken: false` in `k8s/kind/values.yaml` | dev-sso sends no ID token, so kind stays in shadow mode. |

## With an issuer you haven't checked

1. **Deploy with enforcement off.** Set `oidc.enforceIdToken: false` in `teams/<team>.yaml` and run `just team-deploy <team>`.
   NetworkPolicy is then the only check, so keep this short.
2. **Collect evidence.** Sign in and use it for an hour or two, better a working day, then run
   `just team-id-token-report <team>` (or with `72h` after it). It shows:
   - the reasons enforce mode would have refused a request. Want **none** for real users. `token expired` means
     refreshes are not renewing the ID token (see step 3). `no Authorization header` from a real user means a path
     bypasses oauth2-proxy. `forwarded groups are not in the token's groups claim` from a real user (the log line's
     `groups_not_in_token` names them) means oauth2-proxy found those groups somewhere other than the ID token, such
     as the userinfo endpoint, or `oidc.groupsClaim` is wrong: have the issuer put the groups
     in the ID token, or fix the setting.
   - the ID token lifetimes the issuer sets. Want all **over 1h**, at least twice `cookie_refresh`. If they are shorter,
     lower `cookie_refresh` to under half the lifetime and repeat this step.
   - the least remaining validity of a forwarded token. Want it **well above 0**.
   - oauth2-proxy's refresh outcomes. Want `Refreshing session` lines, and **no** `Session not refreshed` or
     `Fatal refresh error` lines.
3. **If refreshes don't renew the ID token:**
   - `Session not refreshed ... no refresh token available`: the issuer gives oauth2-proxy no refresh token. Enable
     the refresh-token grant on the OIDC client, or add `offline_access` to `oidc.scope` if the provider requires it, then
     repeat step 2.
   - Refreshes succeed but tokens still expire: the provider returns no new `id_token` on refresh, and oauth2-proxy
     keeps the old one. Configure the client to return one; the enforce-mode re-sign-in redirect is only a fallback.
   - `Fatal refresh error ... invalid_grant` for active users: the provider rotates refresh tokens and rejects reuse.
     oauth2-proxy's cookie session store has no lock, so two parallel requests from one browser can refresh with the
     same token. Move oauth2-proxy to its Redis session store (`session_store_type = "redis"`, which locks refreshes)
     or allow a reuse grace window at the provider, then repeat step 2.
4. **Enforce.** Remove `oidc.enforceIdToken: false` and deploy again. Check the gateway logs for `id token check failed` with
   `enforce=true` for an hour.

The identity provider is assumed to be available. If it is down, refreshes fail without being fatal, so the session
keeps its old token, and enforce mode refuses requests once that token expires, at most about 30 minutes plus the
token's lifetime later. A new key the gateway hasn't cached is fetched once (go-oidc refetches the JWKS for an unknown
`kid`).
