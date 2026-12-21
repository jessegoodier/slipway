#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///
"""Copy what a team can't lose out of its namespace, and back: its Secrets and ConfigMaps that Helm doesn't manage, and the
bundled database. For rebuilding or moving a cluster; `just sleep` and `just wake` use it. Workspaces' files are in Substrate's
snapshot storage, and Substrate's own database has to be kept too.

save            <dir>/<team>.secrets.json and <dir>/<team>.dump. With the encryption key next to the database, the directory
                is as sensitive as the cluster: keep it somewhere only the platform team can read.
restore-config  Recreates the Secrets and ConfigMaps that are missing, before the team's release is installed.
restore-db      Replaces the database with the dump, after the release is installed. Refuses if the database already has users,
                unless --replace. --dump takes another file, such as one of the backup job's.

Example: scripts/team_state.py --context my-cluster save ~/slipway-state acme globex
"""

import argparse
import json
import os
import subprocess
import sys
import time
from pathlib import Path

from rich.console import Console
from slipway_platform import Cluster, Team

console = Console()
# Everything that connects to the database. Stopped while it is replaced.
CLIENTS = ("workspace-gateway", "github-credential-provider", "ssh-gateway", "bedrock-finops-proxy")
SECRET_TYPES = {"Opaque", "kubernetes.io/tls", "kubernetes.io/dockerconfigjson"}


def ours(doc: dict) -> bool:
    """Created by a person or `slipway_platform.py secrets`: not by Helm, a controller or Kubernetes itself."""
    meta = doc["metadata"]
    if meta.get("ownerReferences") or meta.get("labels", {}).get("app.kubernetes.io/managed-by"):
        return False
    if doc["kind"] == "Secret":
        return doc.get("type", "Opaque") in SECRET_TYPES
    return meta["name"] != "kube-root-ca.crt"


def portable(doc: dict) -> dict:
    meta = {k: doc["metadata"][k] for k in ("name", "namespace", "labels") if k in doc["metadata"]}
    return {"apiVersion": "v1", "kind": doc["kind"], "metadata": meta} | {
        k: doc[k] for k in ("type", "data", "binaryData") if k in doc
    }


def write_private(path: Path, data: bytes) -> None:
    part = path.with_name(path.name + ".part")
    fd = os.open(part, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "wb") as f:
        f.write(data)
    part.replace(path)


def in_postgres(c: Cluster, team: Team, *cmd: str, stdin: bytes | None = None) -> bytes:
    r = subprocess.run(
        ["kubectl", "--context", c.context, "-n", team.namespace, "exec", "-i", "postgres-0", "--", *cmd],
        input=stdin or b"",
        capture_output=True,
        check=False,
    )
    if r.returncode:
        raise SystemExit(f"{team.id}: {cmd[0]} failed: {r.stderr.decode(errors='replace').strip()[-1500:]}")
    return r.stdout


def database(c: Cluster, team: Team) -> str:
    """The database's name, from the gateway's environment."""
    spec = c.json("-n", team.namespace, "get", "deployment", "workspace-gateway")["spec"]["template"]["spec"]
    env = {e["name"]: e.get("value") for x in spec["containers"] for e in x.get("env", [])}
    return env.get("PGDATABASE") or "slipway"


def bundled(c: Cluster, team: Team) -> bool:
    return c.exists("statefulset", "postgres", team.namespace)


def save(c: Cluster, team: Team, into: Path) -> None:
    found = c.json("-n", team.namespace, "get", "secrets,configmaps")["items"]
    docs = [portable(d) for d in found if ours(d)]
    if not any(d["kind"] == "Secret" for d in docs):
        raise SystemExit(f"{team.id}: no Secrets in {team.namespace}; nothing saved")
    write_private(into / f"{team.id}.secrets.json", json.dumps(docs, indent=1).encode())
    if not bundled(c, team):
        console.print(
            f"{team.id}: saved {len(docs)} objects; its database is external, back that up where it runs"
        )
        return
    dump = in_postgres(c, team, "pg_dump", "-U", "postgres", "--format=custom", database(c, team))
    listing = in_postgres(c, team, "pg_restore", "--list", stdin=dump)  # fails on a truncated file
    if b"TABLE DATA" not in listing:
        raise SystemExit(f"{team.id}: the dump has no tables")
    write_private(into / f"{team.id}.dump", dump)
    console.print(f"{team.id}: saved {len(docs)} objects and the database ({len(dump) // 1024} KiB)")


def restore_config(c: Cluster, team: Team, source: Path) -> None:
    made = []
    for d in json.loads((source / f"{team.id}.secrets.json").read_text()):
        if d["metadata"]["namespace"] != team.namespace:
            raise SystemExit(f"{team.id}.secrets.json is for {d['metadata']['namespace']}")
        if c.exists(d["kind"].lower(), d["metadata"]["name"], team.namespace):
            continue  # never replaces one
        c.run("create", "-f", "-", stdin=json.dumps(d))
        made.append(d["metadata"]["name"])
    console.print(f"{team.id}: restored {', '.join(made) or 'nothing, all of them exist'}")


def users(c: Cluster, team: Team, db: str) -> int:
    psql = ("psql", "-U", "postgres", "-d", db, "-Atc")
    if in_postgres(c, team, *psql, "select to_regclass('users')").strip() == b"":
        return 0
    return int(in_postgres(c, team, *psql, "select count(*) from users"))


def restore_db(c: Cluster, team: Team, dump: Path, *, replace: bool) -> None:
    if not bundled(c, team):
        console.print(f"{team.id}: its database is external, restore that where it runs")
        return
    db, data, ns = database(c, team), dump.read_bytes(), team.namespace
    in_postgres(c, team, "pg_restore", "--list", stdin=data)
    deployments = {d["metadata"]["name"]: d["spec"]["replicas"]
                   for d in c.json("-n", ns, "get", "deployments")["items"] if d["metadata"]["name"] in CLIENTS}  # fmt: skip
    try:
        for name in deployments:
            c.run("-n", ns, "scale", "deployment", name, "--replicas=0")
        for _ in range(60):
            pods = c.json("-n", ns, "get", "pods", "-l", f"app in ({','.join(CLIENTS)})")["items"]
            if not pods:
                break
            time.sleep(2)
        else:
            raise SystemExit(f"{team.id}: its services did not stop; nothing restored")
        # Counted with everything stopped, so that nobody who just signed up is lost.
        if (n := users(c, team, db)) and not replace:
            raise SystemExit(f"{team.id}: the database already has {n} user(s); --replace overwrites it")
        in_postgres(c, team, "pg_restore", "-U", "postgres", "-d", db, "--clean", "--if-exists",
                    "--single-transaction", "--exit-on-error", stdin=data)  # fmt: skip
    finally:
        for name, replicas in deployments.items():
            c.run("-n", ns, "scale", "deployment", name, f"--replicas={replicas}")
    for name in deployments:
        c.run("-n", ns, "rollout", "status", f"deployment/{name}", "--timeout=300s")
    console.print(f"{team.id}: database restored, {users(c, team, db)} user(s)")


def selftest() -> None:
    def obj(kind: str, name: str, **extra: object) -> dict:
        return {
            "kind": kind,
            "metadata": {"name": name, "namespace": "n", "uid": "x", **extra.pop("meta", {})},
            **extra,
        }  # type: ignore[arg-type]

    assert ours(obj("Secret", "slipway-encryption", type="Opaque"))
    assert ours(obj("ConfigMap", "issuer-ca"))
    assert not ours(obj("ConfigMap", "kube-root-ca.crt"))
    assert not ours(obj("Secret", "sh.helm.release.v1.slipway.v1", type="helm.sh/release.v1"))
    assert not ours(obj("ConfigMap", "postgres", meta={"labels": {"app.kubernetes.io/managed-by": "Helm"}}))
    assert not ours(obj("Secret", "x", type="Opaque", meta={"ownerReferences": [{}]}))
    assert portable(obj("Secret", "a", type="Opaque", data={"k": "dg=="})) == {
        "apiVersion": "v1", "kind": "Secret", "metadata": {"name": "a", "namespace": "n"}, "type": "Opaque",
        "data": {"k": "dg=="},
    }  # fmt: skip
    console.print("[green]selftest passed[/]")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--context", help="kubectl context")
    sub = p.add_subparsers(dest="cmd", required=True)
    for name in ("save", "restore-config", "restore-db"):
        s = sub.add_parser(name)
        s.add_argument("dir", type=Path)
        s.add_argument("teams", nargs="+")
        if name == "restore-db":
            s.add_argument("--replace", action="store_true", help="even if the database has users")
            s.add_argument("--dump", type=Path, help="this file instead of <dir>/<team>.dump (one team)")
    sub.add_parser("selftest", help="offline checks (CI)")
    a = p.parse_args()
    if a.cmd == "selftest":
        selftest()
        return 0
    if not a.context:
        p.error("--context is required")
    c, teams = Cluster(a.context), [Team(t) for t in a.teams]
    if a.cmd == "save":
        a.dir.mkdir(mode=0o700, parents=True, exist_ok=True)
        for t in teams:
            save(c, t, a.dir)
    elif a.cmd == "restore-config":
        for t in teams:
            restore_config(c, t, a.dir)
    else:
        if a.dump and len(teams) != 1:
            p.error("--dump takes one team")
        for t in teams:
            restore_db(c, t, a.dump or a.dir / f"{t.id}.dump", replace=a.replace)
    return 0


if __name__ == "__main__":
    sys.exit(main())
