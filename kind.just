# quark8s on a local kind cluster (scripts/kind.py, k8s/kind/), with dev-sso standing in for SSO. Imported by the root
# justfile. Linux uses local Docker. macOS uses its own Colima VM (profile quark8s-kind). Builds workspace
# images locally by default. No AWS. Settings come from .env, which `just install` writes (.env-template lists them).

# Ask for quark8s's settings, save them in .env, and offer to start it. Safe to re-run: it offers what you chose before.
# `just install --defaults` saves the defaults without asking.
[doc("Set quark8s up on this machine: asks for settings, saves them in .env, offers to start it.")]
install *args:
    scripts/install.py {{args}}

# Size, instead of .env's QUARK8S_CPU and QUARK8S_MEMORY, for one run. Example: just kind_cpu=8 kind_memory=12 kind-up
kind_cpu := ""
kind_memory := ""
kind_size := (if kind_cpu != "" { "--cpu " + kind_cpu } else { "" }) + (if kind_memory != "" { " --memory " + kind_memory } else { "" })

# The cluster scripts/kind.py uses: .env's QUARK8S_CLUSTER, or quark8s.
kind_cluster := env("QUARK8S_CLUSTER", "")
kind_context := "kind-" + (if kind_cluster != "" { kind_cluster } else { "quark8s" })

# Create kind cluster `quark8s` (QUARK8S_CLUSTER), install Substrate and quark8s. Safe to re-run. Signs you in as .env's QUARK8S_EMAIL
# unless given. chart: local (this checkout), published (as kind-up-all) or a published version.
# Example: just kind-up jane@example.com quark8s_users
[doc("Create or update the local cluster and quark8s on it.")]
kind-up email="" groups="" chart="local":
    scripts/kind.py {{kind_size}} up --chart {{quote(chart)}} {{ if email != "" { "--email " + quote(email) } else { "" } }} {{ if groups != "" { "--groups " + quote(groups) } else { "" } }}
    echo "kind may be slow to start and load items, please be patient"

# kind-up with the published chart and service images (the newest publish.yml build of this branch, else the release; for this
# checkout's: just kind-up-all "" "" local), plus the optional add-ons: Prometheus and Grafana usage dashboards for /quark8s/admin/resources and
# `just kind-grafana` (kind-monitoring, needs helm), then starts `kind-open` in the foreground until Ctrl-C. Whatever
# else is using QUARK8S_PORT is stopped first; a systemd user service is started again afterwards. GitHub App setup is at
# /quark8s/admin/github (or via QUARK8S_GITHUB_APP_* in .env). Safe to re-run. Example: just kind-up-all jane@example.com
[doc("kind-up with the published chart, plus Prometheus/Grafana usage dashboards, then serve quark8s (kind-open) until Ctrl-C.")]
kind-up-all email="" groups="" chart="published": (kind-up email groups chart) kind-monitoring
    scripts/kind.py open --take-port

# Substrate only (no quark8s, no AWS).
kind-up-substrate:
    scripts/kind.py {{kind_size}} up --substrate-only

# Serve quark8s at http://localhost:<QUARK8S_PORT, or 8080> (local proxy to dev-sso) until Ctrl-C. QUARK8S_LISTEN=all (.env)
# listens on every address.
[doc("Serve quark8s with a startup screen across cluster restarts, until Ctrl-C.")]
kind-open team="":
    scripts/kind.py open {{ if team != "" { "--team " + quote(team) } else { "" } }}

# Serve SSH to workspaces on port 2222 until Ctrl-C, on the address QUARK8S_SSH (.env) calls for: public is every address,
# vpn is QUARK8S_SSH_HOST's, tailscale is this machine's tailnet one. Set it, then run kind-up, first.
[doc("Serve SSH to workspaces on port 2222, until Ctrl-C.")]
kind-ssh team="":
    scripts/kind.py ssh {{ if team != "" { "--team " + quote(team) } else { "" } }}

# Sign every browser in as someone else. Groups are comma-separated; none is a plain user. Until the next kind-up.
# Example: just kind-as jane@example.com quark8s_users
[doc("Sign every browser in as someone else, until the next kind-up.")]
kind-as email groups="" team="":
    scripts/kind.py as {{ quote(email) }} {{ quote(groups) }} {{ if team != "" { "--team " + quote(team) } else { "" } }}

# After an image change and `just kind-up`: move existing workspaces to the new image. Their files are kept; anything
# running in them stops.
[doc("Move existing workspaces to the current image (files kept, running processes stop).")]
kind-migrate team="":
    scripts/kind.py migrate {{ if team != "" { "--team " + quote(team) } else { "" } }}

# Counter actor through the router: increment, sync suspend to rustfs, resume, check its memory survived.
kind-demo:
    scripts/kind.py demo

# Prometheus + Grafana usage dashboards for /quark8s/admin/resources and `just kind-grafana`: kube-prometheus-stack
# sized for kind, about 850 MiB. Needs helm. History starts when this first runs and lasts until the cluster is
# deleted. Undo: helm --kube-context kind-<cluster> -n monitoring uninstall kube-prometheus-stack
[doc("Install Prometheus and Grafana usage dashboards on the local cluster.")]
kind-monitoring:
    helm upgrade --install kube-prometheus-stack kube-prometheus-stack --repo https://prometheus-community.github.io/helm-charts \
        --kube-context {{quote(kind_context)}} --version {{kps_chart_version}} -n monitoring --create-namespace \
        -f k8s/platform/monitoring/values.yaml -f k8s/kind/monitoring/values.yaml --wait --timeout 10m
    kubectl --context {{quote(kind_context)}} apply -f k8s/platform/monitoring/podmonitors.yaml
    scripts/kind.py policies

# Forward Grafana usage dashboards on kind to localhost:3000 and print the admin password. Ctrl-C stops it.
[doc("Forward Grafana usage dashboards on kind to localhost:3000.")]
kind-grafana port="3000":
    @kubectl --context {{quote(kind_context)}} -n monitoring get secret kube-prometheus-stack-grafana -o jsonpath='{.data.admin-password}' | base64 -d | xargs printf 'admin / %s\n'
    kubectl --context {{quote(kind_context)}} -n monitoring port-forward svc/kube-prometheus-stack-grafana {{port}}:80

# Delete the cluster (macOS: stop the VM if no clusters remain). `just kind-down all` also deletes the shared registry and cached images (macOS: the whole VM).
kind-down scope="":
    scripts/kind.py down {{ if scope == "all" { "--all" } else if scope == "" { "" } else { error("scope must be empty or all") } }}
