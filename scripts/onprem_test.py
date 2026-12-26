#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///
"""Installs slipway as docs/install.md does on a cluster somebody else made, and signs in.

kind.py takes shortcuts: Substrate's kind profile, no single sign-on, and no checks of who is asking. This does not. On an
empty kind cluster it puts an S3 server (rustfs) and an OIDC issuer (Dex), then runs `slipway_platform.py preflight
--network`, `up` and `secrets`, and installs the chart with its defaults, so oauth2-proxy and the ID token check are on and
the workspace image comes from ghcr.io. The services' images are built from this checkout.

Needs the cluster name quark8s (QUARK8S_CLUSTER) to be free: run `scripts/kind.py down` first. Leaves the cluster running.
"""

import argparse
import http.cookiejar
import ssl
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

import kind as kind_module
import slipway_platform
import yaml
from slipway_platform import Cluster, Team
from two_team_test import CONTEXT, Forward, ate, check, failures, kc, need, sh, until

ROOT = Path(__file__).resolve().parent.parent
PLATFORM = ROOT / "scripts/slipway_platform.py"
TEAM, HOST = Team("acme"), "acme.example.com"
USER_EMAIL, USER_GROUP = "kilgore@kilgore.trout", "authors"  # who Dex's mock connector signs in
DEX_IMAGE = (
    "ghcr.io/dexidp/dex:v2.45.1@sha256:8499afd690c437f52301efd2b05b2455da5bd2dfc20332cd697dc9937f808462"
)


def storage() -> list[dict]:
    """Substrate's own rustfs manifests for kind, in a namespace of their own, as storage outside Substrate would be."""
    text = (slipway_platform.checkout() / "manifests/ate-install/kind/rustfs.yaml").read_text()
    docs = [d for d in yaml.safe_load_all(text) if d and d["kind"] != "NetworkPolicy"]
    docs = yaml.safe_load(yaml.safe_dump(docs).replace("rustfs.ate-system.svc", "rustfs.storage.svc"))
    for d in docs:
        d["metadata"]["namespace"] = "storage"
    return [{"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "storage"}}, *docs]


def dex(tmp: Path) -> tuple[list[dict], str]:
    """An issuer with a certificate from a private CA, as many on-prem ones have."""
    san = tmp / "san"
    san.write_text(
        "subjectAltName=DNS:dex.dex.svc\nauthorityKeyIdentifier=keyid\nsubjectKeyIdentifier=hash\n"
    )
    sh("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "2", "-addext", "keyUsage=critical,keyCertSign", "-subj", "/CN=test-ca",
       "-keyout", str(tmp / "ca.key"), "-out", str(tmp / "ca.crt"))  # fmt: skip
    sh("openssl", "req", "-newkey", "rsa:2048", "-nodes", "-subj", "/CN=dex", "-keyout", str(tmp / "tls.key"),
       "-out", str(tmp / "tls.csr"))  # fmt: skip
    sh("openssl", "x509", "-req", "-days", "2", "-in", str(tmp / "tls.csr"), "-CA", str(tmp / "ca.crt"), "-CAkey",
       str(tmp / "ca.key"), "-CAcreateserial", "-extfile", str(san), "-out", str(tmp / "tls.crt"))  # fmt: skip
    config = {
        "issuer": "https://dex.dex.svc:5556",
        "storage": {"type": "memory"},
        "web": {"https": "0.0.0.0:5556", "tlsCert": "/tls/tls.crt", "tlsKey": "/tls/tls.key"},
        "oauth2": {"skipApprovalScreen": True},
        "connectors": [{"type": "mockCallback", "id": "mock", "name": "mock"}],
        "staticClients": [{
            "id": "slipway-acme", "name": "slipway", "secret": "test-client-secret",
            "redirectURIs": [f"https://{HOST}/oauth2/callback"],
        }],
    }  # fmt: skip
    labels = {"app": "dex"}
    data = {
        "config.yaml": yaml.safe_dump(config),
        "tls.crt": (tmp / "tls.crt").read_text(),
        "tls.key": (tmp / "tls.key").read_text(),
    }
    docs = [
        {"apiVersion": "v1", "kind": "Namespace", "metadata": {"name": "dex"}},
        {"apiVersion": "v1", "kind": "Secret", "metadata": {"name": "dex", "namespace": "dex"}, "stringData": data},
        {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "dex", "namespace": "dex"},
         "spec": {"selector": labels, "ports": [{"port": 5556}]}},
        {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "dex", "namespace": "dex"},
         "spec": {"selector": {"matchLabels": labels}, "template": {"metadata": {"labels": labels}, "spec": {
             "containers": [{"name": "dex", "image": DEX_IMAGE, "args": ["dex", "serve", "/tls/config.yaml"],
                             "readinessProbe": {"tcpSocket": {"port": 5556}},
                             "volumeMounts": [{"name": "tls", "mountPath": "/tls"}]}],
             "volumes": [{"name": "tls", "secret": {"secretName": "dex"}}]}}}},
    ]  # fmt: skip
    return docs, (tmp / "ca.crt").read_text()


def values(images: dict) -> dict:
    """What a platform team writes for a team, plus the images a release would have published."""
    to_dex = {
        "to": [{"namespaceSelector": {"matchLabels": {"kubernetes.io/metadata.name": "dex"}}}],
        "ports": [{"port": 5556, "protocol": "TCP"}],
    }
    return {
        "team": TEAM.id,
        "hostname": HOST,
        "oidc": {
            "issuerUrl": "https://dex.dex.svc:5556",
            "allowedGroups": [USER_GROUP],
            "caConfigMap": "issuer-ca",
        },
        "adminGroups": ["acme_admins"],
        "route": {"type": "none"},  # kind has no Gateway or Ingress controller
        "network": {"extraEgress": [to_dex]},
        "images": images,
        "postgres": {"storage": "1Gi", "backup": {"storage": "1Gi"}},
        "workspaces": {"cpuMillicores": 2000, "memoryBytes": 4 << 30},
    }


class Browser:
    """Follows redirects between the team's address and the issuer, each through its port-forward."""

    def __init__(self, ca: str):
        self.jar = http.cookiejar.CookieJar()
        self.app = Forward(TEAM.namespace, "svc/oauth2-proxy", 80)
        self.issuer = Forward("dex", "svc/dex", 5556)
        self.ca = ssl.create_default_context(cadata=ca)

    def send(self, url: str, data: dict | None = None, headers: dict | None = None) -> tuple[int, str, str]:
        for _ in range(12):
            u = urllib.parse.urlsplit(url)
            forward = self.app if u.netloc == HOST else self.issuer
            forward.up()
            # The address bar says https://acme.example.com; TLS would end at the Gateway, so this hop is plain.
            scheme = "http" if u.netloc == HOST else "https"
            body = None if data is None else urllib.parse.urlencode(data).encode()
            req = urllib.request.Request(url, data=body, headers=headers or {})
            self.jar.add_cookie_header(req)
            real = urllib.request.Request(
                f"{scheme}://127.0.0.1:{forward.port}{u.path}{'?' + u.query if u.query else ''}",
                data=body,
                headers={**(headers or {}), "Host": u.netloc, "X-Forwarded-Proto": "https"}
                | ({"Cookie": req.get_header("Cookie")} if req.has_header("Cookie") else {})
                | ({"Origin": f"https://{HOST}"} if data is not None and "Origin" not in (headers or {}) else {}),
            )  # fmt: skip
            self.ca.check_hostname = False
            opener = urllib.request.build_opener(NoRedirect, urllib.request.HTTPSHandler(context=self.ca))
            try:
                resp = opener.open(real, timeout=60)
            except urllib.error.HTTPError as e:
                resp = e
            with resp:
                text = resp.read().decode(errors="replace")
                self.jar.extract_cookies(resp, req)
                if resp.status in (301, 302, 303, 307) and (to := resp.headers.get("Location")):
                    url, data = urllib.parse.urljoin(url, to), None
                    continue
                return resp.status, text, url
        sys.exit(f"too many redirects, last to {url}")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *_):
        return None


def platform(tmp: Path, *args: str) -> None:
    r = subprocess.run([str(PLATFORM), "-f", str(tmp / "platform.yaml"), *args], check=False)
    need(f"slipway_platform.py {' '.join(args[:2])}", r.returncode == 0, "see above")


def secret_files(ns: str, name: str, tmp: Path, data: dict[str, str]) -> None:
    args = []
    for k, v in data.items():
        (tmp / k).write_text(v)
        args.append(f"--from-file={k}={tmp / k}")
    kc("-n", ns, "create", "secret", "generic", name, *args)


def install(tmp: Path) -> str:
    if error := kind_module.cluster_name_problem(kind_module.CLUSTER):
        sys.exit(f"QUARK8S_CLUSTER {kind_module.CLUSTER!r}: {error}")
    env = kind_module.docker_env(kind_module.local_docker())
    slipway_platform.checkout()
    if kind_module.cluster_exists(env):
        sys.exit(f"a kind cluster named {kind_module.CLUSTER} exists: run `scripts/kind.py down` first")
    kind_module.create_cluster(env)
    kind_module.size_node(env, kind_module.DEFAULT_CPU, kind_module.DEFAULT_MEMORY_GIB)
    c = Cluster(CONTEXT)
    docs, ca = dex(tmp)
    c.apply([*storage(), *docs])
    for target in ("deployment/rustfs", "deployment/dex"):
        kc("-n", "storage" if "rustfs" in target else "dex", "rollout", "status", target, "--timeout=300s")
    (tmp / "platform.yaml").write_text(yaml.safe_dump({
        "context": CONTEXT, "teams": [{"id": TEAM.id}], "workers": kind_module.WORKERS,
        "substrate": {"snapshotLocation": "s3://ate-snapshots/", "storage": {
            "endpoint": "http://rustfs.storage.svc:9000", "region": "us-east-1", "pathStyle": True}},
    }))  # fmt: skip
    kc("create", "namespace", "ate-system")
    secret_files(
        "ate-system",
        "snapshot-storage",
        tmp,
        {"access-key-id": "rustfsadmin", "secret-access-key": "rustfsadmin"},
    )
    platform(tmp, "preflight", "--network")
    platform(tmp, "up")
    (tmp / "client-secret").write_text("test-client-secret")
    platform(tmp, "secrets", TEAM.id, "--oidc-client-id", "slipway-acme", "--oidc-client-secret-file",
             str(tmp / "client-secret"))  # fmt: skip
    ns = TEAM.namespace
    kc("-n", ns, "create", "configmap", "issuer-ca", f"--from-file=ca.crt={tmp / 'ca.crt'}")
    images = {
        n: kind_module.push_service(env, n) for n in ("workspace-gateway", "github-credential-provider")
    }
    # Until .github/workflows/publish.yml has copied them to ghcr.io.
    images["postgres"] = {"repository": "docker.io/library/postgres"}
    images["oauth2-proxy"] = {"repository": "quay.io/oauth2-proxy/oauth2-proxy"}
    (tmp / "acme.yaml").write_text(yaml.safe_dump(values(images)))
    sh("helm", "--kube-context", CONTEXT, "upgrade", "--install", "slipway", str(ROOT / "charts/slipway"), "-n", ns,
       "-f", str(tmp / "acme.yaml"), "--wait", "--timeout", "10m")  # fmt: skip
    return ca


def use(b: Browser) -> None:
    home = f"https://{HOST}/quark8s/settings"
    code, body, url = b.send(home)
    need(
        "signing in at the issuer leads back to the team's address",
        code == 200 and url.startswith(f"https://{HOST}/"),
        f"{code} {url} {body[:500]}",
    )
    check("the first page is the notice", "I understand, continue" in body, body)
    b.send(f"https://{HOST}/quark8s/notice", {})
    code, body, _ = b.send(home)
    check("the gateway knows who signed in", code == 200 and USER_EMAIL in body, f"{code} {body}")
    code = b.send(f"https://{HOST}/quark8s/admin")[0]
    check("someone outside adminGroups is not an admin", code == 403, str(code))

    b.send(f"https://{HOST}/quark8s/create", {"orchestrator": "quark"})
    pill = 'class="pill ready">Ready'

    def created() -> str:
        text = b.send(home)[1]
        return text if pill in text or "Creating your workspace failed" in text else ""

    page = until(created, 900)  # the image is several GB
    need("a workspace starts from the image on ghcr.io", pill in page, page or b.send(home)[1])
    b.send(f"https://{HOST}/quark8s/pair", {})
    page = until(lambda: 'name="quark-hosted"' in b.send(f"https://{HOST}/")[1], 60)
    check("Quark answers", bool(page))
    ate("suspend", "actor", "workspace", "-a", "acme-u-kilgore")
    got = until(lambda: "SUSPENDED" in ate("get", "actors", "-a", "acme-u-kilgore", "-o", "json"), 120)
    check("it suspends to the S3 storage", bool(got))
    page = until(lambda: 'name="quark-hosted"' in b.send(f"https://{HOST}/")[1], 120)
    check("and comes back", bool(page))


def forged_headers() -> None:
    """Whoever reaches the gateway without oauth2-proxy can send any header, so the ID token is what counts."""
    gateway = Forward(TEAM.namespace, "svc/workspace-gateway", 8080)
    gateway.up()
    req = urllib.request.Request(
        f"http://127.0.0.1:{gateway.port}/quark8s/settings",
        headers={
            "Host": HOST,
            "X-Forwarded-Email": USER_EMAIL,
            "X-Forwarded-Groups": "acme_admins",
            "Cookie": "t4_notice=3",
        },
    )
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            code = resp.status
    except urllib.error.HTTPError as e:
        code = e.code
    gateway.down()
    check("the gateway refuses forged identity headers", code in (401, 403), str(code))


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--installed", action="store_true", help="only sign in, to what an earlier run installed")
    args = ap.parse_args()
    started = time.monotonic()
    if args.installed:
        ca = kc("-n", TEAM.namespace, "get", "configmap", "issuer-ca", "-o", r"jsonpath={.data.ca\.crt}")
    else:
        with tempfile.TemporaryDirectory() as tmp:
            ca = install(Path(tmp))
    b = Browser(ca)
    try:
        use(b)
        forged_headers()
    finally:
        b.app.down()
        b.issuer.down()
    if failures:
        sys.exit(f"{len(failures)} failed")
    print(f"all passed in {(time.monotonic() - started) / 60:.0f} min")


if __name__ == "__main__":
    main()
