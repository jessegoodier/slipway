#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "boto3[crt]>=1.44.20",  # crt: needed for `aws login` (login_session) profiles
#     "awscrt>=0.38.0",
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///

"""Install the pinned Agent Substrate release (k8s/substrate/release.json; gVisor only) on an EKS cluster from infra/terraform.

`scripts/slipway_platform.py up` runs this when platform.yaml has substrate.installer: aws, and then registers the teams. On any
other cluster that script installs Substrate itself.

1. Fresh-clones upstream at the pinned commit into a new temp dir (refusing any other HEAD), applies
   k8s/substrate/patches/ate-setup-aws.patch and copies k8s/substrate/overlay/aws
   into manifests/ate-install/aws (see k8s/substrate/README.md).
2. Reads every input from `terraform output` and Secrets Manager at run time; the
   Postgres DSNs reach ate-setup only through its environment.
3. Runs `go run ./cmd/ate-setup --aws deploy ate-system`.
4. Re-applies the gVisor SandboxConfig with s3:// URLs for our assets mirror (same
   sha256 as upstream's gs:// ones), because ate-setup applies the stock gs:// one.
5. Fails unless every Substrate image running in ate-system is the digest release.json pins: ate-setup resolves the
   tag itself, so a tag moved in ECR or ghcr would otherwise install unnoticed.

Prereqs: go, git, kubectl, terraform; with substrate_database = rds, the database already bootstrapped
(scripts/bootstrap_substrate_db.py); with bundled, StorageClass gp3. Re-running is safe (ate-setup is idempotent).
"""

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.request
from pathlib import Path
from urllib.parse import quote

import boto3
import slipway_platform
import substrate_release
from rich.console import Console

console = Console()

ROOT = Path(__file__).resolve().parent.parent
SUBSTRATE = ROOT / "k8s/substrate"
RELEASE = substrate_release.load()
UPSTREAM, COMMIT = substrate_release.UPSTREAM, RELEASE.commit


def run(
    cmd: list[str],
    *,
    cwd: Path | None = None,
    env: dict | None = None,
    stdin: str | None = None,
) -> str:
    console.print(f"[dim]$ {' '.join(cmd)}[/]")
    r = subprocess.run(
        cmd,
        check=False,
        cwd=cwd,
        env=env,
        input=stdin,
        text=True,
        capture_output=stdin is not None,
    )
    if r.returncode:
        raise SystemExit(f"command failed ({r.returncode}): {cmd[0]} {cmd[1] if len(cmd) > 1 else ''}")
    return r.stdout or ""


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--teams", nargs="+", required=True, metavar="TEAM", help="every team id on the cluster")
    p.add_argument("--profile", default=os.environ.get("AWS_PROFILE", "default"))
    p.add_argument("--region", default=os.environ.get("AWS_REGION", "us-east-1"))
    p.add_argument("--context", default="eks-quark8s-1")
    p.add_argument("--tf-dir", default=str(ROOT / "infra/terraform/envs/eks-quark8s-1"))
    p.add_argument(
        "--src",
        help="reuse this existing checkout (already patched) instead of a fresh clone",
    )
    p.add_argument("--rollout-timeout", default="10m")
    a = p.parse_args()
    teams = tuple(slipway_platform.Team(t) for t in a.teams)

    env0 = {
        **os.environ,
        "AWS_PROFILE": a.profile,
        "AWS_REGION": a.region,
        "AWS_DEFAULT_REGION": a.region,
    }
    tfo = {
        k: v["value"]
        for k, v in json.loads(
            subprocess.run(
                ["terraform", f"-chdir={a.tf_dir}", "output", "-json"],
                env=env0,
                text=True,
                capture_output=True,
                check=True,
            ).stdout
        ).items()
    }
    if tfo["substrate_image_tag"] != RELEASE.version:
        raise SystemExit(
            f"terraform output substrate_image_tag is {tfo['substrate_image_tag']}, release.json pins {RELEASE.version}: "
            "terraform apply first"
        )
    sess = boto3.Session(profile_name=a.profile, region_name=a.region)

    def dsn(which: str) -> str:
        sm = sess.client("secretsmanager")
        s = json.loads(sm.get_secret_value(SecretId=tfo["rds_login_secret_arns"][which])["SecretString"])
        return (
            f"postgres://{quote(s['username'], safe='')}:{quote(s['password'], safe='')}"
            f"@{tfo['rds_endpoint']}:{tfo['rds_port']}/{tfo['rds_db_name']}?sslmode=verify-full&sslrootcert=/run/postgres-server-ca/server-ca.pem"
        )

    work = Path(a.src) if a.src else Path(tempfile.mkdtemp(prefix="substrate-install-")) / "src"
    if not a.src:
        run(["git", "clone", "-q", UPSTREAM, str(work)])
        run(["git", "checkout", "-q", COMMIT], cwd=work)
    substrate_release.check_checkout(work, RELEASE)
    if not a.src:
        run(["git", "apply", str(SUBSTRATE / "patches/ate-setup-aws.patch")], cwd=work)
    dst = work / "manifests/ate-install/aws"
    run(["rm", "-rf", str(dst)])
    run(["cp", "-R", str(SUBSTRATE / "overlay/aws"), str(dst)])
    for f in dst.rglob("*.yaml"):
        f.write_text(f.read_text().replace("SUBSTRATE_AWS_REGION", a.region))

    # Throwaway Docker credentials for the ECR mirror. Without it the images come from ghcr.io, which needs none.
    docker_config = tempfile.TemporaryDirectory(prefix="substrate-docker-")
    dcfg = Path(docker_config.name)
    if tfo["enable_ecr"]:
        tok = sess.client("ecr").get_authorization_token()["authorizationData"][0]["authorizationToken"]
        (dcfg / "config.json").write_text(json.dumps({"auths": {tfo["ecr_registry"]: {"auth": tok}}}))
    env = {**env0, "DOCKER_CONFIG": str(dcfg)}
    postgres_args = []
    if tfo["substrate_database"] == "bundled":
        # No explicit DSN makes ate-setup deploy its bundled certificate-authenticated database.
        for key in list(env):
            if key.startswith("ATE_API_POSTGRES_"):
                del env[key]
        postgres = work / "manifests/ate-install/postgres/postgres.yaml"
        text = postgres.read_text()
        if text.count("storage: 500Gi") != 1:
            raise SystemExit("The bundled PostgreSQL PVC size changed upstream")
        postgres.write_text(text.replace("storage: 500Gi", "storage: 20Gi"))
        postgres_args = ["--ateapi-postgres-storage-class", "gp3"]
    else:
        ca = dcfg / "rds-ca.pem"
        ca.write_bytes(urllib.request.urlopen(tfo["rds_ca_bundle_url"], timeout=30).read())
        env["ATE_API_POSTGRES_OWNER_CONNECTION_STRING"] = dsn("owner")
        env["ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING"] = dsn("readwrite")
        postgres_args = ["--ateapi-postgres-server-ca-file", str(ca)]
    # Nothing GKE-shaped may leak in from the shell.
    for k in (
        "PROJECT_ID",
        "CLUSTER_LOCATION",
        "CLUSTER_NAME",
        "SNAPSHOT_TRANSFER_GSA_NAME",
        "ATE_INSTALL_KIND",
        "KO_DOCKER_REPO",
    ):
        env.pop(k, None)

    run(
        [
            "go",
            "run",
            "./cmd/ate-setup",
            "--context",
            a.context,
            "--aws",
            "--no-dev-env",
            "--image-repo",
            tfo["substrate_image_repo"],
            "--image-tag",
            tfo["substrate_image_tag"],
            "--snapshot-location",
            tfo["substrate_snapshot_location"],
            "--storage-bucket-name",
            tfo["substrate_snapshot_bucket"],
            "--ateapi-expected-jwt-issuer",
            tfo["cluster_oidc_issuer_url"],
            *postgres_args,
            "--ingress-allowed-spiffe-ids",
            slipway_platform.ingress_spiffe_ids(teams),
            "--credential-provider",
            slipway_platform.credential_providers(teams),
            "--rollout-timeout",
            a.rollout_timeout,
            "deploy",
            "ate-system",
            "--sandbox-classes=gvisor",
        ],
        cwd=work,
        env=env,
    )
    docker_config.cleanup()

    # Point the gVisor SandboxConfig at our S3 mirror; digests are unchanged.
    stock = (work / "manifests/ate-install/sandboxconfig-gvisor.yaml").read_text()
    mirrored, n = re.subn(
        r"gs://gvisor/releases/release/",
        f"s3://{tfo['substrate_assets_bucket']}/gvisor/release/",
        stock,
    )
    assert n == 4, f"expected 4 gVisor URLs, found {n}"
    run(["kubectl", "--context", a.context, "apply", "-f", "-"], stdin=mirrored)
    if problems := substrate_release.running_image_problems(a.context, RELEASE):
        raise SystemExit("Substrate images that are not the pinned digests:\n  " + "\n  ".join(problems))
    console.print(
        f"[green]Substrate {RELEASE.version} installed with the pinned digests; "
        "SandboxConfig gvisor-default now uses the S3 mirror.[/]"
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
