#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = [
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///
"""Stop and start every team's workspaces and the nodes of an EKS cluster from infra/terraform. Needs the aws CLI and terraform.

suspend  Saves every running workspace to S3. `just sleep` runs it before the cluster goes.
park     suspend, then scales all node groups to 0. The control plane, RDS and S3 stay, and keep billing; every site is down.
unpark   Scales the node groups back to their Terraform min_size. Workspaces come back on their first request.
"""

import argparse
import json
import subprocess
import sys
import time
from pathlib import Path

from rich.console import Console
from rich.prompt import Confirm
from slipway_platform import Cluster

console = Console()
TF_DIR = Path(__file__).resolve().parent.parent / "infra/terraform/envs/eks-quark8s-1"


def sh(*cmd: str) -> str:
    r = subprocess.run(cmd, capture_output=True, text=True, check=False)
    if r.returncode:
        raise SystemExit(f"{' '.join(cmd[:4])} failed: {r.stderr.strip()}")
    return r.stdout


def running(c: Cluster) -> list[dict]:
    code, stdout, stderr = c.ate("get", "actors", "-A", "-o", "json")
    if code:
        raise SystemExit(f"listing workspaces failed: {stderr}")
    return [
        x["metadata"]
        for x in json.loads(stdout).get("actors", [])
        if x["status"]["state"] == "ACTOR_STATE_RUNNING"
    ]


def suspend(c: Cluster) -> None:
    for m in running(c):
        start = time.monotonic()
        code, _, stderr = c.ate("suspend", "actor", m["name"], "-a", m["atespace"], "--mode=sync")
        if code:
            raise SystemExit(f"suspending {m['atespace']}/{m['name']} failed: {stderr}")
        console.print(f"suspended {m['atespace']}/{m['name']} in {time.monotonic() - start:.1f}s")
    if still := running(c):
        raise SystemExit(f"{len(still)} workspace(s) still running: a browser tab may have resumed them")


def node_groups(state: dict) -> dict[str, int]:
    """{node group name: min_size} from Terraform's state, not from AWS, where `park` changes it."""
    found: dict[str, int] = {}

    def walk(module: dict) -> None:
        for r in module.get("resources", []):
            if r["type"] == "aws_eks_node_group":
                found[r["values"]["node_group_name"]] = r["values"]["scaling_config"][0]["min_size"]
        for child in module.get("child_modules", []):
            walk(child)

    walk(state["values"]["root_module"])
    if not found:
        raise SystemExit("no node groups in Terraform's state")
    return found


def scale(cluster: str, sizes: dict[str, int]) -> None:
    for name, n in sizes.items():
        sh("aws", "eks", "update-nodegroup-config", "--cluster-name", cluster, "--nodegroup-name", name,
           "--scaling-config", f"minSize={n},desiredSize={n}")  # fmt: skip
        console.print(f"node group {name} -> {n}")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("command", choices=["suspend", "park", "unpark"])
    p.add_argument(
        "--context", default="eks-quark8s-1", help="kubectl context, which is also the cluster's name"
    )
    a = p.parse_args()
    c = Cluster(a.context)
    if a.command in ("suspend", "park"):
        suspend(c)
    if a.command == "suspend":
        return 0
    if a.command == "park" and not Confirm.ask(
        "Scale every node group to 0? Every site is down until `unpark`."
    ):
        return 1
    groups = node_groups(json.loads(sh("terraform", f"-chdir={TF_DIR}", "show", "-json")))
    scale(a.context, dict.fromkeys(groups, 0) if a.command == "park" else groups)
    if a.command == "unpark":
        for name in groups:
            sh(
                "aws",
                "eks",
                "wait",
                "nodegroup-active",
                "--cluster-name",
                a.context,
                "--nodegroup-name",
                name,
            )
        console.print("[green]node groups active[/]; workspaces come back on their first request")
    return 0


if __name__ == "__main__":
    sys.exit(main())
