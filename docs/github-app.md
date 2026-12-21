# GitHub App for agent workspaces

quark8s uses one GitHub App with **user access tokens** (user-to-server). Workspaces act as the user who authorized the app, limited to the overlap of the app's permissions, the repositories it is installed on, and that user's own access.

The GitHub App is **optional at deploy time** and each team has its own. Runtime only ever needs `slug`, `client_id`, and `client_secret`—the app's private key (`private_key_pem`) is never stored in the cluster.

## Ways to configure

Both `workspace-gateway` and `github-credential-provider` resolve the GitHub App dynamically (no pod restarts required) in this order:

1. **In-app Admin UI (`/quark8s/admin/github`, primary setup flow):**
   - Admins can **create a new GitHub App** via GitHub's [App Manifest flow](https://docs.github.com/en/apps/sharing-github-apps/registering-a-github-app-from-a-manifest) or **connect an existing app / rotate its client secret**.
   - Saved in the team's database (`github_app`), with `client_secret` encrypted.
   - Right after creating an app, `/quark8s/admin/github` displays a one-time `.env` snippet so you can persist the credentials locally if desired.
2. **Kubernetes Secret `slipway-github-app` in the team's namespace (GitOps / Helm / Argo CD / `.env`; another name: `githubApp.existingSecret`):**
   - Both deployments mount it (`optional: true`) at `/run/github-app` (`GITHUB_APP_SECRET_DIR`) with flat keys:
     - `client-secret` (required secret key)
     - `client-id` (or plain env var `GITHUB_APP_CLIENT_ID`)
     - `slug` (optional, or plain env var `GITHUB_APP_SLUG`)
   - Because the secret is volume-mounted rather than injected via `secretKeyRef` env vars, secret rotations from Argo CD, External Secrets Operator, SealedSecrets, or SOPS take effect live without restarting pods.
   - Locally, setting `QUARK8S_GITHUB_APP_SLUG`, `QUARK8S_GITHUB_APP_CLIENT_ID`, and `QUARK8S_GITHUB_APP_CLIENT_SECRET` in `.env` (see [`.env-template`](../.env-template)) makes `just kind-up` write the Secret for every local team (`scripts/github_app_secret.py`).

The app is **private** by default: only the account or organization that owns it can install it, so users can connect repositories in that account or organization only. Check **Public app** on `/quark8s/admin/github` when quark8s users need it on their own accounts or other organizations. Public means anyone who finds the app's page can install it on *their* account—that gives them no access to quark8s (which has its own sign-in) and gives quark8s's users nothing they couldn't already reach.

## Quick start

1. Install the team ([install.md](install.md)), or run `just kind-up-all`.
2. Open `/quark8s/admin/github` as an admin, enter a unique app name (and optional GitHub organization), and click **Create GitHub App on GitHub**.
   - If you also access Kind over Tailscale or another URL, set `QUARK8S_URL` in `.env` before `just kind-up-all` so both callback URLs are registered on the app.
3. Click **Install GitHub App** to install it on your account or organization and choose its repositories.
4. On `/quark8s/settings`, click **Connect GitHub**.

## GitOps (Helm & Argo CD)

The Secret's flat keys align directly with External Secrets Operator, SealedSecrets, and SOPS—no JSON templating is needed:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: slipway-github-app
  namespace: slipway-acme
type: Opaque
stringData:
  slug: my-quark8s
  client-id: Iv23li...
  client-secret: <from ESO / SealedSecrets / SOPS>
```

## Manifest settings & permissions

| Setting                         | Value                                                      | Reason                                                                          |
| :------------------------------ | :--------------------------------------------------------- | :------------------------------------------------------------------------------ |
| `public`                        | `false` (checked: `true`)                                  | Only the owning account or org can install it unless **Public app** is checked. |
| `request_oauth_on_install`      | `false`                                                    | Users authorize through the platform's own flow, not at install time.           |
| User-to-server token expiration | **on**                                                     | Not a manifest field. It is the default for new apps; see "Token expiry" below. |
| `redirect_url`                  | `<public-url>/quark8s/admin/github/callback`               | Manifest conversion callback on `workspace-gateway`.                            |
| `callback_urls`                 | `<public-url>/github/callback` for each URL in `PUBLIC_URL` | User OAuth redirect of `workspace-gateway`. Editable later on GitHub.           |
| `setup_url`                     | `<public-url>/quark8s/settings`                            | Redirect after installation.                                                    |

### Permissions (repository-level only; no organization or account permissions)

| Permission      | Level | Why the agents need it                                                                                                                                                                                                                            |
| :-------------- | :---- | :------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| `metadata`      | read  | Mandatory for every app. Repo listing and basic info.                                                                                                                                                                                             |
| `contents`      | write | Clone/fetch and push branches and commits over HTTPS.                                                                                                                                                                                             |
| `pull_requests` | write | Open, update and comment on PRs; read review comments.                                                                                                                                                                                            |
| `issues`        | write | Read and comment on issues. PR comments also use the issues API, and agents get tasks from issues.                                                                                                                                                |
| `workflows`     | write | GitHub rejects any push that touches `.github/workflows/*` without it. Without it, agents fail on CI-config changes. It is sensitive: an agent can change what CI runs and which secrets it uses. Rely on branch protection and required reviews. |
| `checks`        | read  | Read check runs and annotations for a PR to fix failures.                                                                                                                                                                                         |
| `actions`       | read  | Read workflow runs, job logs and artifacts. Read-only, so agents cannot re-run or dispatch workflows.                                                                                                                                             |
| `statuses`      | read  | Read commit statuses from CI systems that don't use check runs.                                                                                                                                                                                   |

Deliberately **not** requested: `administration`, `secrets`, `variables`, `environments`, `deployments`, `packages`, `members` and everything at org level. Adding a permission later makes GitHub ask every installation owner (and re-prompt users) to accept the upgrade.

## Installing and choosing repositories

Install it on any account or org (**Install GitHub App** on `/quark8s/admin/github` or `/quark8s/settings/advanced`). An org owner must approve if a non-owner starts it.

- **Start with "Only select repositories"** (a pilot set), not "All repositories". Even with user tokens, the installation sets the ceiling: a user's token can only reach repos where the app is installed *and* the user has access. A narrow install limits blast radius while the platform is new.
- Widen later in *Org settings → GitHub Apps → Configure*.
- Because the app can push to `.github/workflows` (see `workflows` above), exclude repos where agent-written CI changes aren't acceptable, or protect their default branches.

## SAML SSO

If an org (or its enterprise) enforces SAML SSO, GitHub requires the user to have **an active SSO session each time they authorize a GitHub App**. Without one, the app is blocked from the org. A session can be started via `https://github.com/orgs/<org>/sso`. Consequences for the platform:

- After connecting, `workspace-gateway` names the orgs SSO blocked and links their sign-in. If org repos return 404 or 403 right after authorizing, this is the first thing to check.
- Apps authorized before SSO was enabled must be re-authorized.
- GitHub's docs do not specify how long an already-issued user token survives after the SSO session expires; verify this behavior with your organization's SAML settings.

## How users authorize

The platform runs a standard GitHub App web-application flow, using `client_id` and `client_secret`:

1. Redirect the user to `https://github.com/login/oauth/authorize?client_id=<client_id>&redirect_uri=<public-url>/github/callback&state=<csrf>`.
2. GitHub redirects back with `code`. The gateway posts `client_id`, `client_secret`, `code` and `redirect_uri` to `https://github.com/login/oauth/access_token`.
3. The response has `access_token` (`ghu_…`, 8 h) and `refresh_token` (`ghr_…`, 6 months). The gateway stores them encrypted in the team's database.

Do not send a `scope`; user-to-server token permissions come from the app and the user, not OAuth scopes.

Implemented in `services/workspace-gateway/github.go` (users open `/quark8s/github/connect` once), `services/workspace-gateway/github_app.go` (admin setup at `/quark8s/admin/github`), and `services/github-credential-provider` (injection through the egress gateway, refresh rotation).

### Token expiry and refresh-token rotation

User-to-server token expiration is **on by default for new apps**. Access tokens last 8 hours (`expires_in: 28800`). Refresh tokens last 6 months (`15897600`).

Refresh with `POST https://github.com/login/oauth/access_token` (`client_id`, `client_secret`, `grant_type=refresh_token`, `refresh_token`). **Refresh tokens are single-use.** Each refresh returns a new access token *and* a new refresh token, and the old pair stops working. So:

- Persist the new refresh token *before* handing out the new access token, and serialize refreshes per user (a lease on the user's row). Two concurrent refreshes will invalidate one of them.
- If a refresh token lapses (6 months idle) or is lost, the user must authorize again.
- To confirm the setting on an existing app: *App settings → Optional features → User-to-server token expiration* should say "Opt-out" is available (i.e. currently opted in).

## Rotating the client secret or deleting the app

- **Rotate client secret:** In GitHub (*Developer settings → GitHub Apps → Edit → Client secrets → Generate a new client secret*), then save the new secret either in `/quark8s/admin/github` (**Connect existing app or rotate client secret**) or by updating Secret `slipway-github-app` (via GitOps or `.env`). Both services pick up the new secret without downtime, then you can delete the old client secret on GitHub. Existing user tokens remain valid.
- **Delete the app:** *Developer settings → GitHub Apps → Edit → Advanced → Delete GitHub App*. This uninstalls the app everywhere and invalidates all issued user and refresh tokens. Then click **Remove in-app config** on `/quark8s/admin/github` (or remove Secret `slipway-github-app`). Re-creating an app produces a new `client_id`, so users must click **Connect GitHub** again.
