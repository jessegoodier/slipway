#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = []
# ///
"""Push your own builds of slipway's images to your own registry, and print the Helm values that use them.

workspaces  workspace/base and workspace/sre, as scripts/image-build-test.py built and tested them.
services    Builds workspace-gateway, github-credential-provider and bedrock-finops-proxy from this checkout, for --platform.

A tag that exists is never pushed again. Log in to the registry first; for Amazon ECR, `just ecr-login`. Substrate pulls
workspace images without a login (on EKS, with one for ECR), so any other registry must serve those publicly.

Examples:
  scripts/image-push.py services registry.example.com/slipway
  scripts/image-push.py workspaces 111122223333.dkr.ecr.us-east-1.amazonaws.com
"""

import argparse
import hashlib
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
SERVICES = ("workspace-gateway", "github-credential-provider", "bedrock-finops-proxy")


def run(*cmd: str) -> None:
    if code := subprocess.run(cmd, check=False).returncode:
        sys.exit(f"{' '.join(cmd[:4])} failed ({code})")


def digest(image: str) -> str | None:
    """The tag's digest; None only when the registry says that there is no such tag."""
    r = subprocess.run(
        ["docker", "buildx", "imagetools", "inspect", image, "--format", "{{.Manifest.Digest}}"],
        capture_output=True, text=True, check=False,
    )  # fmt: skip
    if r.returncode == 0:
        return r.stdout.strip()
    if re.search(r"not found|manifest unknown|no such manifest", r.stderr, re.IGNORECASE):
        return None
    sys.exit(f"{image}: {r.stderr.strip()}")


def name_in(registry: str, kind: str, name: str) -> str:
    """ECR has one repository per image, which Terraform creates as workspace/<name> and platform/<name>."""
    if ".dkr.ecr." in registry:
        return f"{registry}/{'workspace' if kind == 'workspaces' else 'platform'}/{name}"
    return f"{registry}/{'workspace-' if kind == 'workspaces' else ''}{name}"


def source_tag(service: str) -> str:
    """Changes with the service's sources and with the code the services share."""
    h = hashlib.sha256()
    for d in (ROOT / "services" / service, ROOT / "services/shared"):
        for f in sorted(p for p in d.rglob("*") if p.is_file() and not p.name.endswith("_test.go")):
            h.update(f.relative_to(ROOT).as_posix().encode() + b"\0" + f.read_bytes())
    return f"src-{h.hexdigest()[:12]}"


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("kind", choices=["workspaces", "services"])
    p.add_argument("registry", help="host, with a path if the registry has one")
    p.add_argument("--platform", default="linux/amd64", help="for services (default: %(default)s)")
    a = p.parse_args()
    lines = []
    if a.kind == "workspaces":
        version = re.search(
            r"^ARG IMAGE_VERSION=(\S+)$", (ROOT / "images/base/Containerfile").read_text(), re.MULTILINE
        )[1]
        lines = ["workspaces:", f"  version: {version}", "  images:"]
        for name in ("base", "sre"):
            remote = f"{name_in(a.registry, a.kind, name)}:{version}"
            if digest(remote):
                print(
                    f"{remote} exists; not pushed. Raise IMAGE_VERSION to ship another build.",
                    file=sys.stderr,
                )
            else:
                run("docker", "tag", f"workspace/{name}:{version}", remote)
                run("docker", "push", remote)
            lines += [
                f"    {name}:",
                f"      repository: {remote.rsplit(':', 1)[0]}",
                f"      digest: {digest(remote)}",
            ]
    else:
        lines = ["images: # bedrock-finops-proxy's belongs in charts/slipway-bedrock's values"]
        for name in SERVICES:
            remote = f"{name_in(a.registry, a.kind, name)}:{source_tag(name)}"
            if not digest(remote):
                run("docker", "buildx", "build", "--platform", a.platform, "--push", "-t", remote,
                    "-f", str(ROOT / f"services/{name}/Containerfile"), str(ROOT / "services"))  # fmt: skip
            lines.append(f"  {name}: {{ repository: {remote.rsplit(':', 1)[0]}, digest: {digest(remote)} }}")
    print("\n".join(lines))
    return 0


if __name__ == "__main__":
    sys.exit(main())
