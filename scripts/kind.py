#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///

"""quark8s on a local kind cluster, without a cloud or SSO (`just kind-up` / `just kind-down`).

Linux: the cluster runs in the local Docker. A kind node sees the whole host, so the kubelet reserves everything above
--cpu / --memory (by default all but 2 CPUs, and half the memory, are for pods).
macOS: everything runs in its own Colima VM (profile `quark8s-kind`, --cpu / --memory is its size, 8 CPU / 16 GiB by
default), so the default Colima VM and the containers in it are left alone.
Docker calls go to that Docker through DOCKER_HOST; the current Docker context and kubectl context are restored after
the steps that change them (`colima start`, `kind create cluster`).

up      1. macOS: starts the Colima profile if it isn't running.
        2. Makes a cached checkout of Substrate at the pinned commit (~/.cache/quark8s/).
        3. Creates the kind cluster `quark8s` (QUARK8S_CLUSTER; context kind-<name>) and the local registry `kind-registry`
           (localhost:5001) with upstream's hack/create-kind-cluster.sh, unless the cluster exists. Linux: sizes it.
        4. Installs Substrate with `ate-setup --kind deploy ate-system`, from the released multi-arch images on ghcr.io
           (no source build). The kind profile bundles Postgres and rustfs (S3 for snapshots) and uses gVisor without
           KVM. Re-running is safe (ate-setup is idempotent).
        5. Registers the teams of QUARK8S_TEAMS (default: dev), as `just platform` does (slipway_platform.py).
        6. For each team: its Secrets, its release of charts/slipway with k8s/kind/values.yaml, and dev-sso, which stands in
           for oauth2-proxy and signs every request in as one fixed identity (--email, --groups; kept across re-runs).
        Images: the services are built from this checkout, or with --chart published come from ghcr.io with the chart that
        publish.yml pushed for this branch (else the release). Workspace images are copied from QUARK8S_IMAGES (default:
        ghcr.io/jessegoodier/slipway) into the local registry, or built from this checkout with QUARK8S_IMAGES=local.
as      Switches a team's dev-sso to another identity (email, groups) for every browser.
open    Serves http://localhost:8080 while reconnecting to dev-sso until Ctrl-C. QUARK8S_LISTEN=all listens on every address.
migrate Moves existing workspaces to the image the last `up` deployed. Files are kept; running processes end.
policies  Applies the cluster's NetworkPolicies again, after installing monitoring.
demo    The Substrate gate: upstream's counter demo increments an actor, sync-suspends it to rustfs, resumes it and
        checks its memory survived.
down    Deletes the kind cluster and stops the Colima VM. --all also deletes the local registry (macOS: the whole VM),
        with every cached image.

Commands for one team take --team; the default is the first of QUARK8S_TEAMS.
Settings come from .env (`just install` writes it; .env-template lists them).

Needs docker, go, helm, kubectl and curl, and on macOS colima.
"""

import argparse
import hashlib
import ipaddress
import json
import os
import re
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

import slipway_platform
import yaml
from rich.console import Console
from slipway_platform import ATE, RELEASE, SRC, Cluster, Platform, Team

console = Console()

ROOT = Path(__file__).resolve().parent.parent
DEFAULT_CLUSTER = "quark8s"
CLUSTER = os.environ.get("QUARK8S_CLUSTER") or DEFAULT_CLUSTER
CONTEXT = f"kind-{CLUSTER}"
IMAGE_REPO = "ghcr.io/agent-substrate/substrate"  # released multi-arch (amd64 + arm64) images
IMAGE_TAG = RELEASE.version  # install_substrate() checks the digests it resolves to
DEMO_ATESPACE, DEMO_ACTOR, DEMO_PORT = "ate-demo-counter", "kind-gate", 8000

LINUX = sys.platform == "linux"  # local Docker; otherwise Colima
MIN_MEMORY_GIB = 12  # the worker's 9 GiB plus Substrate and quark8s
# One worker for two workspaces of 4 GiB (k8s/kind/values.yaml). Its CPU request is low, so that it fits next to ate-system.
WORKERS = {"replicas": 1, "cpu": 6, "cpuRequest": "500m", "memory": "9Gi"}


def linux_size(cpus: int, memory_gib: float) -> tuple[int, int]:
    """Default size on Linux: leave the host 2 CPUs and half its memory."""
    return max(4, cpus - 2), max(MIN_MEMORY_GIB, round(memory_gib / 2))


DEFAULT_CPU, DEFAULT_MEMORY_GIB = (
    linux_size(os.cpu_count() or 4, os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES") / 2**30)
    if LINUX
    else (8, 16)
)
CONTAINERFILE = ROOT / "images/base/Containerfile"
REGISTRY = "localhost:5001"  # kind-registry; atelet maps it to kind-registry:5000 inside the cluster
CRANE = "github.com/google/go-containerregistry/cmd/crane@v0.22.1"  # registry-to-registry copy (go run)
OPEN_PORT = os.environ.get("QUARK8S_PORT") or "8080"  # http://localhost:<port>
# QUARK8S_LISTEN -> the addresses `kind.py open` listens on. dev-sso has no login: whoever reaches the port is signed in as
# you, usually an admin. So the default is this machine only, and with "all" the host's firewall is the only guard.
LISTEN_ADDRESSES = {
    "localhost": "localhost",
    "all": "0.0.0.0,::",  # IPv4 and IPv6
}
SERVICES = ("workspace-gateway", "github-credential-provider")
DEFAULT_IMAGES = "ghcr.io/jessegoodier/slipway"  # QUARK8S_IMAGES; "local" builds from this checkout
CHART = ROOT / "charts/slipway"
PUBLISHED_CHART = f"{DEFAULT_IMAGES}/charts/slipway"  # .github/workflows/publish.yml
DEFAULT_TEAMS = "dev"  # QUARK8S_TEAMS
DEFAULT_GROUPS = "quark8s_users,quark8s_admins"
SSH_MODES = (
    "disabled",
    "public",
    "vpn",
    "tailscale",
)  # QUARK8S_SSH, as services/workspace-gateway/ssh_policy.go
SSH_PORT = 2222  # where `kind.py ssh` listens, and the pod's port


def run(
    cmd: list[str],
    *,
    env: dict | None = None,
    cwd: Path | None = None,
    capture: bool = False,
    stdin: str | None = None,
) -> str:
    console.print(f"[dim]$ {' '.join(cmd)}[/]")
    r = subprocess.run(
        cmd,
        env=env,
        cwd=cwd,
        text=True,
        input=stdin,
        capture_output=capture or stdin is not None,
        check=False,
    )
    if r.returncode:
        detail = (r.stderr or r.stdout or "").strip()[-2000:] if capture else ""
        raise SystemExit(f"command failed ({r.returncode}): {' '.join(cmd[:3])}\n{detail}")
    return r.stdout or ""


def out(cmd: list[str], env: dict | None = None, cwd: Path | None = None) -> tuple[int, str]:
    r = subprocess.run(cmd, env=env, cwd=cwd, text=True, capture_output=True, check=False)
    return r.returncode, (r.stdout or "").strip()


def colima_status(profile: str) -> dict | None:
    code, s = out(["colima", "status", profile, "--json"])
    return json.loads(s) if code == 0 and s.startswith("{") else None


def ensure_colima(profile: str, cpu: int, memory_gib: int, disk_gib: int) -> dict:
    """Start the profile if needed; `colima start` makes its context current, so the previous one is put back."""
    st = colima_status(profile)
    if st is None:
        _, prev = out(["docker", "context", "show"])
        run(["colima", "start", profile, "--cpu", str(cpu), "--memory", str(memory_gib), "--disk", str(disk_gib),
             "--vm-type", "vz", "--mount-type", "virtiofs", "--runtime", "docker"])  # fmt: skip
        if prev:
            out(["docker", "context", "use", prev])
        st = colima_status(profile) or sys.exit(f"colima profile {profile} did not start")
    have_mem = st["memory"] / 2**30
    if st["cpu"] < cpu or have_mem < memory_gib - 0.5:
        console.print(
            f"[yellow]colima {profile} has {st['cpu']} CPU / {have_mem:.0f} GiB, less than {cpu} / {memory_gib}: "
            f"a workspace may not fit. Resize: colima stop {profile} && colima start {profile} --cpu {cpu} "
            f"--memory {memory_gib}[/]"
        )
    return st


def local_docker() -> dict:
    """Linux: the socket of the Docker the CLI uses now, in the shape docker_env reads from colima_status."""
    code, host = out(["docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"])
    if code or not host:
        raise SystemExit("docker is not available: start it, or check `docker context ls`")
    return {"docker_socket": os.environ.get("DOCKER_HOST") or host}


def docker_env(st: dict) -> dict:
    """Docker CLI (kind, the upstream scripts) aimed at that Docker, with an empty client config: a credHelper in
    ~/.docker/config.json (gcloud for gcr.io) makes ko fail on the public base images it pulls anonymously."""
    cfg = Path(tempfile.mkdtemp(prefix="quark8s-kind-docker-"))
    # Keep where the CLI finds its plugins (buildx: `docker build` without it is the legacy builder, which can't read
    # the services' `FROM --platform=$BUILDPLATFORM`), and nothing else.
    user_cfg = Path(os.environ.get("DOCKER_CONFIG", Path.home() / ".docker"))
    try:
        extra = json.loads((user_cfg / "config.json").read_text()).get("cliPluginsExtraDirs", [])
    except OSError, ValueError:
        extra = []
    if (user_cfg / "cli-plugins").is_dir():
        (cfg / "cli-plugins").symlink_to(user_cfg / "cli-plugins")
    (cfg / "config.json").write_text(json.dumps({"cliPluginsExtraDirs": extra} if extra else {}))
    env = {
        **os.environ,
        "DOCKER_HOST": st["docker_socket"],
        "DOCKER_CONFIG": str(cfg),
        "KIND_CLUSTER_NAME": CLUSTER,
    }
    # A GKE- or AWS-shaped developer environment must not leak into a kind install (install_substrate.py drops the same).
    for k in ("DOCKER_CONTEXT", "KO_DOCKER_REPO", "PROJECT_ID", "CLUSTER_LOCATION", "CLUSTER_NAME",
              "SNAPSHOT_TRANSFER_GSA_NAME", "ATE_INSTALL_AWS"):  # fmt: skip
        env.pop(k, None)
    return env


def kind(*args: str) -> list[str]:
    """Upstream's pinned kind (hack/kind.sh builds it with go; it finds the checkout with git, so it runs in SRC)."""
    return [str(SRC / "hack/kind.sh"), *args]


def cluster_names(env: dict) -> list[str]:
    code, s = out(kind("get", "clusters"), env=env, cwd=SRC)
    if code:
        raise SystemExit(f"kind get clusters failed ({code})")
    return s.split()


def cluster_exists(env: dict) -> bool:
    return CLUSTER in cluster_names(env)


def create_cluster(env: dict) -> None:
    """Upstream's script: feature gates for PodCertificateRequest/ClusterTrustBundle, proxy ARP for gVisor networking,
    the kind-registry container. kind makes the new cluster the current kubectl context; the previous one is restored."""
    _, prev = out(["kubectl", "config", "current-context"])
    try:
        run([str(SRC / "hack/create-kind-cluster.sh")], env=env, cwd=SRC)
    finally:
        if not prev:
            out(["kubectl", "config", "unset", "current-context"])
        elif prev != CONTEXT:
            out(["kubectl", "config", "use-context", prev])


def cluster_name_problem(name: str) -> str | None:
    """The node is <name>-control-plane, and a host name has at most 63 characters."""
    ok = re.fullmatch(r"[a-z0-9]([a-z0-9-]*[a-z0-9])?", name) and len(name) <= 40
    return (
        None
        if ok
        else "use up to 40 lowercase letters, digits and -, starting and ending with a letter or digit"
    )


def reserved(capacity_cpu: int, capacity_kib: int, cpu: int, memory_gib: int) -> dict[str, str]:
    """kubelet systemReserved that leaves pods cpu CPUs and memory_gib GiB. Nothing to reserve on a smaller host."""
    return {
        "cpu": str(max(0, capacity_cpu - cpu)),
        "memory": f"{max(0, capacity_kib - memory_gib * 2**20)}Ki",
    }


def node_size() -> tuple[int, int] | None:
    """CPUs and KiB of memory pods can use on the running cluster, or None if there isn't one."""
    code, s = out(kc("get", "node", f"{CLUSTER}-control-plane", "-o", "json", "--request-timeout=5s"))
    if code:
        return None
    a = json.loads(s)["status"]["allocatable"]
    return int(a["cpu"]), kib(a["memory"])


def same_size(have: tuple[int, int] | None, want: tuple[int, int]) -> bool:
    """Within half a GiB: a VM with dynamic memory changes its total between our reading and the kubelet's. Sizes are
    whole GiB, so a real resize is always further off."""
    return have is not None and have[0] == want[0] and abs(have[1] - want[1]) < 2**19


def size_node(env: dict, cpu: int, memory_gib: int) -> None:
    """Linux: limits what pods can use. Upstream's create-kind-cluster.sh can reserve CPU but not memory, so the node's
    kubelet config is edited after the fact. Re-running with another size resizes the live node.

    Runs before anything waits for the API: a host that came back with less memory than the old reservation has a kubelet
    that exits at startup, and the API server is one of its pods."""
    node, config = f"{CLUSTER}-control-plane", "/var/lib/kubelet/config.yaml"
    # What the kubelet will read when it restarts. Not the node's status, which is from when it last started: a VM with
    # dynamic memory (Hyper-V) has a different total later.
    have_cpu = int(run(["docker", "exec", node, "nproc", "--all"], env=env, capture=True))
    meminfo = run(["docker", "exec", node, "cat", "/proc/meminfo"], env=env, capture=True)
    have_kib = int(re.search(r"^MemTotal:\s+(\d+) kB$", meminfo, re.MULTILINE)[1])
    if have_cpu < cpu or have_kib < memory_gib * 2**20:
        console.print(
            f"[yellow]the host has {have_cpu} CPU / {have_kib / 2**20:.0f} GiB, less than {cpu} / {memory_gib}[/]"
        )
    target = min(cpu, have_cpu), min(memory_gib * 2**20, have_kib)
    if same_size(node_size(), target):
        return
    kubelet = yaml.safe_load(run(["docker", "exec", node, "cat", config], env=env, capture=True))
    kubelet["systemReserved"] = reserved(have_cpu, have_kib, cpu, memory_gib)
    run(["docker", "exec", "-i", node, "cp", "/dev/stdin", config], env=env, stdin=yaml.safe_dump(kubelet))
    run(["docker", "exec", node, "systemctl", "restart", "kubelet"], env=env)
    deadline = time.monotonic() + 180  # a stopped cluster's API server starts in this time too
    while time.monotonic() < deadline:
        if same_size(node_size(), target):
            console.print(f"pods get {target[0]} CPU / {target[1] / 2**20:.0f} GiB of this host")
            return
        time.sleep(2)
    raise SystemExit(f"{node} did not take the new size in 3 min (pods get {node_size()}, want {target})")


def kib(quantity: str) -> int:
    """A Kubernetes memory quantity in KiB (the API writes 14Gi or 14680064Ki)."""
    m = re.fullmatch(r"(\d+)(Ki|Mi|Gi)", quantity)
    if not m:
        raise SystemExit(f"unexpected memory quantity {quantity!r}")
    return int(m[1]) * {"Ki": 1, "Mi": 2**10, "Gi": 2**20}[m[2]]


def ate_setup(env: dict, *args: str) -> None:
    run(["go", "run", "./cmd/ate-setup", "--kind", "--kind-cluster-name", CLUSTER, "--context", CONTEXT,
         "--no-dev-env", "--rollout-timeout", "10m", *args], env=env, cwd=SRC)  # fmt: skip


def install_substrate(env: dict, teams: tuple[Team, ...]) -> None:
    ate_setup(
        env,
        "--image-repo",
        IMAGE_REPO,
        "--image-tag",
        IMAGE_TAG,
        "--ingress-allowed-spiffe-ids",
        slipway_platform.ingress_spiffe_ids(teams),
        "--credential-provider",
        slipway_platform.credential_providers(teams),
        "deploy",
        "ate-system",
        "--sandbox-classes=gvisor",
    )
    if problems := slipway_platform.substrate_release.running_image_problems(CONTEXT, RELEASE):
        raise SystemExit("Substrate images that are not the pinned digests:\n  " + "\n  ".join(problems))


def demo(env: dict) -> None:
    """Counter actor through the router: 3 increments, sync suspend (snapshot to rustfs), resume, 4th increment."""
    slipway_platform.kubectl_ate()
    ate_setup(env, "deploy", "demo", "counter")  # builds the demo image with ko into kind-registry
    kate = [str(ATE), "--context", CONTEXT]
    out([*kate, "delete", "actor", DEMO_ACTOR, "-a", DEMO_ATESPACE])
    run([*kate, "create", "actor", DEMO_ACTOR, "-a", DEMO_ATESPACE, "--template", "counter"], capture=True)
    proxy = subprocess.Popen(
        [*kate, "proxy", "actor", DEMO_ACTOR, "-a", DEMO_ATESPACE, f"{DEMO_PORT}:80"],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )

    def count() -> int:
        _, body = out(["curl", "-s", "-m", "60", "-X", "POST", f"http://localhost:{DEMO_PORT}"])
        m = re.search(r"preserved memory count: (\d+)", body)
        return int(m[1]) if m else -1

    try:
        time.sleep(5)
        counts = [count() for _ in range(3)]
        if counts != [1, 2, 3]:
            raise SystemExit(f"counter: expected [1, 2, 3], got {counts}")
        t0 = time.monotonic()
        run([*kate, "suspend", "actor", DEMO_ACTOR, "-a", DEMO_ATESPACE, "--mode=sync"], capture=True)
        suspend_s = time.monotonic() - t0
        t0 = time.monotonic()
        after = count()
        resume_s = time.monotonic() - t0
        if after != 4:
            raise SystemExit(f"counter after suspend + resume: expected 4, got {after}")
        console.print(
            f"[green]gate passed[/]: counter 1-3, sync suspend {suspend_s:.1f}s, resume + request {resume_s:.1f}s, "
            "counter 4 (memory kept)"
        )
    finally:
        proxy.terminate()
        out([*kate, "delete", "actor", DEMO_ACTOR, "-a", DEMO_ATESPACE])


# ---- quark8s on the cluster ------------------------------------------------------------------------------------


def kc(*args: str) -> list[str]:
    return ["kubectl", "--context", CONTEXT, *args]


def start_node(env: dict) -> None:
    """After the VM or the node was stopped: the node's proxy ARP sysctls (create-kind-cluster.sh 2.5) are per network
    namespace and lost. Returns once systemd in the node takes commands; the API may not be up yet."""
    for c in (f"{CLUSTER}-control-plane", "kind-registry"):
        out(["docker", "start", c], env=env)
    run(
        ["docker", "exec", f"{CLUSTER}-control-plane", "sysctl", "-q", "net.ipv4.conf.all.proxy_arp=1"],
        env=env,
    )
    out(
        ["docker", "exec", f"{CLUSTER}-control-plane", "sysctl", "-q", "-e", "net.ipv6.conf.all.proxy_ndp=1"],
        env=env,
    )
    for _ in range(30):
        if (
            out(["docker", "exec", f"{CLUSTER}-control-plane", "systemctl", "show", "kubelet"], env=env)[0]
            == 0
        ):
            return
        time.sleep(1)
    raise SystemExit(f"{CLUSTER}-control-plane: systemd not ready after 30 s")


def wait_cluster(env: dict) -> None:
    """Waits for the API, the node and Substrate's PostgreSQL if installed."""
    for _ in range(90):
        if out(kc("get", "--raw", "/readyz"))[0] == 0:
            break
        time.sleep(2)
    else:
        raise SystemExit(f"{CONTEXT}: API server not ready after 3 min")
    run(kc("wait", "--for=condition=Ready", "node", "--all", "--timeout=180s"), capture=True)
    wait_postgres(env)


def restarted_since(pod: dict, node_started: str) -> bool:
    """Whether every container of the pod is ready and started after the node did. Until the kubelet has restarted a pod,
    the API still says Ready from before the node stopped. Times are UTC; to the second, they sort as text."""
    containers = pod.get("status", {}).get("containerStatuses", [])
    return bool(containers) and all(
        c["ready"] and c["state"].get("running", {}).get("startedAt", "")[:19] >= node_started[:19]
        for c in containers
    )


def wait_postgres(env: dict) -> None:
    """ate-setup runs commands in this pod as soon as its StatefulSet looks ready, which it does from old status."""
    node_started = run(
        ["docker", "inspect", "-f", "{{.State.StartedAt}}", f"{CLUSTER}-control-plane"], env=env, capture=True
    )
    deadline = time.monotonic() + 180
    while time.monotonic() < deadline:
        code, s = out(kc("-n", "ate-system", "get", "pod", "postgres-0", "--ignore-not-found", "-o", "json"))
        if code == 0 and (not s.strip() or restarted_since(json.loads(s), node_started.strip())):
            return  # no pod: Substrate isn't installed yet
        time.sleep(2)
    console.print("[yellow]ate-system/postgres-0 is not ready after 3 min; reinstalling Substrate anyway[/]")


# Identity dev-sso signs requests in as. These values are written into nginx config, so they are checked against
# strict patterns first (fail closed): an email of DNS-ish characters, and group names of letters, digits, _ . -.
EMAIL_RE = re.compile(r"^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$")
GROUP_RE = re.compile(r"^[A-Za-z0-9_.-]+$")


def valid_identity(email: str, groups: str) -> bool:
    return bool(EMAIL_RE.fullmatch(email)) and all(GROUP_RE.fullmatch(g) for g in groups.split(",") if g)


def identity_conf(email: str, groups: str) -> str:
    if not valid_identity(email, groups):
        raise SystemExit(
            f"refusing identity: email {email!r}, groups {groups!r} (letters, digits, _ . - only)"
        )
    user = email.split("@", 1)[0]
    # proxy_set_header replaces any value the browser sent; an empty value drops the header.
    return "".join(
        f'proxy_set_header {h} "{v}";\n'
        for h, v in (
            ("X-Forwarded-Email", email),
            ("X-Forwarded-User", user),
            ("X-Forwarded-Preferred-Username", user),
            ("X-Forwarded-Groups", ",".join(g for g in groups.split(",") if g)),
        )
    )


# QUARK8S_URL is written into nginx config too, so it gets the same treatment: https://host[:port] and nothing else.
HTTPS_URL_RE = re.compile(r"https://([a-z0-9.-]+(:[0-9]+)?)")


def https_redirect_conf(url: str) -> str:
    """nginx rules that send plain-HTTP visitors to QUARK8S_URL; nothing when it isn't set.

    The gateway's cookies are Secure. Browsers keep those over plain HTTP only for localhost, so at http://<this machine>
    the first-visit notice would come back every time it is accepted.
    """
    if not url:
        return ""
    m = HTTPS_URL_RE.fullmatch(url.lower())
    if not m:
        raise SystemExit(f"refusing QUARK8S_URL {url!r}: use https://host or https://host:port")
    return f"""\
set $https_url "{m[0]}";
# Browsers keep Secure cookies here.
if ($host ~ "^(localhost|127\\.0\\.0\\.1|\\[::1\\])$") {{ set $https_url ""; }}
# Already HTTPS: a proxy says so, or the visitor is at QUARK8S_URL itself (redirecting that would loop).
if ($http_x_forwarded_proto = "https") {{ set $https_url ""; }}
if ($http_host = "{m[1]}") {{ set $https_url ""; }}
if ($https_url) {{ return 302 $https_url$request_uri; }}
"""


def current_identity(team: Team) -> tuple[str, str] | None:
    code, s = out(kc("-n", team.namespace, "get", "configmap", "dev-sso-identity", "-o", "json"))
    if code:
        return None
    conf = json.loads(s)["data"]["identity.conf"]
    email = re.search(r'X-Forwarded-Email "([^"]*)"', conf)
    groups = re.search(r'X-Forwarded-Groups "([^"]*)"', conf)
    return (email[1], groups[1]) if email and groups else None


def default_email() -> str:
    """First run without --email or QUARK8S_EMAIL: git's user.email, else ask for one."""
    email = out(["git", "config", "user.email"])[1]
    if not valid_identity(email, ""):
        raise SystemExit("who are you? Run `just install`, or pass an email: just kind-up jane@example.com")
    return email


def apply_identity(team: Team, email: str, groups: str) -> None:
    cm = {
        "apiVersion": "v1",
        "kind": "ConfigMap",
        "metadata": {"name": "dev-sso-identity", "namespace": team.namespace},
        "data": {
            "identity.conf": identity_conf(email, groups),
            "https-redirect.conf": https_redirect_conf(os.environ.get("QUARK8S_URL") or ""),
        },
    }
    run(kc("apply", "-f", "-"), capture=True, stdin=json.dumps(cm))
    console.print(
        f"{team.id}: dev-sso signs in as [bold]{email}[/] with groups [bold]{groups or '(none)'}[/]"
    )


def registry_digest(repo: str, tag: str) -> str | None:
    """Digest of repo:tag in the local registry, or None if it isn't there."""
    req = urllib.request.Request(f"http://{REGISTRY}/v2/{repo}/manifests/{tag}", method="HEAD")
    req.add_header(
        "Accept",
        "application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "
        "application/vnd.docker.distribution.manifest.v2+json, application/vnd.docker.distribution.manifest.list.v2+json",
    )
    try:
        with urllib.request.urlopen(req, timeout=10) as r:
            return r.headers.get("Docker-Content-Digest")
    except urllib.error.HTTPError:
        return None


def source_tag(*dirs: str) -> str:
    """Content hash for a build context (12 hex chars, Go tests excluded)."""
    h = hashlib.sha256()
    for f in sorted(f for d in dirs for f in (ROOT / d).rglob("*")):
        if f.is_file() and not f.name.endswith("_test.go"):
            h.update(f.relative_to(ROOT).as_posix().encode() + b"\0" + f.read_bytes())
    return h.hexdigest()[:12]


def push_service(env: dict, name: str) -> dict:
    """Builds the service for this Docker's architecture and pushes it to the local registry, once per source hash.
    Returns its entry of the chart's images."""
    tag = source_tag(f"services/{name}", "services/shared")
    image = f"{REGISTRY}/{name}:{tag}"
    if not registry_digest(name, tag):
        run(
            ["docker", "build", "-q", "-f", f"services/{name}/Containerfile", "-t", image, "services"],
            env=env,
            cwd=ROOT,
        )
        run(["docker", "push", "-q", image], env=env)
    return {"repository": f"{REGISTRY}/{name}", "tag": tag}


def image_version(containerfile: str) -> str:
    m = re.search(r"^ARG IMAGE_VERSION=(\d+\.\d+\.\d+)$", containerfile, re.MULTILINE)
    if not m:
        raise SystemExit(f"ARG IMAGE_VERSION=<major>.<minor>.<patch> not found in {CONTAINERFILE}")
    return m[1]


def newest_published(tags: set[str], release: str, commits: list[str]) -> str | None:
    """The published chart version closest to this checkout: the test build of its newest unmerged commit that has one
    (publish.yml's suffix), else the release that Chart.yaml names. commits: not on main yet, newest first."""
    builds = [f"{release}-sha-{c[:12]}" for c in commits]
    return next((v for v in [*builds, release] if v in tags), None)


def chart_dir(chart: str, tmp: Path) -> Path:
    """Folder of the chart to install: this checkout's for "local", else a published one, unpacked in tmp. chart is then a
    version, or "published" for newest_published()."""
    if chart == "local":
        return CHART
    if chart == "published":
        tags = set(run(["go", "run", CRANE, "ls", PUBLISHED_CHART], capture=True).split())
        release = yaml.safe_load((CHART / "Chart.yaml").read_text())["version"]
        # Not --remotes=origin/main: without a wildcard git reads that as origin/main/*, which matches nothing.
        unmerged = run(["git", "log", "--format=%H", "HEAD", "--not", "origin/main"], cwd=ROOT, capture=True)
        chart = newest_published(tags, release, unmerged.split()) or sys.exit(
            f"{PUBLISHED_CHART} has neither {release} nor a build of this branch. Push the branch and run "
            "`gh workflow run publish.yml --ref <branch>`, or install this checkout with `just kind-up`."
        )
    run(
        ["helm", "pull", f"oci://{PUBLISHED_CHART}", "--version", chart, "--untar", "-d", str(tmp)],
        capture=True,
    )
    console.print(
        f"[green]installing the published chart {chart}[/]; changes since then in this checkout are not in it"
    )
    return tmp / "slipway"


def image_source(chart: Path) -> tuple[str, str]:
    """Where workspace images come from, and their version. This checkout's are only complete once published, so building them
    (an hour the first time) is opt-in."""
    source = os.environ.get("QUARK8S_IMAGES") or DEFAULT_IMAGES
    if source == "local":
        return source, image_version(CONTAINERFILE.read_text())
    return source, yaml.safe_load((chart / "values.yaml").read_text())["workspaces"]["version"]


def workspace_image(env: dict, name: str, source: str, version: str) -> dict:
    """The image in the kind registry, pinned by digest, as an entry of the chart's workspaces.images."""
    repo = f"workspace/{name}"
    source_id = (
        source_tag("images/base") if source == "local" else hashlib.sha256(source.encode()).hexdigest()[:12]
    )
    tag = f"{version}-{source_id}"
    destination = f"{REGISTRY}/{repo}:{tag}"
    if not registry_digest(repo, tag):
        arch = run(["docker", "version", "--format", "{{.Server.Arch}}"], env=env, capture=True).strip()
        if source == "local":
            run(["docker", "buildx", "build", "--platform", f"linux/{arch}", "--target", name, "--load",
                 "-f", str(CONTAINERFILE), "-t", destination, str(CONTAINERFILE.parent)], env=env)  # fmt: skip
            run(["docker", "push", "-q", destination], env=env)
        else:
            copy_workspace_image(f"{source}/workspace-{name}:{version}", destination, arch)
    digest = registry_digest(repo, tag) or sys.exit(f"{destination} missing from the local registry")
    return {"repository": f"{REGISTRY}/{repo}", "digest": digest}


def copy_workspace_image(image: str, destination: str, arch: str) -> None:
    """Copy the native architecture using the caller's registry login, if one is required."""
    console.print(f"copying {image} into the local registry (about 2 GB, once per version)")
    try:
        run(["go", "run", CRANE, "copy", "--platform", f"linux/{arch}", image, destination])
    except SystemExit as e:
        raise SystemExit(
            f"{e}\ncould not copy {image} (crane's error is above).\n"
            "Check that the image version is published and that you can read the package. "
            "QUARK8S_IMAGES=local builds from this checkout."
        ) from None


# ---- Personas (docs/personas.md): the chart's workspaces.personas, and who gets which.

DEFAULT_PERSONAS = "quark8s_profile_engineering=engineering"  # QUARK8S_PERSONAS when it is empty


def personas(chart: Path = CHART) -> list[str]:
    return sorted(yaml.safe_load((chart / "values.yaml").read_text())["workspaces"]["personas"])


def persona_rules_problem(rules: str, known: list[str]) -> str | None:
    """What is wrong with a QUARK8S_PERSONAS value (group=persona,...), or None. The gateway refuses to start on a bad
    one, so it is checked here first."""
    for rule in rules.split(","):
        group, eq, persona = rule.partition("=")
        if not eq or not GROUP_RE.fullmatch(group):
            return f"{rule!r} is not group=persona"
        if persona == "sre":
            return "the sre persona is for extra workspaces"
        if persona not in known:
            return f"there is no persona {persona!r} here, only {', '.join(known)}"
    return None


def persona_rules(chart: Path) -> list[dict]:
    rules = os.environ.get("QUARK8S_PERSONAS") or DEFAULT_PERSONAS
    if problem := persona_rules_problem(rules, personas(chart)):
        raise SystemExit(f"QUARK8S_PERSONAS: {problem}")
    return [dict(zip(("group", "persona"), rule.split("="), strict=True)) for rule in rules.split(",")]


def teams() -> tuple[Team, ...]:
    found = tuple(Team(t.strip()) for t in (os.environ.get("QUARK8S_TEAMS") or DEFAULT_TEAMS).split(","))
    if len(set(found)) != len(found):
        raise SystemExit("QUARK8S_TEAMS repeats a team")
    return found


def one_team(name: str | None) -> Team:
    return Team(name) if name else teams()[0]


def ssh_problem(mode: str, host: str) -> str | None:
    """What is wrong with QUARK8S_SSH and QUARK8S_SSH_HOST; None when they make sense."""
    if mode not in SSH_MODES:
        return f"QUARK8S_SSH must be one of: {', '.join(SSH_MODES)}"
    if mode in ("public", "vpn") and not host:
        return f"QUARK8S_SSH={mode} needs QUARK8S_SSH_HOST, the name or address people connect to"
    return None


def tailscale_host() -> str:
    shutil.which("tailscale") or sys.exit("QUARK8S_SSH=tailscale: tailscale not found")
    code, text = out(["tailscale", "status", "--json"])
    name = json.loads(text).get("Self", {}).get("DNSName", "").rstrip(".") if code == 0 else ""
    return name or sys.exit("QUARK8S_SSH=tailscale: Tailscale isn't running here (or set QUARK8S_SSH_HOST)")


def ssh_settings() -> tuple[str, str] | None:
    """.env's SSH mode and the host people connect to; None when SSH is disabled."""
    mode, host = os.environ.get("QUARK8S_SSH") or "disabled", os.environ.get("QUARK8S_SSH_HOST") or ""
    if problem := ssh_problem(mode, host):
        raise SystemExit(problem)
    if mode == "disabled":
        return None
    return mode, host or tailscale_host()


def ssh_bind_address(mode: str, host: str) -> str:
    """The one local address `kind.py ssh` listens on. Only public listens on all of them."""
    if mode == "public":
        return "0.0.0.0"
    if mode == "tailscale":
        shutil.which("tailscale") or sys.exit("tailscale not found")
        code, text = out(["tailscale", "ip", "-4"])
        address = text.split()[0] if code == 0 and text.split() else sys.exit("Tailscale isn't running here")
    else:
        address = socket.gethostbyname(host)
    if ipaddress.ip_address(address).is_unspecified:
        raise SystemExit(f"{host} is {address}: that would listen on every address, not just the VPN")
    return address


def serve_ssh(team: Team) -> None:
    settings = ssh_settings()
    if settings is None:
        raise SystemExit("SSH is disabled: set QUARK8S_SSH (`just install`), then `just kind-up`")
    mode, host = settings
    address = ssh_bind_address(mode, host)
    console.print(f"[green]SSH ({mode}): {host}:{SSH_PORT}, listening on {address}[/] (Ctrl-C stops)")
    try:
        while True:
            subprocess.run(
                kc("-n", team.namespace, "port-forward", f"--address={address}", "deployment/ssh-gateway",
                   f"{SSH_PORT}:2222"),
                check=False,
            )  # fmt: skip
            console.print("[dim]port-forward ended; reconnecting[/]")
            time.sleep(2)
    except KeyboardInterrupt:
        pass


def platform(found: tuple[Team, ...]) -> Platform:
    return Platform(context=CONTEXT, teams=found, workers=WORKERS)


def migrate(team: Team) -> None:
    """workspace-gateway's own fleet command, in a gateway pod."""
    run(
        kc(
            "-n",
            team.namespace,
            "exec",
            "deployment/workspace-gateway",
            "--",
            "/workspace-gateway",
            "migrate",
        )
    )


def kind_public_urls() -> list[str]:
    urls: list[str] = []
    if extra := os.environ.get("QUARK8S_URL", "").strip():
        urls.append(extra.rstrip("/"))
    local = f"http://localhost:{OPEN_PORT}"
    if local not in urls:
        urls.append(local)
    return urls


def kind_values(chart: Path, images: dict[str, dict], workspaces: dict, ssh: tuple[str, str] | None) -> dict:
    """What k8s/kind/values.yaml can't know."""
    values = {
        "images": images,
        "workspaces": workspaces,
        "extraPublicUrls": kind_public_urls(),
        "personaGroups": persona_rules(chart),
        "gateway": {
            "githubAppName": os.environ.get("QUARK8S_GITHUB_APP") or "quark8s",
            "githubAppOrg": os.environ.get("QUARK8S_GITHUB_ORG") or "",
        },
    }
    if ssh:
        values["ssh"] = {"enabled": True, "mode": ssh[0], "host": ssh[1], "port": SSH_PORT}
    return values


def deploy_team(team: Team, chart: Path, values: dict, email: str | None, groups: str | None) -> None:
    ns = team.namespace
    slipway_platform.ensure_secrets(Cluster(CONTEXT), team, sso=False)
    run([str(ROOT / "scripts/github_app_secret.py"), "apply", "--context", CONTEXT, "--namespace", ns,
         "--delete-if-unset"], capture=True)  # fmt: skip
    # dev-sso's identity, kept across re-runs unless --email/--groups.
    have = current_identity(team)
    apply_identity(
        team,
        email or (have[0] if have else default_email()),
        groups if groups is not None else (have[1] if have else DEFAULT_GROUPS),
    )
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
        yaml.safe_dump(values, f)
        f.flush()
        run(["helm", "--kube-context", CONTEXT, "upgrade", "--install", "slipway", str(chart), "-n", ns,
             "-f", str(ROOT / "k8s/kind/values.yaml"), "-f", f.name, "--set-string", f"team={team.id}",
             "--wait", "--timeout", "10m"], capture=True)  # fmt: skip
    run(kc("-n", ns, "apply", "-f", str(ROOT / "k8s/kind/dev-sso.yaml")), capture=True)
    restart_sso(team)


def restart_sso(team: Team) -> None:
    """nginx reads the identity only at start."""
    run(kc("-n", team.namespace, "rollout", "restart", "deployment/dev-sso"), capture=True)
    run(kc("-n", team.namespace, "rollout", "status", "deployment/dev-sso", "--timeout=120s"), capture=True)


def deploy_quark8s(
    env: dict, found: tuple[Team, ...], chart: Path, email: str | None, groups: str | None
) -> None:
    persona_rules(chart)  # fail on a bad one before the slow steps
    ssh = ssh_settings()
    source, version = image_source(chart)
    workspaces = {
        "version": version,
        "images": {name: workspace_image(env, name, source, version) for name in ("base", "sre")},
    }
    # A published chart already names its services' images.
    images = {n: push_service(env, n) for n in SERVICES} if chart == CHART else {}
    values = kind_values(chart, images, workspaces, ssh)
    slipway_platform.apply_teams(Cluster(CONTEXT), platform(found))
    for team in found:
        deploy_team(team, chart, values, email, groups)
    if ssh:
        console.print(f"SSH is {ssh[0]}: `just kind-ssh` serves it at {ssh[1]}:{SSH_PORT}")
    console.print(
        "[dim]Workspaces made before an image change keep their image until `just kind-migrate`.[/]"
    )


def switch_identity(team: Team, email: str, groups: str) -> None:
    apply_identity(team, email, groups)
    restart_sso(team)


def listen_addresses(listen: str) -> str:
    """Browser listener addresses for QUARK8S_LISTEN. Anything unknown is refused."""
    if listen not in LISTEN_ADDRESSES:
        raise SystemExit(f"QUARK8S_LISTEN must be one of: {', '.join(LISTEN_ADDRESSES)}")
    return LISTEN_ADDRESSES[listen]


def listeners(port: int) -> set[int]:
    """Processes listening on the port. Root's (and so Docker's) show up without a pid, so they are not in here."""
    if LINUX:
        _, text = out(["ss", "-Hltnp", f"sport = :{port}"])
        return {int(p) for p in re.findall(r"pid=(\d+)", text)}
    _, text = out(["lsof", "-nP", "-t", f"-iTCP:{port}", "-sTCP:LISTEN"])
    return {int(p) for p in re.findall(r"^\d+$", text, re.MULTILINE)}


def user_service(pid: int) -> str | None:
    """The systemd user service whose main process is pid. Only then is stopping the service the same as stopping pid: a
    process can also be a child of something bigger, such as a terminal or an editor, that must live on."""
    if not LINUX:
        return None
    unit = re.search(r"/([^/\n]+\.service)$", Path(f"/proc/{pid}/cgroup").read_text().strip())
    if not unit:
        return None
    _, main = out(["systemctl", "--user", "show", "-P", "MainPID", unit[1]])
    return unit[1] if main.strip() == str(pid) else None


def port_in_use(port: int) -> bool:
    with socket.socket() as s:
        s.settimeout(1)
        return s.connect_ex(("127.0.0.1", port)) == 0


def take_port(port: int) -> list[str]:
    """Stops whatever listens on the port. Returns the user services it stopped, to start again afterwards: systemd would
    restart one that is only killed, and it would take the port back."""
    services = []
    for pid in listeners(port):
        try:
            if unit := user_service(pid):
                console.print(f"[yellow]port {port} is in use: stopping {unit} until this ends[/]")
                run(["systemctl", "--user", "stop", unit])
                services.append(unit)
            else:
                _, name = out(["ps", "-o", "args=", "-p", str(pid)])
                console.print(f"[yellow]port {port} is in use: killing {pid} ({name.strip()[:120]})[/]")
                os.kill(pid, signal.SIGTERM)
        except ProcessLookupError, FileNotFoundError:
            pass  # it has ended by itself
    for wait in range(20):
        if not port_in_use(port):
            return services
        if wait == 10:
            for pid in listeners(port):
                os.kill(pid, signal.SIGKILL)
        time.sleep(0.5)
    start_services(services)
    raise SystemExit(
        f"port {port} is still in use, by a container or another user's process. Stop that, or set QUARK8S_PORT."
    )


def start_services(units: list[str]) -> None:
    for unit in units:
        run(["systemctl", "--user", "start", unit])


def open_browser_port(team: Team, port: int) -> None:
    listen = os.environ.get("QUARK8S_LISTEN") or "localhost"
    addresses = listen_addresses(listen)
    console.print(
        f"[green]quark8s: http://localhost:{port}/quark8s/dashboard[/] (Chrome or Firefox; Ctrl-C stops)"
    )
    if listen == "all":
        console.print(
            f"[yellow]Listening on every address: anyone who can reach port {port} is signed in as you, no login.[/]"
        )
        if url := os.environ.get("QUARK8S_URL"):
            console.print(f"[dim]Other devices are sent to {url}, which must reach port {port} here.[/]")
        else:
            console.print(
                "[dim]Other devices need an HTTPS address: set QUARK8S_URL, then `just kind-up`.[/]"
            )
    # Keep the browser listener alive even when dev-sso or the cluster disappears.
    with tempfile.TemporaryDirectory() as tmp:
        binary = str(Path(tmp) / "kind-open")
        run(["go", "build", "-o", binary, "./cmd/kind-open"], cwd=ROOT / "services/workspace-gateway")
        try:
            run([binary, "--addresses", addresses, "--port", str(port), "--context", CONTEXT,
                 "--namespace", team.namespace])  # fmt: skip
        except KeyboardInterrupt:
            pass


def selftest() -> None:
    """Pure checks (no cluster, no AWS; CI runs them): every allow/deny boundary of the dev-sso identity guard."""
    allowed = [
        ("jane.doe@example.org", "quark8s_users,quark8s_admins"),
        ("jane.doe@example.org", ""),
        ("a+b_c%d-e@sub.example.org", "quark8s_profile_engineering"),
        ("x@y.io", "a,,b"),  # empty entries are dropped, not rejected
    ]
    refused = [
        ("", "g"),
        ("no-at-sign", "g"),
        ("x@localhost", ""),  # no dot in the domain
        ('a"b@example.org', ""),  # would end the nginx string
        ("a@example.org;", ""),
        ("a b@example.org", ""),
        ("a@example.org\nproxy_set_header X 1", ""),
        ("a@example.org", "g;h"),
        ("a@example.org", "g h"),
        ("a@example.org", 'g"'),
        ("a@example.org", "g\nh"),
        ("a@example.org", "g{h}"),
    ]
    for email, groups in allowed:
        assert valid_identity(email, groups), (email, groups)
    for email, groups in refused:
        assert not valid_identity(email, groups), (email, groups)
        try:
            identity_conf(email, groups)
        except SystemExit:
            pass
        else:
            raise AssertionError(f"identity_conf accepted {email!r} {groups!r}")
    conf = identity_conf("jane.doe@example.org", "a,,b")
    assert 'X-Forwarded-Email "jane.doe@example.org"' in conf and 'X-Forwarded-User "jane.doe"' in conf
    assert 'X-Forwarded-Groups "a,b"' in conf and conf.count("proxy_set_header") == 4
    assert 'X-Forwarded-Groups ""' in identity_conf(
        "jane.doe@example.org", ""
    )  # empty: nginx drops the header

    assert image_version("ARG X=1\nARG IMAGE_VERSION=0.3.11\nARG IMAGE_VERSION\n") == "0.3.11"
    new, old = "b" * 40, "a" * 40
    test_build = f"0.1.0-sha-{'a' * 12}"
    assert newest_published({"0.1.0", test_build}, "0.1.0", [new, old]) == test_build
    assert newest_published({"0.1.0", test_build}, "0.1.0", []) == "0.1.0"  # merged: the release
    assert newest_published({"0.0.9", test_build}, "0.1.0", [new]) is None  # never another version or branch
    for bad in ("", "ARG IMAGE_VERSION\n", "ARG IMAGE_VERSION=latest\n"):
        try:
            image_version(bad)
        except SystemExit:
            pass
        else:
            raise AssertionError("image_version accepted " + repr(bad))

    assert (
        linux_size(16, 27.6) == (14, 14) and linux_size(2, 4) == (4, 12) and linux_size(64, 256) == (62, 128)
    )
    for mode, host in (("disabled", ""), ("tailscale", ""), ("public", "h.example"), ("vpn", "10.0.0.1")):
        assert ssh_problem(mode, host) is None, (mode, host)
    for mode, host in (("", ""), ("on", "h"), ("Public", "h"), ("public", ""), ("vpn", "")):
        assert ssh_problem(mode, host), (mode, host)
    assert https_redirect_conf("") == ""
    redirect = https_redirect_conf("https://H.ts.net:8443")
    assert (
        'set $https_url "https://h.ts.net:8443";' in redirect and '$http_host = "h.ts.net:8443"' in redirect
    )
    assert r'"^(localhost|127\.0\.0\.1|\[::1\])$"' in redirect
    for bad_url in (
        "http://h",
        "https://",
        "https://h/x",
        'https://h"',
        "https://h;",
        "https://$host",
        "https://h\n",
    ):
        try:
            https_redirect_conf(bad_url)
        except SystemExit:
            pass
        else:
            raise AssertionError(f"https_redirect_conf accepted {bad_url!r}")

    assert listen_addresses("localhost") == "localhost"
    assert listen_addresses("all") == "0.0.0.0,::"
    for refused_listen in ("", "All", "0.0.0.0", "localhost,0.0.0.0", "10.0.0.1"):
        try:
            listen_addresses(refused_listen)
        except SystemExit:
            pass
        else:
            raise AssertionError(f"listen_addresses accepted {refused_listen!r}")

    assert ssh_bind_address("public", "h.example") == "0.0.0.0"
    assert ssh_bind_address("vpn", "10.0.0.1") == "10.0.0.1"
    try:
        ssh_bind_address("vpn", "0.0.0.0")  # every address, not just the VPN's
    except SystemExit:
        pass
    else:
        raise AssertionError("vpn would listen on every address")
    known = personas()
    assert {"base", "engineering", "sre"} <= set(known) and not {"t3", "bedrock-users"} & set(known)
    for rules in (DEFAULT_PERSONAS, "a=base", "a.b-c_d=base,x=engineering"):
        assert persona_rules_problem(rules, known) is None, rules
    for rules in (
        "",
        "a",
        "a=",
        "=base",
        "a=nope",
        "a=bedrock-users",
        "a=sre",
        "a=base,",
        "a b=base",
        "a=base;b=base",
        'a"=base',
    ):
        assert persona_rules_problem(rules, known), rules
    os.environ.pop("QUARK8S_PERSONAS", None)
    assert persona_rules(CHART) == [{"group": "quark8s_profile_engineering", "persona": "engineering"}]
    for value, want in (("", ["dev"]), ("acme,globex", ["acme", "globex"])):
        os.environ["QUARK8S_TEAMS"] = value
        assert [t.id for t in teams()] == want
    assert (one_team(None).id, one_team("globex").id) == ("acme", "globex")
    for bad in ("Acme", "a,a", "a,", "slipway-a"):
        os.environ["QUARK8S_TEAMS"] = bad
        try:
            teams()
        except SystemExit:
            pass
        else:
            raise AssertionError(f"teams accepted {bad!r}")
    assert reserved(16, 28949872, 14, 14) == {"cpu": "2", "memory": "14269808Ki"}
    assert reserved(8, 8 * 2**20, 14, 14) == {"cpu": "0", "memory": "0Ki"}  # smaller host: nothing to reserve
    want = (14, 14 * 2**20)
    assert same_size(want, want) and same_size((14, want[1] + 2**18), want)
    assert not any(same_size(s, want) for s in (None, (13, want[1]), (14, 13 * 2**20), (14, 15 * 2**20)))
    assert not any(cluster_name_problem(n) for n in (DEFAULT_CLUSTER, "quark8s-2", "a"))
    assert all(cluster_name_problem(n) for n in ("", "-a", "a-", "A", "a b", "a/b", "a" * 41))
    node_started = "2026-01-02T03:04:05.678901234Z"
    for ready, state, expected in (
        (True, {"running": {"startedAt": "2026-01-02T03:04:09Z"}}, True),
        (
            True,
            {"running": {"startedAt": "2026-01-01T00:00:00Z"}},
            False,
        ),  # status from before the node stopped
        (False, {"running": {"startedAt": "2026-01-02T03:04:09Z"}}, False),
        (False, {"waiting": {}}, False),
    ):
        pod = {"status": {"containerStatuses": [{"ready": ready, "state": state}]}}
        assert restarted_since(pod, node_started) is expected
    assert not restarted_since({"status": {}}, node_started)
    assert kib("14Gi") == kib("14680064Ki") == 14 * 2**20
    console.print("[green]selftest passed[/]")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--profile", default="quark8s-kind", help="macOS: Colima profile (default: %(default)s)")
    size = "for pods" if LINUX else "for the VM"
    # Defaults come from .env (`just install`); argparse converts these strings like it does the options.
    saved = os.environ.get
    p.add_argument(
        "--cpu",
        type=int,
        default=saved("QUARK8S_CPU") or DEFAULT_CPU,
        help=f"CPUs {size} (default: %(default)s)",
    )
    p.add_argument(
        "--memory",
        type=int,
        default=saved("QUARK8S_MEMORY") or DEFAULT_MEMORY_GIB,
        help=f"GiB {size} (default: %(default)s)",
    )
    p.add_argument("--disk", type=int, default=100, help="macOS: GiB for the VM (default: %(default)s)")
    sub = p.add_subparsers(dest="cmd", required=True)
    up = sub.add_parser("up", help="create the cluster, install Substrate and quark8s")
    up.add_argument(
        "--email",
        default=saved("QUARK8S_EMAIL") or None,
        help="identity dev-sso signs in as (default: QUARK8S_EMAIL, else the current one, else git user.email)",
    )
    up.add_argument(
        "--groups",
        default=saved("QUARK8S_GROUPS") or None,
        help=f"comma-separated groups (default: QUARK8S_GROUPS, else the current ones, else {DEFAULT_GROUPS})",
    )
    up.add_argument("--substrate-only", action="store_true", help="skip quark8s")
    up.add_argument(
        "--chart",
        default="local",
        help="local: this checkout's chart and services; published: the newest published build of this branch, else the "
        "release; or a published version (default: %(default)s)",
    )
    team = {"default": None, "help": "default: the first of QUARK8S_TEAMS"}
    as_ = sub.add_parser("as", help="switch dev-sso to another identity")
    as_.add_argument("email")
    as_.add_argument("groups", nargs="?", default="", help="comma-separated (default: none)")
    as_.add_argument("--team", **team)
    op = sub.add_parser("open", help=f"serve http://localhost:{OPEN_PORT} across cluster restarts")
    op.add_argument("--port", type=int, default=OPEN_PORT)
    op.add_argument("--take-port", action="store_true", help="stop whatever is using the port first")
    op.add_argument("--team", **team)
    ssh = sub.add_parser("ssh", help=f"serve SSH on port {SSH_PORT} (QUARK8S_SSH says on which address)")
    ssh.add_argument("--team", **team)
    mi = sub.add_parser("migrate", help="move existing workspaces to the image the last `up` deployed")
    mi.add_argument("--team", **team)
    sub.add_parser("policies", help="apply the cluster's NetworkPolicies again (after installing monitoring)")
    sub.add_parser("demo", help="counter suspend/resume gate")
    sub.add_parser("selftest", help="pure checks of the identity guard and template parsing (CI)")
    down = sub.add_parser("down", help="delete the cluster and stop the VM")
    down.add_argument(
        "--all", action="store_true", help="also delete the registry and image cache (macOS: the VM)"
    )
    a = p.parse_args()
    if a.cmd == "selftest":
        selftest()
        return 0

    if error := cluster_name_problem(CLUSTER):
        sys.exit(f"QUARK8S_CLUSTER {CLUSTER!r}: {error}")

    # Commands run in several folders, so a relative KUBECONFIG (.env) must mean the same file in each.
    if kubeconfig := os.environ.get("KUBECONFIG"):
        os.environ["KUBECONFIG"] = os.pathsep.join(str(ROOT / f) for f in kubeconfig.split(os.pathsep) if f)
    for tool in ("docker" if LINUX else "colima", "go", "helm", "kubectl", "curl", "git"):
        shutil.which(tool) or sys.exit(f"{tool} not found")

    if a.cmd == "down":
        st = local_docker() if LINUX else colima_status(a.profile)
        if st is not None:
            slipway_platform.checkout()
            env = docker_env(st)
            if cluster_exists(env):
                run(kind("delete", "cluster", "--name", CLUSTER), env=env, cwd=SRC)
            if LINUX and a.all:
                out(["docker", "rm", "--force", "--volumes", "kind-registry"], env=env)
                console.print("deleted kind-registry")
            elif not LINUX and (a.all or not cluster_names(env)):
                run(["colima", "stop", a.profile])
        if a.all and not LINUX:
            out(["colima", "delete", a.profile, "--force"])
            console.print(f"deleted colima profile {a.profile}")
        return 0

    if a.cmd == "as":
        switch_identity(one_team(a.team), a.email, a.groups)
        return 0
    if a.cmd == "migrate":
        migrate(one_team(a.team))
        return 0
    if a.cmd == "policies":
        slipway_platform.apply_policies(Cluster(CONTEXT), platform(teams()))
        return 0
    if a.cmd == "ssh":
        serve_ssh(one_team(a.team))
        return 0
    if a.cmd == "open":
        team = one_team(a.team)
        stopped = take_port(a.port) if a.take_port else []

        # A closed terminal or a kill must start them again too, not only Ctrl-C. Only the first signal counts (uv passes on
        # more than one): another would interrupt the cleanup and leave kind-open holding the port.
        def end(*_: object) -> None:
            for s in (signal.SIGTERM, signal.SIGHUP):
                signal.signal(s, signal.SIG_IGN)
            sys.exit(1)

        for s in (signal.SIGTERM, signal.SIGHUP):
            signal.signal(s, end)
        try:
            open_browser_port(team, a.port)
        finally:
            start_services(stopped)
        return 0

    st = local_docker() if LINUX else ensure_colima(a.profile, a.cpu, a.memory, a.disk)
    env = docker_env(st)
    slipway_platform.checkout()
    if a.cmd == "up":
        if cluster_exists(env):
            console.print(f"kind cluster {CLUSTER} exists; reinstalling Substrate over it")
            start_node(env)
        else:
            create_cluster(env)
        if LINUX:
            size_node(env, a.cpu, a.memory)
        wait_cluster(env)
        found = teams()
        install_substrate(env, found)
        if a.substrate_only:
            console.print(f"[green]Substrate is up on {CONTEXT}[/]; `just kind-demo` checks it")
            return 0
        with tempfile.TemporaryDirectory() as tmp:
            deploy_quark8s(env, found, chart_dir(a.chart, Path(tmp)), a.email, a.groups)
        console.print(
            f"[green]quark8s is up on {CONTEXT}[/]; `just kind-open` serves it at http://localhost:{OPEN_PORT}"
        )
    elif a.cmd == "demo":
        if not cluster_exists(env):
            sys.exit(
                f"kind cluster {CLUSTER} does not exist; run `just kind-up-substrate` (or `just kind-up`) first"
            )
        demo(env)
    return 0


if __name__ == "__main__":
    sys.exit(main())
