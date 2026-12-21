#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///
"""The cluster side of slipway, from platform.yaml (platform.example.yaml): what every team's release needs but may not create.

preflight  Checks that the cluster can run Substrate and slipway. --network also starts two pods in a temporary namespace to
           check that NetworkPolicy is enforced.
up         Installs or updates Substrate at the pinned release (k8s/substrate/release.json), then does `teams`.
teams      Registers the teams of platform.yaml: namespaces, the router's clients, credential providers, Substrate owners,
           the worker pool and the cluster's NetworkPolicies. Changes Substrate itself only when the list changed, because
           that restarts atenet-egress: open outbound connections of every team's workspaces drop.
policies   Only the NetworkPolicies (after installing monitoring, say). Namespaces that don't exist are skipped.
secrets    Creates the Secrets one team's release needs, if they are missing. Never replaces one.

Then install each team's release: helm upgrade --install slipway charts/slipway -n slipway-<team> -f <team>.yaml
kind.py and install_substrate.py use this file as a module.
"""

import argparse
import base64
import contextlib
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from dataclasses import dataclass, field
from pathlib import Path

import substrate_release
import yaml
from rich.console import Console

console = Console()
ROOT = Path(__file__).resolve().parent.parent
RELEASE = substrate_release.load()
CACHE = Path.home() / ".cache/quark8s"
SRC = CACHE / f"substrate-{RELEASE.commit[:7]}"  # upstream, never patched
ATE = CACHE / f"kubectl-ate-{RELEASE.commit[:7]}"
WORKERS_NAMESPACE = "ate-workspaces"
PROBE_IMAGE = "registry.k8s.io/e2e-test-images/agnhost:2.53"


# ---- platform.yaml


@dataclass(frozen=True)
class Team:
    """Every name slipway uses outside the team's namespace (docs/multi-team-helm.md). services/shared/team must agree."""

    id: str

    def __post_init__(self) -> None:
        if not isinstance(self.id, str) or not re.fullmatch(r"[a-z0-9]{1,12}", self.id):
            raise SystemExit(f"team id {self.id!r}: use 1 to 12 lowercase letters or digits, in quotes")

    @property
    def namespace(self) -> str:
        return f"slipway-{self.id}"

    @property
    def router_clients(self) -> list[str]:
        return [
            f"spiffe://cluster.local/ns/{self.namespace}/sa/{sa}"
            for sa in ("workspace-gateway", "ssh-gateway")
        ]

    @property
    def credential_provider(self) -> dict:
        return {
            "name": f"{self.id}.quark8s.internal",
            "address": f"github-credential-provider.{self.namespace}.svc:50051",
        }

    @property
    def substrate_owner(self) -> str:
        return f"user:system:serviceaccount:{self.namespace}:workspace-gateway"


@dataclass(frozen=True)
class Platform:
    context: str
    teams: tuple[Team, ...]
    workers: dict = field(default_factory=dict)
    substrate: dict = field(default_factory=dict)
    # [{cidr, port}] of the Kubernetes API as this cluster's CNI sees it; empty: found with kube_api().
    kube_api: tuple[dict, ...] = ()
    cluster_cidrs: tuple[str, ...] = ("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16")


KEYS = {
    "": {"context", "teams", "workers", "substrate", "network"},
    "workers": {"replicas", "cpu", "memory", "cpuRequest", "nodeSelector", "image"},
    "substrate": {
        "installer",
        "imageRepo",
        "imageTag",
        "snapshotLocation",
        "storage",
        "postgresStorageClass",
    },
    "substrate.storage": {"endpoint", "region", "pathStyle", "existingSecret"},
    "network": {"kubeApi", "clusterCidrs"},
}


def parse(data: dict) -> Platform:
    def known(where: str, value: dict) -> dict:
        if not isinstance(value, dict):
            raise SystemExit(f"platform.yaml: {where} must be a mapping")
        if extra := set(value) - KEYS[where]:
            raise SystemExit(f"platform.yaml: unknown {where or 'setting'} {', '.join(sorted(extra))}")
        return value

    known("", data)
    for where in ("workers", "substrate", "network"):
        known(where, data.get(where) or {})
    known("substrate.storage", (data.get("substrate") or {}).get("storage") or {})
    if (data.get("substrate") or {}).get("installer", "s3") not in ("s3", "aws"):
        raise SystemExit("platform.yaml: substrate.installer is s3 or aws")
    teams = []
    for t in data.get("teams") or []:
        if not isinstance(t, dict) or set(t) != {"id"}:
            raise SystemExit("platform.yaml: each team is {id: <team>}")
        teams.append(Team(t["id"]))
    if not data.get("context") or not teams or len(set(teams)) != len(teams):
        raise SystemExit("platform.yaml needs context, and teams with different ids")
    network = data.get("network") or {}
    return Platform(
        context=data["context"],
        teams=tuple(teams),
        workers=data.get("workers") or {},
        substrate=data.get("substrate") or {},
        kube_api=tuple(network.get("kubeApi") or ()),
        cluster_cidrs=tuple(network.get("clusterCidrs") or Platform.cluster_cidrs),
    )


# ---- Substrate's settings for the teams


def ingress_spiffe_ids(teams: tuple[Team, ...]) -> str:
    """Clients atenet-router lets reach workspaces: `kubectl ate proxy`, and each team's gateways."""
    return ",".join(
        ["spiffe://cluster.local/ns/ate-system/sa/atenet-client"]
        + [i for t in teams for i in t.router_clients]
    )


def credential_providers(teams: tuple[Team, ...]) -> str:
    return json.dumps([t.credential_provider for t in teams], separators=(",", ":"))


SLIPWAY_OWNER = re.compile(r"user:system:serviceaccount:slipway-[a-z0-9]+:workspace-gateway")


def owner_bindings(bindings: list[dict], teams: tuple[Team, ...]) -> list[dict]:
    """The global access policy's bindings with exactly these teams' gateways as owners, as creating an atespace needs global
    owner. Whoever else it names stays."""
    kept = []
    for b in bindings:
        members = [m for m in b.get("members", []) if not SLIPWAY_OWNER.fullmatch(m)]
        if members:
            kept.append({**b, "members": members})
    ours = [t.substrate_owner for t in teams]
    for b in kept:
        if b.get("role") == "owner":
            b["members"] += ours
            return kept
    return [*kept, {"role": "owner", "members": ours}]


# ---- The cluster


class Cluster:
    def __init__(self, context: str):
        self.context = context

    def out(self, *args: str, stdin: str | None = None) -> tuple[int, str, str]:
        r = subprocess.run(
            ["kubectl", "--context", self.context, *args],
            input=stdin,
            text=True,
            capture_output=True,
            check=False,
        )
        return r.returncode, r.stdout.strip(), r.stderr.strip()

    def run(self, *args: str, stdin: str | None = None) -> str:
        code, stdout, stderr = self.out(*args, stdin=stdin)
        if code:
            raise SystemExit(f"kubectl {' '.join(args[:4])}: {stderr[-1500:]}")
        return stdout

    def json(self, *args: str) -> dict:
        return json.loads(self.run(*args, "-o", "json"))

    def apply(self, docs: list[dict]) -> None:
        if docs:
            self.run("apply", "--server-side", "--force-conflicts", "-f", "-", stdin=yaml.safe_dump_all(docs))

    def exists(self, kind: str, name: str, namespace: str | None = None) -> bool:
        code, _, stderr = self.out(*(["-n", namespace] if namespace else []), "get", kind, name)
        if code and "NotFound" not in stderr:
            raise SystemExit(stderr)
        return code == 0

    def ate(self, *args: str, stdin: str | None = None) -> tuple[int, str, str]:
        kubectl_ate()
        r = subprocess.run(
            [str(ATE), "--context", self.context, *args],
            input=stdin,
            text=True,
            capture_output=True,
            check=False,
        )
        return r.returncode, r.stdout.strip(), r.stderr.strip()


def checkout() -> Path:
    """Cached upstream checkout at the pinned commit."""
    r = subprocess.run(
        ["git", "-C", str(SRC), "rev-parse", "HEAD"], capture_output=True, text=True, check=False
    )
    if not (SRC / ".git").is_dir() or r.stdout.strip() != RELEASE.commit:
        shutil.rmtree(SRC, ignore_errors=True)
        CACHE.mkdir(parents=True, exist_ok=True)
        subprocess.run(["git", "clone", "-q", substrate_release.UPSTREAM, str(SRC)], check=True)
        subprocess.run(["git", "checkout", "-q", RELEASE.commit], cwd=SRC, check=True)
    substrate_release.check_checkout(SRC, RELEASE)
    return SRC


def kubectl_ate() -> Path:
    if not ATE.exists():
        subprocess.run(["go", "build", "-o", str(ATE), "./cmd/kubectl-ate"], cwd=checkout(), check=True)
    return ATE


def namespace_docs(teams: tuple[Team, ...]) -> list[dict]:
    return [
        {
            "apiVersion": "v1",
            "kind": "Namespace",
            "metadata": {
                "name": t.namespace,
                "labels": {
                    "slipway.dev/team": t.id,  # cluster NetworkPolicies select on it
                    "slipway.dev/public-routes": "true",  # the edge Gateway accepts its HTTPRoutes
                    "ate.dev/api-access": "true",  # Substrate's NetworkPolicy lets it reach ate-api
                    "pod-security.kubernetes.io/enforce": "restricted",
                },
            },
        }
        for t in teams
    ]


def worker_pool_docs(workers: dict) -> list[dict]:
    """One pool every team's workspaces share. Its limits are its capacity: the sum of the workspaces' limits that fit on one
    worker (Substrate reads limits only). Memory is requested in full, so that the node never evicts a worker."""
    missing = {"replicas", "cpu", "memory"} - set(workers)
    if missing:
        raise SystemExit(f"platform.yaml: workers needs {', '.join(sorted(missing))}")
    cpu, memory = str(workers["cpu"]), str(workers["memory"])
    template: dict = {
        "resources": {
            "limits": {"cpu": cpu, "memory": memory},
            "requests": {"cpu": str(workers.get("cpuRequest", cpu)), "memory": memory},
        }
    }
    if workers.get("nodeSelector"):
        template["nodeSelector"] = workers["nodeSelector"]
    return [
        {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": WORKERS_NAMESPACE}},
        {
            "apiVersion": "ate.dev/v1",
            "kind": "WorkerPool",
            "metadata": {
                "name": "workspace",
                "namespace": WORKERS_NAMESPACE,
                "labels": {"workload": "workspace"},  # the workspace templates' workerSelector
            },
            "spec": {
                "replicas": workers["replicas"],
                "workerImage": workers.get("image") or RELEASE.image_ref("ateworker-gvisor"),
                "sandboxClasses": [{"name": "gvisor"}],
                "template": template,
            },
        },
    ]


def kube_api(c: Cluster) -> tuple[dict, ...]:
    """Both addresses of the Kubernetes API: the Service's, and the servers' behind it. A CNI checks a connection either
    before or after it translates the Service."""
    svc = c.json("-n", "default", "get", "service", "kubernetes")["spec"]
    found = [{"cidr": f"{ip}/{128 if ':' in ip else 32}", "port": p["port"]}
             for ip in svc["clusterIPs"] for p in svc["ports"]]  # fmt: skip
    slices = c.json("-n", "default", "get", "endpointslices", "-l", "kubernetes.io/service-name=kubernetes")
    for s in slices["items"]:
        for e in s.get("endpoints") or []:
            for ip in e["addresses"]:
                found += [{"cidr": f"{ip}/{128 if ':' in ip else 32}", "port": p["port"]} for p in s["ports"]]
    return tuple(found)


def fill_policies(docs: list[dict], api: tuple[dict, ...], cluster_cidrs: tuple[str, ...]) -> list[dict]:
    """KUBE_API and CLUSTER_NETWORK in k8s/platform/network-policy, as this cluster's addresses."""
    docs = json.loads(json.dumps(docs))
    for d in docs:
        rules = []
        for rule in d["spec"].get("egress", []):
            if {"ipBlock": {"cidr": "KUBE_API"}} in rule.get("to", []):
                rules += [
                    {
                        "to": [{"ipBlock": {"cidr": a["cidr"]}}],
                        "ports": [{"port": a["port"], "protocol": "TCP"}],
                    }
                    for a in api
                ]
            else:
                rules.append(rule)
        if "egress" in d["spec"]:
            d["spec"]["egress"] = rules
        for rule, side in [(r, "to") for r in rules] + [(r, "from") for r in d["spec"].get("ingress", [])]:
            if {"ipBlock": {"cidr": "CLUSTER_NETWORK"}} in rule.get(side, []):
                rule[side] = [{"ipBlock": {"cidr": cidr}} for cidr in cluster_cidrs]
    if left := re.findall(r"KUBE_API|CLUSTER_NETWORK", json.dumps(docs)):
        raise SystemExit(f"network policies: {left[0]} is used in a way fill_policies doesn't know")
    return docs


def apply_policies(c: Cluster, p: Platform) -> None:
    text = subprocess.run(
        ["kubectl", "kustomize", str(ROOT / "k8s/platform/network-policy")],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    docs = fill_policies(list(yaml.safe_load_all(text)), p.kube_api or kube_api(c), p.cluster_cidrs)
    have = {n["metadata"]["name"] for n in c.json("get", "namespaces")["items"]}
    skipped = sorted({d["metadata"]["namespace"] for d in docs} - have)
    c.apply([d for d in docs if d["metadata"]["namespace"] in have])
    if skipped:
        console.print(f"[dim]no NetworkPolicies for namespaces that don't exist: {', '.join(skipped)}[/]")


def set_owners(c: Cluster, teams: tuple[Team, ...]) -> None:
    code, live, stderr = c.ate("get", "access-policy", "--global", "-o", "yaml")
    if code and "not found" not in stderr.lower():
        raise SystemExit(f"kubectl ate get access-policy: {stderr}")
    # A new cluster has none, which the command says on stderr, with status 0.
    policy = (yaml.safe_load(live) if code == 0 else None) or {}
    bindings = owner_bindings(policy.get("bindings") or [], teams)
    if bindings == policy.get("bindings"):
        return
    verb = "update" if policy else "create"
    code, _, stderr = c.ate(
        verb, "access-policy", "--global", "-f", "-", stdin=yaml.safe_dump({**policy, "bindings": bindings})
    )
    if code:
        raise SystemExit(f"kubectl ate {verb} access-policy: {stderr}")


def apply_teams(c: Cluster, p: Platform) -> None:
    """All of `teams` but Substrate's own flags, which its installer sets."""
    c.apply(namespace_docs(p.teams))
    c.apply(worker_pool_docs(p.workers))
    apply_policies(c, p)
    set_owners(c, p.teams)


def registered(c: Cluster) -> str:
    """Arguments of Substrate's two proxies, where the installer puts the teams."""
    args = []
    for name in ("atenet-router", "atenet-egress"):
        if not c.exists("deployment", name, "ate-system"):
            raise SystemExit("Substrate is not installed: run `up`")
        spec = c.json("-n", "ate-system", "get", "deployment", name)["spec"]["template"]["spec"]
        args += [a for x in spec["containers"] for a in (x.get("command") or []) + (x.get("args") or [])]
    return "\n".join(args)


def missing_registrations(args: str, teams: tuple[Team, ...]) -> list[str]:
    """Teams Substrate doesn't know, and registered ones that platform.yaml no longer has."""
    ids = set(re.findall(r"/ns/slipway-([a-z0-9]+)/sa/workspace-gateway", args))
    providers = set(re.findall(r"github-credential-provider\.slipway-([a-z0-9]+)\.svc", args))
    want = {t.id for t in teams}
    return sorted((ids ^ want) | (providers ^ want))


# ---- Substrate


def install_substrate(p: Platform) -> None:
    """ate-setup with k8s/substrate/overlay/s3: any S3-compatible storage, credentials from a Secret, no cloud's extras.
    With installer: aws, install_substrate.py instead, which takes the rest from Terraform's outputs."""
    if p.substrate.get("installer") == "aws":
        cmd = [
            str(ROOT / "scripts/install_substrate.py"),
            "--context",
            p.context,
            "--teams",
            *(t.id for t in p.teams),
        ]
        subprocess.run(cmd, check=True)
        return
    s, storage = p.substrate, p.substrate.get("storage") or {}
    if not str(s.get("snapshotLocation", "")).startswith("s3://"):
        raise SystemExit("platform.yaml: substrate.snapshotLocation must be s3://<bucket>/<prefix>/")
    secret = storage.get("existingSecret", "snapshot-storage")
    c = Cluster(p.context)
    if not c.exists("secret", secret, "ate-system"):
        raise SystemExit(
            f"create the Secret with the storage's credentials first:\n  kubectl --context {p.context} create namespace "
            f"ate-system\n  kubectl --context {p.context} -n ate-system create secret generic {secret} "
            "--from-file=access-key-id=<file> --from-file=secret-access-key=<file>"
        )
    with tempfile.TemporaryDirectory(prefix="slipway-substrate-") as tmp:
        work = Path(tmp) / "src"
        subprocess.run(["git", "clone", "-q", "--shared", str(checkout()), str(work)], check=True)
        subprocess.run(
            ["git", "apply", str(ROOT / "k8s/substrate/patches/ate-setup-aws.patch")], cwd=work, check=True
        )
        overlay = work / "manifests/ate-install/aws"  # the patch's profile for "not GKE"
        shutil.copytree(ROOT / "k8s/substrate/overlay/s3", overlay)
        for f in overlay.rglob("*.yaml"):
            f.write_text(
                f.read_text()
                .replace("STORAGE_ENDPOINT", json.dumps(storage.get("endpoint", "")))
                .replace("STORAGE_REGION", json.dumps(storage.get("region", "us-east-1")))
                .replace("STORAGE_PATH_STYLE", json.dumps(str(storage.get("pathStyle", True)).lower()))
                .replace("STORAGE_SECRET", json.dumps(secret))
            )
        env = {
            k: v
            for k, v in os.environ.items()
            if not k.startswith(("ATE_", "AWS_")) and k != "KO_DOCKER_REPO"
        }
        args = ["go", "run", "./cmd/ate-setup", "--aws", "--context", p.context, "--no-dev-env",
                "--image-repo", s.get("imageRepo", substrate_release.SOURCE_REPO),
                "--image-tag", s.get("imageTag", RELEASE.version),
                "--snapshot-location", s["snapshotLocation"],
                "--storage-bucket-name", s["snapshotLocation"].removeprefix("s3://").split("/")[0],
                "--ingress-allowed-spiffe-ids", ingress_spiffe_ids(p.teams),
                "--credential-provider", credential_providers(p.teams),
                "--rollout-timeout", "10m"]  # fmt: skip
        if s.get("postgresStorageClass"):
            args += ["--ateapi-postgres-storage-class", s["postgresStorageClass"]]
        subprocess.run(
            [*args, "deploy", "ate-system", "--sandbox-classes=gvisor"], cwd=work, env=env, check=True
        )
    if problems := substrate_release.running_image_problems(p.context, RELEASE):
        raise SystemExit("Substrate images that are not the pinned digests:\n  " + "\n  ".join(problems))


# ---- Secrets


def password() -> str:
    return secrets.token_urlsafe(32)


def ssh_host_key() -> str:
    with tempfile.TemporaryDirectory() as d:
        key = Path(d) / "key"
        subprocess.run(
            ["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "slipway-ssh-gateway", "-f", str(key)],
            check=True,
        )
        return key.read_text()


GENERATED = {  # charts/slipway's default Secret names
    "slipway-encryption": lambda: {"keys": f"k1:{base64.b64encode(secrets.token_bytes(32)).decode()}\n"},
    "slipway-postgres": lambda: {
        f"{login}-password": password() for login in ("superuser", "gateway", "credentials", "ssh", "bedrock")
    },
    "ssh-gateway-host-key": lambda: {"host-key": ssh_host_key()},
}


def create_secret(c: Cluster, namespace: str, name: str, data: dict[str, str]) -> None:
    doc = {
        "apiVersion": "v1",
        "kind": "Secret",
        "metadata": {"name": name, "namespace": namespace},
        "type": "Opaque",
        "stringData": data,
    }
    c.run("create", "-f", "-", stdin=json.dumps(doc))  # create, never apply: it fails if the Secret exists
    console.print(f"created Secret {namespace}/{name}")


def ensure_secrets(c: Cluster, team: Team, oidc: tuple[str, str] | None = None, *, sso: bool = True) -> None:
    for name, make in GENERATED.items():
        if not c.exists("secret", name, team.namespace):
            create_secret(c, team.namespace, name, make())
    if not sso or c.exists("secret", "slipway-oidc", team.namespace):
        return
    if not oidc:
        raise SystemExit(
            "register an OIDC client at the team's issuer, then pass --oidc-client-id and --oidc-client-secret-file"
        )
    data = {"client-id": oidc[0], "client-secret": oidc[1], "cookie-secret": secrets.token_urlsafe(24)}
    create_secret(c, team.namespace, "slipway-oidc", data)


# ---- Preflight


def version_ok(v: dict) -> bool:
    return (int(v["major"]), int(re.match(r"\d+", v["minor"])[0])) >= (1, 37)


def preflight(p: Platform, network: bool) -> bool:
    c, ok = Cluster(p.context), True

    def check(good: bool, what: str, fix: str = "", *, warn: bool = False) -> None:
        nonlocal ok
        console.print(f"{'[green]ok  [/]' if good else '[yellow]warn[/]' if warn else '[red]FAIL[/]'} {what}"
                      + ("" if good or not fix else f": {fix}"))  # fmt: skip
        ok = ok and (good or warn)

    for tool in ("go", "git", "helm", "ssh-keygen"):
        check(bool(shutil.which(tool)), f"{tool} is installed here")
    v = json.loads(c.run("version", "-o", "json"))["serverVersion"]
    check(version_ok(v), f"Kubernetes {v['gitVersion']}", "1.37 or later is needed")
    certs = c.run("api-resources", "--api-group=certificates.k8s.io", "-o", "name")
    for r in ("podcertificaterequests", "clustertrustbundles"):
        check(r in certs, f"API {r}", "Substrate's certificates need it (feature gates before 1.37)")
    classes = c.json("get", "storageclasses")["items"]
    default = any(
        s["metadata"].get("annotations", {}).get("storageclass.kubernetes.io/is-default-class") == "true"
        for s in classes
    )
    check(default, "a default StorageClass", "set the storageClass values instead", warn=True)
    groups = c.run("api-versions")
    ingress = bool(c.json("get", "ingressclasses")["items"])
    check("gateway.networking.k8s.io/v1" in groups or ingress, "Gateway API or an Ingress controller",
          "set route.type: none and route to Service oauth2-proxy yourself", warn=True)  # fmt: skip
    nodes = c.json("get", "nodes", "-l", selector(p.workers.get("nodeSelector") or {}))["items"]
    check(len(nodes) >= int(p.workers.get("replicas", 1)), f"{len(nodes)} node(s) match workers.nodeSelector",
          f"workers.replicas is {p.workers.get('replicas')}, usually one per node", warn=bool(nodes))  # fmt: skip
    if p.substrate.get("installer") != "aws":  # there, EKS Pod Identity
        secret = (p.substrate.get("storage") or {}).get("existingSecret", "snapshot-storage")
        check(
            c.exists("secret", secret, "ate-system"),
            f"Secret ate-system/{secret}",
            "the snapshot storage's credentials",
        )
    for who, verb, what in (
        ("DaemonSets", "create", "daemonsets.apps"),
        ("cluster roles", "create", "clusterroles"),
    ):
        check(c.out("auth", "can-i", verb, what, "-A")[0] == 0, f"you may create {who}")
    if network:
        check(network_enforced(c), "NetworkPolicy is enforced for ingress and egress",
              "it is the boundary between teams; use a CNI that enforces it")  # fmt: skip
    else:
        console.print("[dim]NetworkPolicy not tested: add --network[/]")
    return ok


def selector(labels: dict[str, str]) -> str:
    return ",".join(f"{k}={v}" for k, v in labels.items())


def network_enforced(c: Cluster) -> bool:
    """A client connects to a server, then a deny policy on each side in turn must stop it."""
    ns = f"slipway-preflight-{secrets.token_hex(3)}"
    pod = lambda name, args: {
        "apiVersion": "v1", "kind": "Pod", "metadata": {"name": name, "namespace": ns, "labels": {"app": name}},
        "spec": {"containers": [{"name": "c", "image": PROBE_IMAGE, "args": args}], "terminationGracePeriodSeconds": 0},
    }  # fmt: skip
    deny = lambda app, side: {
        "apiVersion": "networking.k8s.io/v1", "kind": "NetworkPolicy", "metadata": {"name": "deny", "namespace": ns},
        "spec": {"podSelector": {"matchLabels": {"app": app}}, "policyTypes": [side]},
    }  # fmt: skip

    def reaches(ip: str) -> bool:
        return (
            c.out("-n", ns, "exec", "client", "--", "/agnhost", "connect", f"{ip}:8080", "--timeout=3s")[0]
            == 0
        )

    def becomes(ip: str, want: bool) -> bool:
        for _ in range(10):
            if reaches(ip) == want:
                return True
            time.sleep(2)
        return False

    c.run("create", "namespace", ns)
    try:
        c.apply([pod("server", ["netexec", "--http-port=8080"]), pod("client", ["pause"])])
        c.run("-n", ns, "wait", "--for=condition=Ready", "pod", "--all", "--timeout=180s")
        ip = c.json("-n", ns, "get", "pod", "server")["status"]["podIP"]
        if not becomes(ip, True):
            raise SystemExit("preflight: two pods can't connect even without a policy")
        for app, side in (("server", "Ingress"), ("client", "Egress")):
            c.apply([deny(app, side)])
            if not becomes(ip, False):
                console.print(f"[red]a pod got through a policy that denies {side}[/]")
                return False
            c.run("-n", ns, "delete", "networkpolicy", "deny")
            if not becomes(ip, True):
                raise SystemExit("preflight: pods can't connect after the policy was deleted")
        return True
    finally:
        c.out("delete", "namespace", ns, "--wait=false")


# ---- Command line


def selftest() -> None:
    acme, globex = Team("acme"), Team("globex")
    for bad in ("", "Acme", "a-b", "a" * 13, "a_b", 7, None, "acme\n"):
        with contextlib.suppress(SystemExit):
            Team(bad)
            raise AssertionError(f"team id {bad!r} accepted")
    p = parse({"context": "x", "teams": [{"id": "acme"}, {"id": "globex"}]})
    assert p.teams == (acme, globex)
    for bad in (
        {},
        {"context": "x"},
        {"context": "x", "teams": [{"id": "a"}, {"id": "a"}]},
        {"context": "x", "teams": ["a"]},
        {"context": "x", "teams": [{"id": "a", "cap": 1}]},
        {"context": "x", "teams": [{"id": "a"}], "worker": {}},
        {"context": "x", "teams": [{"id": "a"}], "substrate": {"storage": {"secret": "x"}}},
        {"context": "x", "teams": [{"id": "a"}], "substrate": {"installer": "gcp"}},
    ):
        with contextlib.suppress(SystemExit):
            parse(bad)
            raise AssertionError(f"accepted {bad}")
    assert ingress_spiffe_ids((acme,)).split(",") == [
        "spiffe://cluster.local/ns/ate-system/sa/atenet-client",
        "spiffe://cluster.local/ns/slipway-acme/sa/workspace-gateway",
        "spiffe://cluster.local/ns/slipway-acme/sa/ssh-gateway",
    ]
    assert json.loads(credential_providers((acme, globex)))[1] == {
        "name": "globex.quark8s.internal",
        "address": "github-credential-provider.slipway-globex.svc:50051",
    }
    # Other owners and roles stay, a team that left goes, and doing it twice changes nothing.
    before = [
        {"role": "viewer", "members": ["user:bob"]},
        {"role": "owner", "members": ["user:ops", Team("old").substrate_owner, acme.substrate_owner]},
    ]
    after = owner_bindings(before, p.teams)
    assert after == [
        {"role": "viewer", "members": ["user:bob"]},
        {"role": "owner", "members": ["user:ops", acme.substrate_owner, globex.substrate_owner]},
    ]
    assert owner_bindings(after, p.teams) == after
    assert owner_bindings([], (acme,)) == [{"role": "owner", "members": [acme.substrate_owner]}]

    args = ingress_spiffe_ids(p.teams) + "\n" + credential_providers(p.teams)
    assert missing_registrations(args, p.teams) == []
    assert missing_registrations(args, (acme,)) == ["globex"]
    assert missing_registrations(args, (*p.teams, Team("new"))) == ["new"]
    assert missing_registrations(ingress_spiffe_ids(p.teams), p.teams) == ["acme", "globex"]

    api = ({"cidr": "10.96.0.1/32", "port": 443}, {"cidr": "172.18.0.2/32", "port": 6443})
    docs = [
        {"spec": {"egress": [{"to": [{"ipBlock": {"cidr": "KUBE_API"}}], "ports": [{"port": 443}]}]}},
        {"spec": {"ingress": [{"from": [{"ipBlock": {"cidr": "CLUSTER_NETWORK"}}]}]}},
    ]
    filled = fill_policies(docs, api, ("10.0.0.0/8",))
    assert [(r["to"][0]["ipBlock"]["cidr"], r["ports"][0]["port"]) for r in filled[0]["spec"]["egress"]] == [
        ("10.96.0.1/32", 443),
        ("172.18.0.2/32", 6443),
    ]
    assert filled[1]["spec"]["ingress"][0]["from"] == [{"ipBlock": {"cidr": "10.0.0.0/8"}}]
    with contextlib.suppress(SystemExit):
        fill_policies([{"spec": {"ingress": [{"from": [{"ipBlock": {"cidr": "KUBE_API"}}]}]}}], api, ())
        raise AssertionError("a placeholder was left")
    assert [
        version_ok({"major": a, "minor": b}) for a, b in (("1", "37"), ("1", "38+"), ("1", "36"), ("2", "0"))
    ] == [
        True,
        True,
        False,
        True,
    ]
    assert len(base64.b64decode(GENERATED["slipway-encryption"]()["keys"].split(":")[1])) == 32
    parse(yaml.safe_load((ROOT / "platform.example.yaml").read_text()))
    console.print("[green]selftest passed[/]")


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("-f", "--file", default=str(ROOT / "platform.yaml"), help="default: %(default)s")
    sub = ap.add_subparsers(dest="cmd", required=True)
    pre = sub.add_parser("preflight", help="check that the cluster can run Substrate and slipway")
    pre.add_argument("--network", action="store_true", help="also test NetworkPolicy with two temporary pods")
    sub.add_parser("up", help="install or update Substrate, then register the teams")
    sub.add_parser("teams", help="register the teams")
    sub.add_parser("policies", help="apply the cluster's NetworkPolicies")
    sec = sub.add_parser("secrets", help="create a team's missing Secrets")
    sec.add_argument("team")
    sec.add_argument("--oidc-client-id")
    sec.add_argument("--oidc-client-secret-file", type=Path)
    show = sub.add_parser("show", help="print a setting, for scripts")
    show.add_argument("what", choices=["context", "teams", "installer"])
    sub.add_parser("selftest", help="offline checks (CI)")
    a = ap.parse_args()
    if a.cmd == "selftest":
        selftest()
        return 0
    if not Path(a.file).exists():
        raise SystemExit(f"{a.file} not found: copy platform.example.yaml and edit it")
    p = parse(yaml.safe_load(Path(a.file).read_text()) or {})
    if a.cmd == "show":
        print({"context": p.context, "teams": " ".join(t.id for t in p.teams),
               "installer": p.substrate.get("installer", "s3")}[a.what])  # fmt: skip
        return 0
    c = Cluster(p.context)
    if a.cmd == "preflight":
        return 0 if preflight(p, a.network) else 1
    if a.cmd == "policies":
        apply_policies(c, p)
        return 0
    if a.cmd == "secrets":
        team = Team(a.team)
        if team not in p.teams:
            raise SystemExit(f"team {team.id} is not in {a.file}")
        if bool(a.oidc_client_id) != bool(a.oidc_client_secret_file):
            raise SystemExit("pass both --oidc-client-id and --oidc-client-secret-file")
        secret = a.oidc_client_secret_file.read_text().strip() if a.oidc_client_secret_file else ""
        ensure_secrets(c, team, (a.oidc_client_id, secret) if secret else None)
        return 0
    if a.cmd == "up":
        c.apply([{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "ate-system"}}])
        install_substrate(p)
    elif changed := missing_registrations(registered(c), p.teams):
        console.print(f"registering {', '.join(changed)} with Substrate: atenet-egress restarts")
        install_substrate(p)
    apply_teams(c, p)
    console.print(
        f"[green]{len(p.teams)} team(s) registered on {p.context}[/]: {', '.join(t.id for t in p.teams)}"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
