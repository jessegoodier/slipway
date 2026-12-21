#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "rich>=15.0.0",
# ]
# ///

"""Prove the cluster's NetworkPolicies are enforced: try every flow in PROBES and fail if any result differs.

Policies that are accepted are not necessarily enforced (vpc-cni ignores what it can't map), so this dials real TCP
connections from inside the real pods' network namespaces:

  pod:<ns>/<label-selector>  an ephemeral busybox container in the first Running pod that matches (it shares the pod's
                             network namespace, so the pod's own policies apply). Ephemeral containers can't be removed;
                             they stay in the pod spec, terminated, until the pod is next replaced. A probe pod with the
                             same labels would be adopted by the Deployment's ReplicaSet instead.
  new:<ns>                   a throwaway unlabeled pod (app=netpol-probe): what any new or mislabeled pod in that
                             namespace gets, i.e. the namespace's default posture.

Each result is "open" (connected), "refused" (reachable, nothing listening) or "blocked" (timed out: policy drop).
An "allow" expectation needs open/refused; "deny" needs blocked. New pods wait 20 s first: vpc-cni's standard mode
allows all traffic until it has programmed the pod's policies.

The tables below are the network policy, written as tests: the cluster's (k8s/platform/network-policy/) and each team's
(charts/slipway/templates/networkpolicies.yaml), for every namespace labelled slipway.dev/team. Change them with the
policies, never to make a run pass. Optional components that aren't installed are skipped, and listed.

Examples:
  ./scripts/netpol-probe.py
  ./scripts/netpol-probe.py --context kind-quark8s
  ./scripts/netpol-probe.py --only workspaces      # sources whose spec contains "workspaces"
"""

import argparse
import json
import re
import subprocess
import sys
import tempfile
import time
import uuid
from concurrent.futures import ThreadPoolExecutor

from rich.console import Console
from rich.table import Table

IMAGE = "public.ecr.aws/docker/library/busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
SECURITY = {
    "runAsUser": 65534,
    "runAsGroup": 65534,
    "runAsNonRoot": True,
    "allowPrivilegeEscalation": False,
    "capabilities": {"drop": ["ALL"]},
    "seccompProfile": {"type": "RuntimeDefault"},
}
REQUIRED = ("workspace-gateway", "github-credential-provider", "oauth2-proxy")
DEV_SSO = "app.kubernetes.io/component=dev-sso"
console = Console(width=None if sys.stdout.isatty() else 200)

# --- Sources ---------------------------------------------------------------------------------------------------------
WORKER = "pod:ate-workspaces/ate.dev/worker-pool=workspace"  # gVisor worker: runs untrusted agent code
EGRESS = "pod:ate-system/app=atenet-egress"  # dials what workspaces ask for
ENVOY = "pod:envoy-gateway-system/gateway.envoyproxy.io/owning-gateway-name=edge"
ENVOY_CTL = "pod:envoy-gateway-system/control-plane=envoy-gateway"
PROMETHEUS = "pod:monitoring/app.kubernetes.io/name=prometheus"
GRAFANA = "pod:monitoring/app.kubernetes.io/name=grafana"
PODCERT = "pod:podcertificate-controller-system/app=podcertificate-controller"
NEW_WORKSPACES = "new:ate-workspaces"
OUTSIDER = "new:default"  # a namespace without policies: any compromised pod elsewhere in the cluster

# --- Targets ---------------------------------------------------------------------------------------------------------
KUBE_API = "svc:default/kubernetes:443"
DNS = "svc:kube-system/kube-dns:53"
INTERNET = "ip:1.1.1.1:443"
INTERNET_80 = "ip:1.1.1.1:80"
IMDS = "ip:169.254.169.254:80"
KUBELET = "node:10250"
NODE_EXPORTER = "node:9100"
ROUTER = "svc:ate-system/atenet-router:8444"
EGRESS_GW = "svc:ate-system/atenet-egress:443"
ATE_API = "pod:ate-system/app=ate-api-server:443"
ATE_POSTGRES = "pod:ate-system/app=postgres:5432"
IDP = "svc:ate-system/idp:443"
ENVOY_T = "pod:envoy-gateway-system/gateway.envoyproxy.io/owning-gateway-name=edge:10443"
XDS = "svc:envoy-gateway-system/envoy-gateway:18000"
PROMETHEUS_T = "svc:monitoring/kube-prometheus-stack-prometheus:9090"
GRAFANA_T = "pod:monitoring/app.kubernetes.io/name=grafana:3000"
# Prometheus scrapes pod IPs (endpoints), never ClusterIPs, and its egress rule is the cluster's addresses, so probe the pod.
KSM = "pod:monitoring/app.kubernetes.io/name=kube-state-metrics:8080"
WEBSITE = "pod:website/app=website:8080"

Probe = tuple[str, str, str, str]  # (source, target, expect, why)

# Every source also implicitly must not reach anything not listed as allow; the deny rows pick the targets an attacker on
# that source would want most.
CLUSTER_PROBES: list[Probe] = [
    # Outsider: every internal service refuses a pod that isn't its named client.
    (OUTSIDER, PROMETHEUS_T, "deny", "Prometheus has no auth: only Grafana and the gateways"),
    (OUTSIDER, GRAFANA_T, "deny", "Grafana: port-forward only"),
    (OUTSIDER, KSM, "deny", "kube-state-metrics: only Prometheus"),
    (OUTSIDER, XDS, "deny", "xDS config server: only the Envoy proxies"),
    (OUTSIDER, WEBSITE, "deny", "website: only Envoy"),
    (OUTSIDER, EGRESS_GW, "deny", "egress gateway: only workers (Substrate policy)"),
    (OUTSIDER, ENVOY_T, "allow", "the public listener is open by design"),
    (NEW_WORKSPACES, DNS, "allow", "namespace baseline: DNS"),
    (NEW_WORKSPACES, KUBE_API, "deny", "namespace baseline: default deny"),
    (NEW_WORKSPACES, INTERNET, "deny", "namespace baseline: default deny"),
    (NEW_WORKSPACES, EGRESS_GW, "deny", "only worker-pool pods may use the egress gateway"),
    # Workers: actor traffic leaves through atunnel -> atenet-egress; the worker itself needs only that and the kube API.
    (WORKER, EGRESS_GW, "allow", "actor egress goes through atenet-egress"),
    (WORKER, KUBE_API, "allow", "ateworker watches ClusterTrustBundles"),
    (WORKER, DNS, "allow", "DNS"),
    (WORKER, INTERNET, "deny", "a gVisor escape must not get a direct internet path"),
    (WORKER, IMDS, "deny", "node credentials"),
    (WORKER, ATE_API, "deny", "Substrate admits workers only through atelet"),
    (WORKER, ATE_POSTGRES, "deny", "Substrate's database: only its API server"),
    (WORKER, PROMETHEUS_T, "deny", "default deny"),
    (WORKER, KUBELET, "deny", "default deny"),
    # atenet-egress: dials any address a workspace names, so this is what keeps workspaces off the internal network.
    (EGRESS, INTERNET, "allow", "workspaces reach the internet"),
    (EGRESS, ATE_API, "allow", "egress policies and actor tokens"),
    (EGRESS, KUBE_API, "deny", "a workspace must not reach the kube API"),
    (EGRESS, KUBELET, "deny", "nor a node"),
    (EGRESS, IMDS, "deny", "nor node credentials"),
    (EGRESS, ATE_POSTGRES, "deny", "nor Substrate's database"),
    (EGRESS, PROMETHEUS_T, "deny", "nor Prometheus"),
    # Envoy edge proxies: internet-facing, reach only their route backends and xDS.
    (ENVOY, WEBSITE, "allow", "route backend"),
    (ENVOY, XDS, "allow", "config from the controller"),
    (ENVOY, KUBE_API, "deny", "default deny"),
    (ENVOY, INTERNET, "deny", "no outbound internet"),
    (ENVOY_CTL, KUBE_API, "allow", "controller"),
    (ENVOY_CTL, INTERNET, "deny", "default deny"),
    # Monitoring.
    (PROMETHEUS, KSM, "allow", "scrape"),
    (PROMETHEUS, NODE_EXPORTER, "allow", "scrape"),
    (PROMETHEUS, KUBELET, "allow", "scrape"),
    (PROMETHEUS, GRAFANA_T, "allow", "scrape"),
    (PROMETHEUS, KUBE_API, "allow", "service discovery"),
    (PROMETHEUS, INTERNET, "deny", "scrapes the cluster only"),
    (GRAFANA, PROMETHEUS_T, "allow", "datasource"),
    (GRAFANA, KUBE_API, "allow", "dashboard/datasource sidecars"),
    (GRAFANA, INTERNET, "deny", "no plugin installs or update checks"),
    # Third-party agents.
    (PODCERT, KUBE_API, "allow", "signs PodCertificateRequests"),
    (PODCERT, INTERNET, "deny", "the cluster's pod-identity CA has no business outside"),
]


def team_probes(team: str, others: list[str]) -> list[Probe]:
    """One team's namespace (charts/slipway/templates/networkpolicies.yaml), and what it must not reach in the others'."""
    ns = f"slipway-{team}"
    new = f"new:{ns}"
    gateway, gateway_t = f"pod:{ns}/app=workspace-gateway", f"svc:{ns}/workspace-gateway:8080"
    creds, creds_t = f"pod:{ns}/app=github-credential-provider", f"svc:{ns}/github-credential-provider:50051"
    sso, sso_t = f"pod:{ns}/app=oauth2-proxy", f"pod:{ns}/app=oauth2-proxy:http"
    ssh = f"pod:{ns}/app=ssh-gateway"
    bedrock, bedrock_t = f"pod:{ns}/app=bedrock-finops-proxy", f"svc:{ns}/bedrock-proxy:8080"
    postgres, postgres_t = f"pod:{ns}/app=postgres", f"pod:{ns}/app=postgres:5432"
    rows: list[Probe] = [
        (OUTSIDER, gateway_t, "deny", "gateway trusts identity headers; only oauth2-proxy may call it"),
        (OUTSIDER, creds_t, "deny", "GitHub tokens: only atenet-egress"),
        (OUTSIDER, bedrock_t, "deny", "Bedrock spend: only atenet-egress"),
        (OUTSIDER, sso_t, "deny", "oauth2-proxy: only the edge (no SSO bypass from inside)"),
        (OUTSIDER, postgres_t, "deny", "the team's database: only the team's services"),
        (new, DNS, "allow", "namespace baseline: DNS"),
        (new, KUBE_API, "deny", "namespace baseline: default deny"),
        (new, INTERNET, "deny", "namespace baseline: default deny"),
        (new, gateway_t, "deny", "namespace baseline: default deny"),
        (new, creds_t, "deny", "namespace baseline: default deny"),
        (new, postgres_t, "deny", "namespace baseline: default deny"),
        (WORKER, gateway_t, "deny", "default deny"),
        (WORKER, postgres_t, "deny", "default deny"),
        (EGRESS, creds_t, "allow", "credentials for workspaces; the provider checks the team"),
        (EGRESS, bedrock_t, "allow", "Bedrock for workspaces; the proxy checks the actor's token"),
        (EGRESS, gateway_t, "deny", "a workspace must not reach a gateway"),
        (EGRESS, sso_t, "deny", "nor sign-in"),
        (EGRESS, postgres_t, "deny", "nor a database"),
        # workspace-gateway: Substrate owner, internet-facing through oauth2-proxy.
        (gateway, ROUTER, "allow", "CONNECT tunnels to actors"),
        (gateway, ATE_API, "allow", "ate-api (provisioning)"),
        (gateway, postgres_t, "allow", "its database"),
        (gateway, INTERNET, "allow", "GitHub OAuth, OIDC JWKS"),
        (gateway, INTERNET_80, "deny", "HTTPS only"),
        (gateway, KUBE_API, "deny", "the gateway uses ate-api, not the kube API"),
        (gateway, IMDS, "deny", "node credentials"),
        (gateway, creds_t, "deny", "not a client of the credential provider"),
        (gateway, bedrock_t, "deny", "not a client of the Bedrock proxy"),
        (gateway, PROMETHEUS_T, "allow", "admin resources page"),
        (gateway, KSM, "deny", "Prometheus only, not what it scrapes"),
        (gateway, ATE_POSTGRES, "deny", "workspaces are managed through Substrate's API"),
        # ssh-gateway: takes SSH connections from outside.
        (ssh, ROUTER, "allow", "CONNECT tunnels to actors"),
        (ssh, postgres_t, "allow", "SSH keys and who may use them"),
        (ssh, INTERNET, "deny", "it has no business outside"),
        (ssh, ATE_API, "deny", "it must not manage workspaces"),
        (ssh, KUBE_API, "deny", "default deny"),
        (ssh, gateway_t, "deny", "the gateway trusts identity headers; only oauth2-proxy may call it"),
        (ssh, creds_t, "deny", "not a client of the credential provider"),
        # github-credential-provider: GitHub App key and user tokens.
        (creds, postgres_t, "allow", "the tokens it serves"),
        (creds, INTERNET, "allow", "GitHub API"),
        (creds, INTERNET_80, "deny", "HTTPS only"),
        (creds, KUBE_API, "deny", "default deny"),
        (creds, IMDS, "deny", "node credentials"),
        (creds, ATE_API, "deny", "default deny"),
        (creds, gateway_t, "deny", "default deny"),
        # bedrock-finops-proxy (charts/slipway-bedrock).
        (bedrock, postgres_t, "allow", "limits and spend"),
        (bedrock, INTERNET, "allow", "Bedrock"),
        (bedrock, IDP, "allow", "actor JWT JWKS"),
        (bedrock, KUBE_API, "deny", "default deny"),
        (bedrock, ATE_API, "deny", "default deny"),
        (bedrock, gateway_t, "deny", "default deny"),
        # oauth2-proxy: SSO in front of the gateway.
        (sso, gateway_t, "allow", "its only upstream"),
        (sso, INTERNET, "allow", "OIDC provider"),
        (sso, INTERNET_80, "deny", "HTTPS only"),
        (sso, KUBE_API, "deny", "default deny"),
        (sso, postgres_t, "deny", "default deny"),
        # The bundled database dials nobody.
        (postgres, INTERNET, "deny", "it only answers"),
        (postgres, gateway_t, "deny", "it only answers"),
        (ENVOY, sso_t, "allow", "route backend"),
        (ENVOY, gateway_t, "deny", "must go through oauth2-proxy"),
        (ENVOY, postgres_t, "deny", "default deny"),
        (GRAFANA, gateway_t, "deny", "default deny"),
    ]
    # Another team's namespace is out of reach for every service, whichever of them is compromised.
    for other in others:
        their = f"slipway-{other}"
        for source in (gateway, creds, sso, ssh, bedrock, postgres):
            for target in (
                f"svc:{their}/workspace-gateway:8080",
                f"svc:{their}/github-credential-provider:50051",
                f"pod:{their}/app=postgres:5432",
                f"pod:{their}/app=oauth2-proxy:http",
            ):
                rows.append((source, target, "deny", "another team"))
    return rows


KUBECTL = ["kubectl"]


def kubectl(*args: str, check: bool = True) -> str:
    r = subprocess.run([*KUBECTL, *args], capture_output=True, text=True, check=False)
    if check and r.returncode:
        sys.exit(f"kubectl {' '.join(args)}: {r.stderr.strip()}")
    return r.stdout.strip()


def first_pod(ns: str, selector: str) -> dict:
    pods = json.loads(
        kubectl(
            "get",
            "pods",
            "-n",
            ns,
            "-l",
            selector,
            "--field-selector=status.phase=Running",
            "-o",
            "json",
        )
    )
    if not pods["items"]:
        sys.exit(f"no Running pod in {ns} matches {selector}")
    return pods["items"][0]


def resolve(target: str) -> tuple[str, str]:
    kind, rest = target.split(":", 1)
    if kind == "ip":
        return tuple(rest.rsplit(":", 1))  # type: ignore[return-value]
    if kind == "node":
        nodes = json.loads(kubectl("get", "nodes", "-o", "json"))["items"]
        ip = next(a["address"] for a in nodes[0]["status"]["addresses"] if a["type"] == "InternalIP")
        return ip, rest
    ref, port = rest.rsplit(":", 1)
    ns, name = ref.split("/", 1)
    if kind == "svc":
        return kubectl("get", "svc", "-n", ns, name, "-o", "jsonpath={.spec.clusterIP}"), port
    pod = first_pod(ns, name)
    if not port.isdigit():  # a container port's name
        ports = [p for c in pod["spec"]["containers"] for p in c.get("ports", [])]
        port = str(next(p["containerPort"] for p in ports if p.get("name") == port))
    return pod["status"]["podIP"], port


def script(dials: list[tuple[str, str]]) -> str:
    # busybox nc: exit 0 = connected; "refused" = reachable; anything else (timeout) = dropped by policy.
    lines = [
        f'o=$(nc -w 3 {ip} {port} </dev/null 2>&1 >/dev/null) && echo "{ip}:{port} open" || '
        f'{{ case "$o" in *efused*) echo "{ip}:{port} refused";; *) echo "{ip}:{port} blocked";; esac; }}'
        for ip, port in dials
    ]
    return "\n".join(lines)


def run_source(source: str, dials: list[tuple[str, str]]) -> dict[str, str]:
    kind, rest = source.split(":", 1)
    name = f"netpol-probe-{uuid.uuid4().hex[:6]}"
    if kind == "new":
        ns = rest
        overrides = {
            "spec": {
                "containers": [
                    {
                        "name": name,
                        "image": IMAGE,
                        "command": ["sleep", "600"],
                        "securityContext": SECURITY,
                    }
                ]
            }
        }
        kubectl(
            "run",
            name,
            "-n",
            ns,
            f"--image={IMAGE}",
            "--restart=Never",
            "--labels=app=netpol-probe",
            f"--overrides={json.dumps(overrides)}",
        )
        try:
            kubectl(
                "wait",
                "-n",
                ns,
                f"pod/{name}",
                "--for=condition=Ready",
                "--timeout=120s",
            )
            time.sleep(20)  # vpc-cni standard mode: allow-all until the pod's policies are programmed
            out = kubectl("exec", "-n", ns, name, "--", "sh", "-c", script(dials))
        finally:
            kubectl("delete", "pod", "-n", ns, name, "--wait=false", check=False)
    else:
        ns, selector = rest.split("/", 1)
        pod = first_pod(ns, selector)["metadata"]["name"]
        with tempfile.NamedTemporaryFile("w", suffix=".json") as f:
            json.dump({"securityContext": SECURITY}, f)
            f.flush()
            kubectl(
                "debug",
                "-n",
                ns,
                pod,
                f"--image={IMAGE}",
                "-c",
                name,
                "--profile=restricted",
                f"--custom={f.name}",
                "--",
                "sh",
                "-c",
                script(dials),
            )
        for _ in range(60):
            statuses = json.loads(kubectl("get", "pod", "-n", ns, pod, "-o", "json"))["status"].get(
                "ephemeralContainerStatuses", []
            )
            if any(s["name"] == name and "terminated" in s["state"] for s in statuses):
                break
            time.sleep(2)
        out = kubectl("logs", "-n", ns, pod, "-c", name)
    return dict(line.rsplit(" ", 1) for line in out.splitlines() if line.strip())


def teams() -> list[str]:
    found = json.loads(kubectl("get", "namespaces", "-l", "slipway.dev/team", "-o", "json"))["items"]
    return sorted(n["metadata"]["labels"]["slipway.dev/team"] for n in found)


def present(spec: str) -> bool:
    """False for an optional component that isn't installed."""
    kind, rest = spec.split(":", 1)
    if kind in ("ip", "node"):
        return True
    if kind == "new":
        return bool(kubectl("get", "namespace", rest, "--ignore-not-found", "-o", "name"))
    ns, name = re.sub(r":[^/:]+$", "", rest).split("/", 1)
    if kind == "svc":
        return bool(kubectl("get", "svc", "-n", ns, name, "--ignore-not-found", "-o", "name"))
    running = ["-l", name, "--field-selector=status.phase=Running", "-o", "name"]
    return bool(kubectl("get", "pods", "-n", ns, *running))


def choose(only: str) -> list[Probe]:
    ids = teams()
    if not ids:
        sys.exit("no namespace has the label slipway.dev/team: register the teams first")
    probes = [*CLUSTER_PROBES]
    for team in ids:
        probes += team_probes(team, [t for t in ids if t != team])
        for app in REQUIRED:
            if not present(f"pod:slipway-{team}/app={app}"):
                sys.exit(f"team {team}: {app} is not running")
        if present(f"pod:slipway-{team}/{DEV_SSO}"):  # kind's stand-in has no issuer to reach
            probes = [p for p in probes if p[:2] != (f"pod:slipway-{team}/app=oauth2-proxy", INTERNET)]
    probes = [p for p in probes if only in p[0]]
    specs = sorted({spec for p in probes for spec in p[:2]})
    with ThreadPoolExecutor(8) as ex:
        missing = {spec for spec, there in zip(specs, ex.map(present, specs), strict=True) if not there}
    if missing:
        console.print("[yellow]not installed, skipped:[/] " + ", ".join(sorted(missing)))
    return [p for p in probes if not missing.intersection(p[:2])]


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--only", default="", help="run only sources whose spec contains this text")
    ap.add_argument("--context", help="kubeconfig context")
    args = ap.parse_args()

    if args.context:
        KUBECTL.extend(["--context", args.context])
    probes = choose(args.only)
    addr = {t: resolve(t) for t in {p[1] for p in probes}}
    by_source: dict[str, list[tuple[str, str]]] = {}
    for src, tgt, _, _ in probes:
        by_source.setdefault(src, []).append(addr[tgt])
    with (
        console.status(f"probing from {len(by_source)} sources..."),
        ThreadPoolExecutor(8) as ex,
    ):
        results = dict(zip(by_source, ex.map(lambda s: run_source(s, by_source[s]), by_source)))

    table = Table(title="NetworkPolicy probes")
    for col in ("source", "target", "expect", "got", "", "why"):
        table.add_column(col)
    failures = 0
    for src, tgt, expect, why in probes:
        got = results[src].get(":".join(addr[tgt]), "missing")
        ok = (got == "blocked") if expect == "deny" else got in ("open", "refused")
        failures += not ok
        table.add_row(src, tgt, expect, got, "[green]ok[/]" if ok else "[red bold]FAIL[/]", why)
    console.print(table)
    if failures:
        console.print(f"[red bold]{failures} of {len(probes)} probes did not match the policy[/]")
        sys.exit(1)
    console.print(f"[green]all {len(probes)} probes match the policy[/]")


if __name__ == "__main__":
    main()
