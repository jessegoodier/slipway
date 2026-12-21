#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///
"""End-to-end test of two teams on the kind cluster: each works, and neither reaches the other.

Needs a cluster from `QUARK8S_TEAMS=acme,globex QUARK8S_SSH=vpn QUARK8S_SSH_HOST=127.0.0.1 scripts/kind.py up --email
jane@example.org --groups quark8s_users,quark8s_admins`. Both teams get a workspace for the same person, `jane`, so anything
keyed by user alone would mix them up. Re-running reuses the workspaces. Network isolation is scripts/netpol-probe.py's.

Saved API keys are made-up strings. The credential test sends one to www.kernel.org, which ignores it. (Not to a site on
Cloudflare: Substrate's egress gateway answers 503 when it rewrites requests to two of those, and Bob's API is one.)
"""

import argparse
import contextlib
import json
import os
import re
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path

import kind as kind_module
import slipway_platform
import yaml
from rich.console import Console
from slipway_platform import Team

ROOT = Path(__file__).resolve().parent.parent
CONTEXT = "kind-quark8s"
ORIGIN = "http://localhost:8080"  # an address the gateway knows (kind.py kind_public_urls)
USER, ADMIN = "jane", "quark8s_users,quark8s_admins"
console = Console()
failures: list[str] = []


def check(name: str, ok: bool, detail: str = "") -> bool:
    console.print(
        f"[green]ok  [/] {name}" if ok else f"[red bold]FAIL[/] {name}: {detail[:600]}", highlight=False
    )
    if not ok:
        failures.append(name)
    return ok


def need(name: str, ok: bool, detail: str = "") -> None:
    """A check the later ones depend on."""
    if not check(name, ok, detail):
        sys.exit(1)


def sh(*cmd: str, check: bool = True, stdin: str | None = None, timeout: int = 600) -> str:
    r = subprocess.run(cmd, capture_output=True, text=True, input=stdin, timeout=timeout, check=False)
    if check and r.returncode:
        sys.exit(f"{' '.join(cmd)}: {r.stderr.strip() or r.stdout.strip()}")
    return r.stdout.strip()


def kc(*args: str, **kw) -> str:
    return sh("kubectl", "--context", CONTEXT, *args, **kw)


def ate(*args: str, **kw) -> str:
    return sh(str(slipway_platform.kubectl_ate()), "--context", CONTEXT, *args, **kw)


def until(what, seconds: int, every: float = 3):
    """what()'s first truthy result, or its last one."""
    end = time.monotonic() + seconds
    while not (got := what()) and time.monotonic() < end:
        time.sleep(every)
    return got


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@dataclass
class Forward:
    """kubectl port-forward that starts again when its pod is replaced."""

    namespace: str
    target: str
    remote: int
    port: int = field(default_factory=free_port)
    proc: subprocess.Popen | None = None

    def up(self) -> None:
        def connects() -> bool:
            if self.proc is None or self.proc.poll() is not None:
                self.proc = subprocess.Popen(
                    ["kubectl", "--context", CONTEXT, "-n", self.namespace, "port-forward", self.target,
                     f"{self.port}:{self.remote}"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                )  # fmt: skip
                time.sleep(1)
            with contextlib.suppress(OSError), socket.create_connection(("127.0.0.1", self.port), 2):
                return True
            return False

        until(connects, 60, 1) or sys.exit(f"cannot reach {self.target} in {self.namespace}")

    def down(self) -> None:
        if self.proc:
            self.proc.terminate()
            self.proc.wait()
            self.proc = None


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_):
        return None


OPENER = urllib.request.build_opener(NoRedirect)


class Client:
    """One team as a user sees it: the browser, through dev-sso, and SSH."""

    def __init__(self, team: Team, keys: Path, user: str = USER):
        self.team, self.user = team, user
        self.key = keys / f"{team.id}-{user}"
        sh("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(self.key))
        self.web = Forward(team.namespace, "svc/dev-sso", 8080)
        self.ssh_port = Forward(team.namespace, "deployment/ssh-gateway", 2222)
        self.cookies = {"t4_notice": "3"}  # the first-visit notice (notice.go), read

    @property
    def atespace(self) -> str:
        return f"{self.team.id}-u-{self.user}"

    def http(
        self, path: str, data: dict | None = None, origin: str = ORIGIN
    ) -> tuple[int, str, dict[str, str]]:
        self.web.up()
        req = urllib.request.Request(
            f"http://127.0.0.1:{self.web.port}{path}",
            data=None if data is None else urllib.parse.urlencode(data).encode(),
            headers={
                "Host": "localhost:8080",
                "Cookie": "; ".join(f"{k}={v}" for k, v in self.cookies.items()),
            }
            | ({"Origin": origin} if data is not None else {}),
        )
        try:
            resp = OPENER.open(req, timeout=120)
        except urllib.error.HTTPError as e:
            resp = e
        except OSError as e:
            return 0, str(e), {}
        with resp:
            for c in resp.headers.get_all("Set-Cookie") or []:
                k, _, v = c.split(";", 1)[0].partition("=")
                self.cookies[k] = v
            return resp.status, resp.read().decode(errors="replace"), dict(resp.headers)

    def ssh(self, command: str, *, key: Path | None = None, timeout: int = 180) -> tuple[int, str]:
        """A command in the workspace, through the SSH gateway."""
        self.ssh_port.up()
        common = ["-F", "none", "-i", str(key or self.key), "-o", "IdentitiesOnly=yes", "-o", "BatchMode=yes",
                  "-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-o", "LogLevel=ERROR"]  # fmt: skip
        jump = " ".join(
            ["ssh", *common, "-W", "%h:%p", "-p", str(self.ssh_port.port), f"{self.user}@127.0.0.1"]
        )
        r = subprocess.run(
            ["ssh", *common, "-o", f"ProxyCommand={jump}", "dev@workspace.quark8s", command],
            capture_output=True, text=True, timeout=timeout, check=False,
        )  # fmt: skip
        return r.returncode, (r.stdout + r.stderr).strip()

    def down(self) -> None:
        self.web.down()
        self.ssh_port.down()


def workspace_ready(c: Client) -> None:
    def status() -> str:
        page = c.http("/quark8s/settings")[1]
        if 'class="pill ready">Ready' in page:
            return "ready"
        return "failed" if "Creating your workspace failed" in page else ""

    if status() != "ready":
        c.http("/quark8s/create", {"orchestrator": "quark"})
    need(
        f"{c.team.id}: workspace is ready",
        (got := until(status, 400)) == "ready",
        got or c.http("/quark8s/settings")[1],
    )
    code, body, headers = c.http("/quark8s/pair", {})
    need(
        f"{c.team.id}: pairing signs the browser in",
        code in (302, 303) and headers.get("Location") == "/",
        f"{code} {headers} {body}",
    )
    page = until(lambda: 'name="quark-hosted"' in c.http("/")[1], 60)
    check(f"{c.team.id}: Quark answers", bool(page), str(c.http("/")[:2]))


def actors(c: Client) -> list[dict]:
    got = json.loads(ate("get", "actors", "-a", c.atespace, "-o", "json") or "{}")
    return got if isinstance(got, list) else got.get("actors", [])


def save_ssh_key(c: Client) -> None:
    public = c.key.with_suffix(".pub").read_text()
    code, body, _ = c.http("/quark8s/ssh-keys", {"keys": public})
    need(f"{c.team.id}: SSH key saved", code == 200 and "Invalid SSH" not in body, f"{code} {body}")
    write = f"echo {c.team.id} > ~/team-test && cat ~/team-test"
    until(lambda: c.ssh(write)[0] == 0, 90)
    got = c.ssh("cat ~/team-test")
    need(
        f"{c.team.id}: SSH runs a command in the workspace",
        got == (0, c.team.id),
        str(got),
    )


def ssh_and_files(clients: list[Client]) -> None:
    for c in clients:
        save_ssh_key(c)
    for c, other in (clients, clients[::-1]):
        code, text = c.ssh("cat ~/team-test")
        check(f"{c.team.id}: home is its own", (code, text) == (0, c.team.id), text)
        code, text = c.ssh("true", key=other.key)
        check(f"{c.team.id}: refuses {other.team.id}'s SSH key", code != 0, text)


def settled(c: Client, command: str, want: str) -> str:
    """The command's outputs until it is `want` three times in a row: a changed policy takes some seconds to apply."""
    answers: list[str] = []
    until(lambda: answers.append(c.ssh(command)[1]) or answers[-3:] == [want] * 3, 45, 1)
    return " ".join(answers)


def egress_policy(c: Client) -> dict:
    return yaml.safe_load(ate("get", "egress-policy", "workspace", "-a", c.atespace, "-o", "yaml"))


def set_rules(c: Client, rules: list[dict]) -> None:
    manifest = egress_policy(c) | {"rules": rules}  # with its current version, which an update must name
    ate("update", "egress-policy", "workspace", "-a", c.atespace, "-f", "-", stdin=yaml.safe_dump(manifest))


def credentials(clients: list[Client]) -> None:
    """The egress gateway is shared, so only the provider keeps one team's keys from another team's workspace."""
    for c in clients:
        code, body, _ = c.http("/quark8s/bob", {"key": f"slipway-test-{c.team.id}-0123456789abcdef"})
        need(
            f"{c.team.id}: API key saved",
            code == 200 and "Saved. bob in your workspace" in body,
            f"{code} " + " ".join(re.findall(r'class="flash[^>]*>([^<]*)', body)),
        )
    a, b = clients
    need(f"{a.team.id}: one workspace in {a.atespace}", len(actors(a)) == 1, json.dumps(actors(a)))

    def fetch(owner: Client, want: str) -> str:
        """The answer to a request that needs owner's credential. A changed policy takes some seconds to apply."""
        rule = {"https": {"hostnames": ["www.kernel.org"], "effects": {"replaceHeaders": [{
            "header": "Authorization", "prefix": "apikey ",
            "credentialUri": f"ate-secret://{owner.team.id}.quark8s.internal/bob/api-key"}]}}}  # fmt: skip
        set_rules(a, [*rules, rule])
        curl = (
            "curl -sS --cacert /run/ate/egress-trust-bundle/trust-bundle.pem -o /dev/null -w '%{http_code}' -m 20 "
            "-H 'Authorization: apikey placeholder' https://www.kernel.org/"
        )
        return settled(a, curl, want)

    rules = egress_policy(a)["rules"]
    try:
        got = fetch(a, "200")
        check(f"{a.team.id}: gets its own credential", got.endswith("200 200 200"), got)
        got = fetch(b, "403")
        check(f"{a.team.id}: is refused {b.team.id}'s credential", got.endswith("403 403 403"), got)
        log = kc("-n", b.team.namespace, "logs", "-l", "app=github-credential-provider", "--since=1m")
        check(
            f"{b.team.id}: its provider logged the refusal",
            "fetch denied" in log and f"/{a.atespace}/" in log,
            log,
        )
    finally:
        set_rules(a, rules)


def admin_pages(clients: list[Client]) -> None:
    for c, other in (clients, clients[::-1]):
        code, body, _ = c.http("/quark8s/admin")
        check(
            f"{c.team.id}: admin page lists only its own workspaces",
            code == 200 and other.atespace not in body and other.team.namespace not in body,
            f"{code}",
        )
    a = clients[0]
    kind("as", f"{USER}@example.org", "quark8s_users", "--team", a.team.id)
    a.web.down()
    try:
        for path in ("/quark8s/admin", "/quark8s/settings/advanced"):
            code = c_code(a, path)
            check(f"{a.team.id}: non-admin is refused {path}", code == 403, str(code))
        code = a.http("/quark8s/create", {"orchestrator": "quark"}, origin="https://evil.example")[0]
        check(f"{a.team.id}: cross-origin POST is refused", code == 403, str(code))
    finally:
        kind("as", f"{USER}@example.org", ADMIN, "--team", a.team.id)
        a.web.down()


def c_code(c: Client, path: str) -> int:
    def answer() -> int:
        code = c.http(path)[0]
        return 0 if code in (502, 504) else code  # nginx is up before its upstream

    return until(answer, 30)


def kind(*args: str) -> None:
    sh(str(ROOT / "scripts/kind.py"), *args)


def restarts(c: Client) -> None:
    """Nothing lives only in a pod: the database is replaced, the workspace goes to storage and comes back."""
    ns = c.team.namespace
    kc("-n", ns, "delete", "pod", "postgres-0", "--wait=true")
    kc("-n", ns, "wait", "pod/postgres-0", "--for=condition=Ready", "--timeout=180s")
    page = until(lambda: 'class="pill ready">Ready' in c.http("/quark8s/settings")[1], 60)
    check(f"{c.team.id}: registry survives a database restart", bool(page))
    actor = actors(c)[0]["metadata"]["name"]
    ate("suspend", "actor", actor, "-a", c.atespace)
    until(lambda: "SUSPENDED" in json.dumps(actors(c)), 120)
    check(f"{c.team.id}: workspace suspends", "SUSPENDED" in json.dumps(actors(c)), json.dumps(actors(c)))
    code, text = c.ssh("cat ~/team-test")
    check(f"{c.team.id}: SSH wakes it with its files", (code, text) == (0, c.team.id), text)


def backup(c: Client) -> None:
    """The backup job's dump restores into an empty database."""
    ns = c.team.namespace
    kc("-n", ns, "delete", "job", "backup-test", "--ignore-not-found")
    kc("-n", ns, "create", "job", "backup-test", "--from=cronjob/postgres-backup")
    kc("-n", ns, "wait", "job/backup-test", "--for=condition=Complete", "--timeout=180s")
    restore = (
        "set -e; export PGPASSWORD=$(cat /secrets/superuser-password 2>/dev/null || echo $POSTGRES_PASSWORD); "
        "f=$(ls -t /backup/* | head -1); createdb -U postgres restore_test; "
        "trap 'dropdb -U postgres restore_test' EXIT; pg_restore -U postgres --exit-on-error -d restore_test $f; "
        "psql -U postgres -d restore_test -Atc 'select count(*) from users'"
    )
    got = kc("-n", ns, "exec", "postgres-0", "--", "bash", "-c", restore)
    check(
        f"{c.team.id}: the backup restores",
        got.splitlines()[-1].isdigit() and int(got.splitlines()[-1]) >= 1,
        got,
    )
    kc("-n", ns, "delete", "job", "backup-test")


def pods(team: Team) -> set[str]:
    found = json.loads(kc("-n", team.namespace, "get", "pods", "-o", "json"))["items"]
    return {p["metadata"]["uid"] for p in found}


def helm(*args: str) -> None:
    sh("helm", "--kube-context", CONTEXT, *args)


def independent_releases(a: Client, b: Client) -> None:
    """Changing or removing team b's release leaves team a alone, and b's data outlives its release."""
    before = pods(a.team)
    values = sh("helm", "--kube-context", CONTEXT, "get", "values", "slipway", "-n", b.team.namespace, "-o", "yaml")  # fmt: skip
    chart = str(ROOT / "charts/slipway")
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
        f.write(values)
        f.flush()
        install = ["upgrade", "--install", "slipway", chart, "-n", b.team.namespace, "-f", f.name, "--wait", "--timeout", "5m"]  # fmt: skip
        helm(*install, "--set", "gateway.idleTimeoutMax=5h")
        check(f"upgrading {b.team.id} leaves {a.team.id}'s pods alone", pods(a.team) == before)
        helm("uninstall", "slipway", "-n", b.team.namespace, "--wait")
        b.down()
        code, text = a.ssh("cat ~/team-test")
        check(f"{a.team.id} works while {b.team.id} is uninstalled", (code, text) == (0, a.team.id), text)
        helm(*install)
    # nginx looks the gateway's Service up at start, and the reinstall made a new one. oauth2-proxy is in the release.
    kc("-n", b.team.namespace, "rollout", "restart", "deployment/dev-sso")
    kc("-n", b.team.namespace, "rollout", "status", "deployment/dev-sso", "--timeout=120s")
    b.down()
    page = until(lambda: 'class="pill ready">Ready' in b.http("/quark8s/settings")[1], 90)
    check(f"{b.team.id}: its data is back after a reinstall", bool(page))
    code, text = b.ssh("cat ~/team-test")
    check(f"{b.team.id}: its workspace is back too", (code, text) == (0, b.team.id), text)


def rebuilt_namespace(b: Client, teams: list[Team], state: Path) -> None:
    """team_state.py brings a team back after its namespace, with the Secrets and the database, is gone (`just wake`)."""
    ns, tool = b.team.namespace, (str(ROOT / "scripts/team_state.py"), "--context", CONTEXT)
    sh(*tool, "save", str(state), b.team.id)
    modes = {oct(p.stat().st_mode & 0o777) for p in state.iterdir()}
    check(f"{b.team.id}: its saved state is private", modes == {"0o600"}, str(modes))
    b.down()
    helm("uninstall", "slipway", "-n", ns, "--wait")
    kc("delete", "namespace", ns, "--wait")
    slipway_platform.Cluster(CONTEXT).apply(slipway_platform.namespace_docs((b.team,)))
    sh(*tool, "restore-config", str(state), b.team.id)
    up(teams)
    sh(*tool, "restore-db", str(state), b.team.id)
    r = subprocess.run(
        [*tool, "restore-db", str(state), b.team.id], capture_output=True, text=True, check=False
    )
    check(f"{b.team.id}: a database with users isn't replaced", r.returncode != 0 and "--replace" in r.stdout + r.stderr, r.stdout + r.stderr)  # fmt: skip
    page = until(lambda: 'class="pill ready">Ready' in b.http("/quark8s/settings")[1], 90)
    check(f"{b.team.id}: its registry is back in a new namespace", bool(page))
    code, text = b.ssh("cat ~/team-test")
    check(f"{b.team.id}: its workspace is back in a new namespace", (code, text) == (0, b.team.id), text)


def bedrock(a: Client, b: Client, keys: Path) -> None:
    """charts/slipway-bedrock in team a, against k8s/kind/bedrock-stub.yaml: only workspaces of a's granted users get in."""
    ns = a.team.namespace
    kc("-n", ns, "apply", "-f", str(ROOT / "k8s/kind/bedrock-stub.yaml"))
    kc("-n", ns, "create", "secret", "generic", "slipway-bedrock-aws", "--from-literal=access-key-id=stub",
       "--from-literal=secret-access-key=stub", check=False)  # fmt: skip
    stub = {"podSelector": {"matchLabels": {"app": "bedrock-stub"}}}
    arn = "arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/stub"
    values = {
        "images": {"bedrock-finops-proxy": kind_module.push_service(kind_module.docker_env(kind_module.local_docker()), "bedrock-finops-proxy")},
        "replicas": 1,
        "modelProfiles": {"claude-sonnet-5-5": arn},
        "invokerRoleArn": "arn:aws:iam::111122223333:role/stub",
        "endpoints": {"bedrock": "http://bedrock-stub:8080", "sts": "http://bedrock-stub:8080"},
        "network": {"extraEgress": [{"to": [stub], "ports": [{"port": 8080, "protocol": "TCP"}]}]},
    }  # fmt: skip
    slipway = ["upgrade", "slipway", str(ROOT / "charts/slipway"), "-n", ns, "--reuse-values", "--wait", "--timeout", "5m"]  # fmt: skip
    helm(*slipway, "--set", "bedrock.enabled=true,bedrock.groups={bedrock_users}")
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as f:
        yaml.safe_dump(values, f)
        f.flush()
        helm("upgrade", "--install", "slipway-bedrock", str(ROOT / "charts/slipway-bedrock"), "-n", ns, "-f", f.name,
             "--wait", "--timeout", "5m")  # fmt: skip
    host = f"http://bedrock-proxy.{ns}.svc.cluster.local:8080"
    call = (
        "curl -sS -o /dev/null -w '%{http_code}' -m 20 -H 'Authorization: Bearer placeholder' -d '{\"messages\":[]}' "  # gitleaks:allow
        f"{host}/model/us.anthropic.claude-sonnet-5-5/invoke"
    )
    a.down()
    code, text = a.ssh(call)
    check(f"{a.team.id}: a workspace without the grant is refused", "200" not in text, f"{code} {text}")

    rules = egress_policy(b)["rules"]
    jwt = {"header": "Authorization", "prefix": "Bearer ", "actorJwt": {"audiences": ["bedrock-proxy"], "expirationSeconds": 900}}  # fmt: skip
    proxy = {"hostnames": [host.removeprefix("http://").removesuffix(":8080")], "ports": {"numbers": [8080]}}
    try:
        set_rules(b, [*rules, {"http": {**proxy, "effects": {"replaceHeaders": [jwt]}}}])
        got = settled(b, call, "401")
        check(
            f"{b.team.id}: a workspace with a valid token is refused by {a.team.id}'s proxy",
            got.endswith("401 401 401"),
            got,
        )
    finally:
        set_rules(b, rules)

    for c in (a, b):  # room for a third workspace on the one worker
        ate("suspend", "actor", "workspace", "-a", c.atespace)
        until(lambda c=c: "SUSPENDED" in json.dumps(actors(c)), 120)
    kim = Client(a.team, keys, "kim")
    kind("as", "kim@example.org", f"{ADMIN},bedrock_users", "--team", a.team.id)
    try:
        workspace_ready(kim)
        save_ssh_key(kim)
        got = settled(kim, call, "200")
        check(f"{a.team.id}: a granted workspace reaches Bedrock", got.endswith("200 200 200"), got)
        sql = "select user_id, count(*) > 0, sum(cost_usd) > 0 from bedrock_ledger group by 1"
        got = kc("-n", ns, "exec", "postgres-0", "--", "psql", "-U", "postgres", "-d", "slipway", "-Atc", sql)
        check(f"{a.team.id}: the spend is recorded for that user", got == "kim|t|t", got)
        page = kim.http("/quark8s/dashboard")[1]
        check(f"{a.team.id}: the dashboard shows Bedrock spend", "Bedrock" in page)
        other = kc("-n", b.team.namespace, "exec", "postgres-0", "--", "psql", "-U", "postgres", "-d", "slipway", "-Atc",
                   "select count(*) from bedrock_ledger")  # fmt: skip
        check(f"{b.team.id}: its ledger is empty", other == "0", other)
    finally:
        kim.down()
        ate("suspend", "actor", "workspace", "-a", kim.atespace, check=False)
        kind("as", f"{USER}@example.org", ADMIN, "--team", a.team.id)
    helm("uninstall", "slipway-bedrock", "-n", ns)
    kc("-n", ns, "delete", "-f", str(ROOT / "k8s/kind/bedrock-stub.yaml"))
    helm(*slipway, "--set", "bedrock.enabled=false,bedrock.groups=null")
    out = kc("-n", ns, "exec", "deployment/workspace-gateway", "--", "/workspace-gateway", "migrate")
    check(
        f"{a.team.id}: without the add-on, a granted workspace still updates",
        "br-workspace-" in out,
        out[-500:],
    )


def up(teams: list[Team]) -> None:
    env = os.environ | {"QUARK8S_TEAMS": ",".join(t.id for t in teams), "QUARK8S_SSH": "vpn", "QUARK8S_SSH_HOST": "127.0.0.1"}  # fmt: skip
    r = subprocess.run([str(ROOT / "scripts/kind.py"), "up", "--email", f"{USER}@example.org", "--groups", ADMIN], env=env, capture_output=True, text=True, check=False)  # fmt: skip
    if r.returncode:
        sys.exit(f"kind.py up: {(r.stdout + r.stderr)[-3000:]}")


def add_team(clients: list[Client], third: Client) -> None:
    """A new team restarts Substrate's two proxies, which every team shares. Running workspaces carry on."""

    def egress_pods() -> set[str]:
        found = json.loads(kc("-n", "ate-system", "get", "pods", "-l", "app=atenet-egress", "-o", "json"))
        return {p["metadata"]["uid"] for p in found["items"] if not p["metadata"].get("deletionTimestamp")}

    def marker(c: Client) -> str:
        got = c.ssh("pgrep -f '[s]leep 98765' | head -1")[1]
        return got if re.fullmatch(r"\d+", got) else ""

    for c in clients:
        c.ssh("setsid sleep 98765 >/dev/null 2>&1 </dev/null &")
    before, proxies = {c.team.id: marker(c) for c in clients}, egress_pods()
    teams = [c.team for c in clients]
    up([*teams, third.team])
    for c in clients:
        c.down()
    check("Substrate's egress gateway was replaced", not proxies & egress_pods())
    labels = json.loads(kc("get", "namespace", third.team.namespace, "-o", "json"))["metadata"]["labels"]
    level = labels.get("pod-security.kubernetes.io/enforce")
    check(f"{third.team.id}: namespace is restricted", level == "restricted", str(level))
    page = third.http("/quark8s/setup")
    check(
        f"{third.team.id}: a new user is asked for an orchestrator",
        page[0] == 200 and 'name="orchestrator"' in page[1],
        str(page),
    )
    for c in clients:
        got = until(lambda c=c: marker(c), 90)
        check(
            f"{c.team.id}: its processes survive a new team",
            bool(got) and got == before[c.team.id],
            f"{before[c.team.id]} -> {got}",
        )
        c.ssh("pkill -f '[s]leep 98765'")
    third.down()
    helm("uninstall", "slipway", "-n", third.team.namespace)
    kc("delete", "namespace", third.team.namespace)
    up(teams)


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--teams", default="acme,globex", help="two, comma-separated (default: %(default)s)")
    ap.add_argument(
        "--quick", action="store_true", help="skip restarts, backup, reinstall and the third team"
    )
    args = ap.parse_args()
    teams = [Team(t) for t in args.teams.split(",")]
    if len(teams) != 2:
        sys.exit("--teams needs two")
    with tempfile.TemporaryDirectory() as tmp:
        clients = [Client(t, Path(tmp)) for t in teams]
        a, b = clients
        try:
            for c in clients:
                workspace_ready(c)
            ssh_and_files(clients)
            credentials(clients)
            admin_pages(clients)
            if not args.quick:
                restarts(a)
                backup(a)
                independent_releases(a, b)
                rebuilt_namespace(b, teams, Path(tmp) / "state")
                bedrock(a, b, Path(tmp))
                add_team(clients, Client(Team("initech"), Path(tmp)))
        finally:
            for c in clients:
                c.down()
    if failures:
        console.print(f"[red bold]{len(failures)} failed[/]")
        sys.exit(1)
    console.print("[green]all passed[/]")


if __name__ == "__main__":
    main()
