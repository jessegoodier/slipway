#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "boto3[crt]>=1.44.20",  # crt: needed for `aws login` (login_session) profiles
#     "awscrt>=0.38.0",
#     "rich>=15.0.0",
# ]
# ///

"""Keep Substrate's egress MITM CA (ate-system/egress-mitm-ca-pool) across `just sleep` / `just wake`.

Workspaces resume from memory snapshots, so long-running processes keep the trust bundle they read at start. Node
(Quark's server) reads NODE_EXTRA_CA_CERTS once, so a new CA after a wake makes every Quark call to GitHub fail TLS with
"Could not reach GitHub" while new processes (gh, git) work. ate-setup keeps an existing pool Secret, so restoring
the old one before `just platform` keeps the CA, and every resumed process keeps trusting it.

  backup   copy the cluster's Secret to Secrets Manager (`just sleep` runs it first; `just platform` after install)
  restore  recreate the Secret from Secrets Manager if the cluster has none (`just platform`, before ate-setup)

The CA's private key only travels through boto3 and kubectl's stdin/stdout, never argv or the terminal.
"""

import argparse
import json
import subprocess
import sys
from enum import Enum

import boto3
from botocore.exceptions import ClientError
from rich.console import Console

console = Console()

NAMESPACE = "ate-system"
NAME = "egress-mitm-ca-pool"
SM_SECRET = "agent-platform/egress-mitm-ca-pool"
# What ate-setup writes (steps/create.go newCAPoolSecretData): the pool, plus the active root for atenet-egress.
KEYS = ("pool", "tls.crt", "tls.key")

CaData = dict[str, str]  # Secret .data: key -> base64


class Action(Enum):
    NOTHING = "nothing"
    STORE = "store"  # write the cluster's CA to Secrets Manager
    CREATE = "create"  # write the stored CA into the cluster
    KEEP_CLUSTER = "keep-cluster"  # both exist and differ: leave the live cluster alone, warn


def restore_action(cluster: CaData | None, stored: CaData | None) -> Action:
    """What `restore` does. It never replaces a CA the cluster already has: atenet-egress signs with it and resumed
    workspaces may trust it, so swapping it is a rotation, not a restore."""
    if cluster is not None and stored is not None and cluster != stored:
        return Action.KEEP_CLUSTER
    if cluster is None and stored is not None:
        return Action.CREATE
    # Nothing stored yet (first install: ate-setup generates one, the backup after it stores it), or already equal.
    return Action.NOTHING


def backup_action(cluster: CaData | None, stored: CaData | None) -> Action:
    """What `backup` does. The cluster's CA is the one in use, so it wins over an older stored copy."""
    if cluster is None:
        raise SystemExit(f"{NAMESPACE}/{NAME} not found in the cluster: nothing to back up")
    return Action.NOTHING if cluster == stored else Action.STORE


def valid(data: object) -> CaData | None:
    """The pool's three keys as non-empty strings, or None."""
    if not isinstance(data, dict):
        return None
    out = {k: data.get(k) for k in KEYS}
    return out if all(isinstance(v, str) and v for v in out.values()) else None  # type: ignore[return-value]


def kubectl(context: str, *args: str, stdin: str | None = None) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["kubectl", "--context", context, *args],
        input=stdin,
        text=True,
        capture_output=True,
        check=False,
    )


def cluster_ca(context: str) -> CaData | None:
    r = kubectl(
        context,
        "-n",
        NAMESPACE,
        "get",
        "secret",
        NAME,
        "-o",
        "json",
        "--ignore-not-found",
    )
    if r.returncode:
        raise SystemExit(f"reading {NAMESPACE}/{NAME} failed: {r.stderr.strip()}")
    if not r.stdout.strip():
        return None
    data = valid(json.loads(r.stdout).get("data"))
    if data is None:
        raise SystemExit(f"{NAMESPACE}/{NAME} is missing one of {', '.join(KEYS)}")
    return data


def stored_ca(sm) -> CaData | None:
    try:
        s = sm.get_secret_value(SecretId=SM_SECRET)["SecretString"]
    except ClientError as e:
        if e.response["Error"]["Code"] == "ResourceNotFoundException":
            return None
        raise
    data = valid(json.loads(s))
    if data is None:
        raise SystemExit(f"{SM_SECRET} is missing one of {', '.join(KEYS)}")
    return data


def store(sm, data: CaData, cluster: str) -> None:
    value = json.dumps(data)
    try:
        sm.put_secret_value(SecretId=SM_SECRET, SecretString=value)
    except ClientError as e:
        if e.response["Error"]["Code"] != "ResourceNotFoundException":
            raise
        sm.create_secret(
            Name=SM_SECRET,
            Description=f"Substrate egress MITM CA pool ({cluster}), restored by `just wake` (scripts/egress_ca.py)",
            Tags=[
                {"Key": "Project", "Value": "agent-platform"},
                {"Key": "ManagedBy", "Value": "just"},
            ],
            SecretString=value,
        )
    console.print(f"stored {NAMESPACE}/{NAME} in {SM_SECRET}")


def create_in_cluster(context: str, data: CaData) -> None:
    ns = kubectl(context, "create", "namespace", NAMESPACE, "--dry-run=client", "-o", "yaml")
    if ns.returncode or kubectl(context, "apply", "-f", "-", stdin=ns.stdout).returncode:
        raise SystemExit(f"creating namespace {NAMESPACE} failed")
    # Create, not apply, like ate-setup: never overwrite a pool that appeared in the meantime.
    secret = {
        "apiVersion": "v1",
        "kind": "Secret",
        "type": "kubernetes.io/tls",
        "metadata": {"name": NAME, "namespace": NAMESPACE},
        "data": data,
    }
    r = kubectl(context, "create", "-f", "-", stdin=json.dumps(secret))
    if r.returncode:
        raise SystemExit(f"creating {NAMESPACE}/{NAME} failed: {r.stderr.strip()}")
    console.print(f"restored {NAMESPACE}/{NAME} from {SM_SECRET}")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("command", choices=["backup", "restore"])
    p.add_argument("--profile", default="default")
    p.add_argument("--region", default="us-east-1")
    p.add_argument("--context", default="eks-quark8s-1")
    a = p.parse_args()

    sm = boto3.Session(profile_name=a.profile, region_name=a.region).client("secretsmanager")
    cluster, stored = cluster_ca(a.context), stored_ca(sm)

    if a.command == "backup":
        if backup_action(cluster, stored) is Action.STORE:
            store(sm, cluster, a.context)  # type: ignore[arg-type]
        else:
            console.print(f"[dim]{SM_SECRET} already matches the cluster[/]")
        return 0

    match restore_action(cluster, stored):
        case Action.CREATE:
            create_in_cluster(a.context, stored)  # type: ignore[arg-type]
        case Action.KEEP_CLUSTER:
            console.print(
                f"[yellow]{NAMESPACE}/{NAME} differs from {SM_SECRET}; keeping the cluster's CA. "
                "`scripts/egress_ca.py backup` stores it.[/]"
            )
        case _:
            what = "nothing stored yet" if stored is None else "cluster already has it"
            console.print(f"[dim]egress CA restore: {what}[/]")
    return 0


if __name__ == "__main__":
    sys.exit(main())
