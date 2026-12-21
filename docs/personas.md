# Orchestrators, tools and access

Open **Dashboard** and choose **Quark**, **T3 Code** or **Paperclip** at `/quark8s/setup`. All three use the same persistent
Linux home and VSCodium editor. You must pick one, including when creating an extra workspace.
The dashboard shows the selected app, installed tools, image and update status.

To change apps, save your work and choose **Switch orchestrator** in Dashboard or Settings.
Confirm the restart. This stops running tasks and applies the latest version for your persona.
Open the workspace again to start the selected app. Your files stay in `/home/dev`. Each app keeps
its own history and schedule. Only the active app runs. T3 signs the browser in
with a one-time pairing token. Switching workspaces affects all tabs in the browser profile.

A persona selects the installed tools. Your SSO groups determine your team default.

| Persona | Assigned to | Tools |
| --- | --- | --- |
| `base` | Everyone else | Claude Code, Codex, Kiro, Bob, VSCodium |
| `engineering` | `quark8s_profile_engineering` | Same tools as `base` |
| `sre` | Admin-created extras only | Base plus Pi, AWS CLI, Google Cloud CLI and Azure CLI. Bring your own credentials. |

Sign in from the workspace with `claude auth login`, `codex login --device-auth` and `kiro-cli login`. SRE
workspaces also support `/login` inside `pi`. Run `bob` to review its terms, and save its API key on the settings page.
Instead of `kiro-cli login`, users with Kiro Pro or higher can save a Kiro API key on the settings page.

## Paperclip and scheduled work

Open Paperclip and name your organization. Add an agent, assign it a routine and enable a schedule.
Each workspace keeps its own board and database in `~/.paperclip`. Your workspace sign-in grants
access to that board. Anyone with access to the workspace can use it.

While Paperclip is selected, the workspace checks active routines, eligible agent heartbeats, issue
monitor checks and scheduled retries. A running or queued agent keeps it awake. If the next task
is less than five minutes away, the workspace stays up. Otherwise the gateway aims to resume it
two minutes before that task. Frequent heartbeats can keep a workspace running continuously.

Scheduled wakes require a running cluster, available capacity and fresh SSO. Sign in again after
SSO expires. A webhook or a plugin's own timer cannot wake a sleeping workspace through this check.
After switching back to Paperclip, open it once so the gateway can read its schedule again.

## Amazon Bedrock

With the Bedrock add-on ([install.md](install.md#bedrock)), membership in one of the team's `bedrock.groups` at workspace
creation enables Claude Code through the metered proxy. The gateway stores this grant per workspace. An engineer in both
groups gets engineering tools and Bedrock with any orchestrator. Admin rights alone grant no Bedrock. Bedrock is off unless
you turn it on (`bedrock.enabled`), and then nobody is granted it but those groups.

Changing group membership affects future claims. Existing grants persist across retries, image updates and
orchestrator switches. To revoke an existing grant, remove the group and retire the granted workspace.
Back up files before removing a workspace.


## How someone gets a persona

1. They sign in, and their groups come with them (from your SSO, or from `.env` on a local cluster).
2. They create their workspace. The rules are checked in order, and the **first one whose group they are in wins**. With no
   match they get `base`.
3. The workspace keeps that persona. Changing the rules or their groups later only affects new workspaces.

An admin can choose a persona when creating a main workspace, and add extra workspaces under
**Advanced settings → New workspace**. SRE is available only for extra workspaces. The rules in force are listed there too, under **Persona rules**.

## Make someone an admin

Admin rights are separate from personas. They come from the group `quark8s_admins`, and joining or leaving it doesn't change
anyone's workspace: an admin's persona comes from their other groups, like anyone else's.

| Groups                                                           | Admin? | Persona       |
| ---------------------------------------------------------------- | ------ | ------------- |
| `quark8s_users`                                                  | no     | `base`        |
| `quark8s_users`, `quark8s_admins`                                | yes    | `base`        |
| `quark8s_users`, `quark8s_profile_engineering`                   | no     | `engineering` |
| `quark8s_users`, `quark8s_profile_engineering`, `quark8s_admins` | yes    | `engineering` |

- **Local cluster:** put `quark8s_admins` in `QUARK8S_GROUPS` in `.env`, then run `just kind-up`.
- **Hosted:** the groups are the team's `adminGroups`. Add people to one in your SSO. It takes effect when their sign-in refreshes
  (about 30 minutes), or sooner if they sign in again.

Don't write a persona rule for `quark8s_admins`: that would tie the two together again.

## Change the rules on a local cluster

The rules are `QUARK8S_PERSONAS` in `.env`: `group=persona`, separated by commas.

```sh
QUARK8S_PERSONAS=quark8s_profile_engineering=engineering,data_team=base
```

Set them with `just install` (under advanced settings) or edit `.env`, then run `just kind-up`.

A local cluster has no real sign-in: everyone who opens it is the one person in `QUARK8S_EMAIL`, in the groups in
`QUARK8S_GROUPS`. An admin can create a separate `sre` workspace under **Advanced settings → New workspace**.

To see what someone else would get, `just kind-as jane@example.com quark8s_profile_engineering` signs you in as them until
the next `just kind-up`.

## Hosted

Each team has its own rules, in its values for [charts/slipway](../charts/slipway/values.yaml) (`teams/<team>.yaml`). Nothing is
inferred from a group's name.

| Value | Decides |
| --- | --- |
| `oidc.allowedGroups` | Who can sign in |
| `personaGroups` | Which persona a new workspace gets: ordered `{group, persona}` rules |
| `workspaces.defaultPersona` | The persona of everyone else |
| `adminGroups` | Who is an admin |
| `multiWorkspaceGroups` | Who else may use extra workspaces |
| `bedrock.groups` | Whose new workspaces may use Bedrock |

`just team-deploy <team>` applies them. Groups and their members are managed in your SSO, not in quark8s. **Admin → Groups**
shows who was in what when they last visited.

## Add, change or remove a persona

A persona is a name and the image it runs, under `workspaces` in the team's values:

```yaml
workspaces:
  personas: { base: base, engineering: base, sre: sre, data: data }
  images:
    data: { repository: registry.example.com/slipway/workspace-data, digest: "sha256:..." }
personaGroups:
  - { group: data_team, persona: data }
```

1. Build the image from one of this repository's ([images](../images/README.md)). It must be pullable without a login.
2. Add the persona's tools to the summary in `services/workspace-gateway/setup.go` and test all three orchestrators.
3. Run `just team-deploy <team>`, then `just team-migrate <team>` for workspaces already on a persona you changed.

The chart renders each persona's template from one file, `charts/slipway/files/workspaces/template.yaml`. Leave its `volumes`
and `volumeMounts` alone, or workspaces can't move between personas. On a local cluster, add the persona to the chart's own
`values.yaml` and run `just kind-up`.

Before removing a persona, remove its rules and move its workspaces to another:

```sh
kubectl -n slipway-<team> exec deployment/workspace-gateway -- /workspace-gateway migrate -assign OLD=NEW
```

This keeps the files in `/home/dev` and stops anything running in the workspace.
