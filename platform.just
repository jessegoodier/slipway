# slipway on any Kubernetes cluster that meets `just preflight` (docs/install.md). Imported by the root justfile.
# platform.yaml describes the cluster and lists the teams; teams/<team>.yaml has a team's values for charts/slipway, and
# teams/<team>-bedrock.yaml, if there is one, for charts/slipway-bedrock. Git ignores all of them. On EKS from
# infra/terraform, `just aws-config` writes platform.yaml and the *.aws.yaml files next to yours.

# Another file: PLATFORM=other.yaml just ...
export PLATFORM := env("PLATFORM", "platform.yaml")
_platform := "scripts/slipway_platform.py -f " + quote(PLATFORM)

# Check that the cluster can run Substrate and slipway. `just preflight --network` also tests NetworkPolicy with two pods.
preflight *args:
    {{_platform}} preflight {{args}}

# Install or update Substrate, then register the teams of platform.yaml.
platform:
    #!/usr/bin/env bash
    set -euo pipefail
    aws=$([ "$({{_platform}} show installer)" = aws ] && echo true || echo false)
    if $aws; then
        just substrate-db
        # ate-setup keeps an existing egress CA, so a rebuilt cluster keeps the one resumed workspaces trust (egress_ca.py).
        scripts/egress_ca.py restore --context {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}}
    fi
    {{_platform}} up
    if $aws; then
        scripts/egress_ca.py backup --context {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}}
    fi

# Register the teams of platform.yaml. Restarts Substrate's egress gateway if the list changed: open connections drop.
platform-teams:
    {{_platform}} teams

# Only the cluster's NetworkPolicies, after installing monitoring or the website. Check them with scripts/netpol-probe.py.
netpol:
    {{_platform}} policies

# Create a team's missing Secrets. Never replaces one. The first time, pass the OIDC client:
# just team-secrets acme --oidc-client-id <id> --oidc-client-secret-file <file>
[doc("Create a team's missing Secrets. First time: --oidc-client-id <id> --oidc-client-secret-file <file>")]
team-secrets team *args:
    {{_platform}} secrets {{args}} {{quote(team)}}

# Install or upgrade a team's release, and its Bedrock proxy if it has values for one. Extra arguments go to helm.
team-deploy team *args:
    #!/usr/bin/env bash
    set -euo pipefail
    context=$({{_platform}} show context)
    deploy() { # release, chart, values name, helm arguments
        local release=$1 chart=$2 name=$3 f files=(); shift 3
        for f in "teams/$name.aws.yaml" "teams/$name.yaml"; do [ ! -f "$f" ] || files+=(-f "$f"); done
        [ ${#files[@]} -gt 0 ] || return 1
        helm --kube-context "$context" upgrade --install "$release" "$chart" -n slipway-{{team}} "${files[@]}" --wait --timeout 10m "$@"
    }
    [ -f teams/{{team}}.yaml ] || { echo "write teams/{{team}}.yaml first: docs/install.md" >&2; exit 1; }
    deploy slipway charts/slipway {{team}} {{args}}
    if [ -f teams/{{team}}-bedrock.yaml ] || [ -f teams/{{team}}-bedrock.aws.yaml ]; then
        deploy slipway-bedrock charts/slipway-bedrock {{team}}-bedrock
    fi

# Install or upgrade every team that has values and an OIDC client, and say what the others need.
teams-deploy:
    #!/usr/bin/env bash
    set -euo pipefail
    context=$({{_platform}} show context)
    for team in $({{_platform}} show teams); do
        if [ ! -f "teams/$team.yaml" ]; then
            echo "$team: not deployed. Write teams/$team.yaml (docs/install.md), then: just team-secrets $team ... && just team-deploy $team" >&2
        elif ! kubectl --context "$context" -n "slipway-$team" get secret slipway-oidc >/dev/null 2>&1; then
            echo "$team: not deployed. It needs its Secrets: just team-secrets $team --oidc-client-id <id> --oidc-client-secret-file <file>" >&2
        else
            just team-secrets "$team"
            just team-deploy "$team"
        fi
    done

# Move a team's workspaces to the images its release deploys. Files are kept; anything running in them stops.
team-migrate team:
    kubectl --context "$({{_platform}} show context)" -n slipway-{{team}} exec deployment/workspace-gateway -- /workspace-gateway migrate

# What turning on oidc.enforceIdToken would have refused, and how old forwarded tokens got (docs/id-token-enforcement.md).
team-id-token-report team since="24h":
    #!/usr/bin/env bash
    set -euo pipefail
    kc="kubectl --context $({{_platform}} show context) -n slipway-{{team}}"
    gw=$($kc logs -l app=workspace-gateway --since={{since}} --tail=-1 --max-log-requests=10)
    op=$($kc logs -l app=oauth2-proxy --since={{since}} --tail=-1 --max-log-requests=10)
    # Go durations (1h2m3.5s, -4m0s) in seconds.
    secs='def secs: (if startswith("-") then -1 else 1 end) as $sign | ltrimstr("-")
      | capture("^((?<h>[0-9]+)h)?((?<m>[0-9]+)m)?((?<s>[0-9.]+)s)?$") | $sign * ((.h // "0" | tonumber) * 3600 + (.m // "0" | tonumber) * 60 + (.s // "0" | tonumber));'
    echo "== Requests enforcement refuses (logged once a minute per user and reason). Want: none."
    jq -Rr 'fromjson? | select(.msg == "id token check failed") | .reason' <<<"$gw" | sort | uniq -c | sort -rn
    echo "== ID token lifetimes the issuer sets (want all over 1h, twice oauth2-proxy's 30m cookie_refresh):"
    jq -Rr 'fromjson? | select(.msg == "id token ok") | .lifetime' <<<"$gw" | sort | uniq -c
    echo "== Least remaining validity seen when a token was forwarded (want well above 0):"
    jq -Rsr "$secs"' [split("\n")[] | fromjson? | select(.msg == "id token ok")] | sort_by(.remaining | secs) | .[:5][]
      | "\(.remaining) remaining, \(.age) old: \(.email)"' <<<"$gw"
    echo "== oauth2-proxy session refreshes (want refreshes, and no 'not refreshed' or fatal errors):"
    for pattern in "Refreshing session" "Session not refreshed" "Unable to refresh session" "Fatal refresh error"; do
        printf '%6s  %s\n' "$(grep -c "$pattern" <<<"$op" || true)" "$pattern"
    done

# Copy a team's Secrets and database into a private directory (scripts/team_state.py). Restoring: docs/install.md.
team-save team dir:
    scripts/team_state.py --context "$({{_platform}} show context)" save {{quote(dir)}} {{quote(team)}}

# ---- Tests

# Vet and race-test every service. The tests that need PostgreSQL get one in a container for the run.
services-test:
    #!/usr/bin/env bash
    set -euo pipefail
    db=$(scripts/test-db.sh start)
    trap 'scripts/test-db.sh stop "$db"' EXIT
    export TEST_DATABASE_URL=$(scripts/test-db.sh url "$db")
    for s in shared workspace-gateway github-credential-provider bedrock-finops-proxy; do
        (cd services/$s && go vet ./... && go test -race -count=1 ./...)
    done

# Lint and render both charts offline.
charts-test:
    scripts/chart_test.py

# Two teams on the local cluster: both work, and neither reaches the other (scripts/two_team_test.py). Makes the cluster.
[doc("End-to-end test of two teams on kind, with NetworkPolicy probes.")]
kind-test:
    QUARK8S_TEAMS=acme,globex QUARK8S_SSH=vpn QUARK8S_SSH_HOST=127.0.0.1 scripts/kind.py up --email jane@example.org --groups quark8s_users,quark8s_admins
    scripts/two_team_test.py
    scripts/netpol-probe.py --context {{quote(kind_context)}}

# The on-prem path (platform.yaml, S3 storage, a real OIDC issuer) on a throwaway kind cluster. Delete the local cluster first.
onprem-test:
    scripts/onprem_test.py
