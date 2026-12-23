#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "rich>=15.0.0",
# ]
# ///

"""Scan the built workspace images with trivy and report unique CVEs per image by severity, with how many are fixable.

Defaults to workspace/base:<IMAGE_VERSION> and workspace/sre:<IMAGE_VERSION> from the local Docker daemon (build them
with scripts/image-build-test.py). With --registry, trivy reads them straight from the registry instead (no local image
or pull, so CI can prune Docker first: Trivy's daemon mode exports a second full copy of each multi-GB image to disk).
Registry credentials come from TRIVY_USERNAME/TRIVY_PASSWORD when set (GHCR in CI), otherwise from `aws ecr`.
Findings accepted in images/trivyignore.yaml are left out.
The scanner prints a table and also appends it to $GITHUB_STEP_SUMMARY in CI. Findings do not fail the run.

--report writes the fixable CRITICAL and HIGH findings as markdown (update-workspace-images posts it as an issue). In
CI it also sets the step outputs `critical` (unique fixable CRITICAL CVEs) and `os-critical` (those in OS packages,
which a rebuild fixes on its own: the Containerfile upgrades Ubuntu's packages).

--critical-paths writes the image path of each fixable CRITICAL finding outside the OS packages, one per line, for
scripts/image-bump-tools.py --urgent: only the pins that install those paths skip the release cooldown.

Examples:
  ./scripts/image-scan.py
  ./scripts/image-scan.py alpine:3.10
  ./scripts/image-scan.py --registry "$(terraform -chdir=infra/terraform/envs/eks-quark8s-1 output -raw ecr_registry)"
  TRIVY_USERNAME=me TRIVY_PASSWORD="$(gh auth token)" ./scripts/image-scan.py \
    --registry ghcr.io/<owner>/quark8s --report vulns.md workspace-sre:0.4.0
"""

import argparse
import json
import os
import re
import subprocess
import sys
from collections import defaultdict
from pathlib import Path

from rich.console import Console
from rich.table import Table

ROOT = Path(__file__).resolve().parent.parent
CONTAINERFILE = ROOT / "images/base/Containerfile"
TRIVY = "aquasec/trivy:0.76.2@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb"
IGNOREFILE = ROOT / "images/trivyignore.yaml"  # accepted findings, each with the reason
SEVERITIES = ["CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN"]
REPORTED = ["CRITICAL", "HIGH"]  # severities --report lists one by one
REPORT_LIMIT = 60_000  # GitHub issue bodies stop at 65,536 characters
console = Console()


def default_images() -> list[str]:
    m = re.search(r"^ARG IMAGE_VERSION=(\S+)$", CONTAINERFILE.read_text(), re.MULTILINE)
    if not m:
        sys.exit(f"ARG IMAGE_VERSION not found in {CONTAINERFILE}")
    return [f"workspace/{t}:{m[1]}" for t in ("base", "sre")]


def trivy_json(image: str, registry: str | None) -> dict:
    cache = Path.home() / ".cache/trivy"  # shared across images so the vuln DB downloads once
    cache.mkdir(parents=True, exist_ok=True)
    docker = ["docker", "run", "--rm", "-v", f"{cache}:/root/.cache/trivy"]
    docker += ["-v", f"{IGNOREFILE}:/trivyignore.yaml:ro"]
    trivy = [
        TRIVY,
        "image",
        "--quiet",
        "--scanners",
        "vuln",
        "--format",
        "json",
        "--ignorefile",
        "/trivyignore.yaml",
        "--timeout",
        "30m",
    ]
    env = os.environ.copy()
    if registry:
        # The token goes in by env name (-e NAME), so it never shows in argv or `ps`.
        if not env.get("TRIVY_PASSWORD"):
            env |= {"TRIVY_USERNAME": "AWS", "TRIVY_PASSWORD": ecr_password()}
        docker += ["-e", "TRIVY_USERNAME", "-e", "TRIVY_PASSWORD"]
        trivy += ["--image-src", "remote", f"{registry}/{image}"]
    else:
        docker += ["-v", "/var/run/docker.sock:/var/run/docker.sock"]
        trivy += [image]
    r = subprocess.run([*docker, *trivy], check=False, capture_output=True, text=True, env=env)
    if r.returncode != 0:
        sys.exit(f"trivy failed on {image}: {r.stderr.strip()}")
    return json.loads(r.stdout)


def ecr_password() -> str:
    r = subprocess.run(
        ["aws", "ecr", "get-login-password"],
        check=False,
        capture_output=True,
        text=True,
    )
    if r.returncode != 0:
        sys.exit(f"aws ecr get-login-password failed: {r.stderr.strip()}")
    return r.stdout.strip()


def count(report: dict) -> dict[str, tuple[int, int]]:
    """Severity -> (unique CVEs, unique CVEs with a fixed version). A CVE in several packages counts once."""
    found, fixable = defaultdict(set), defaultdict(set)
    for result in report.get("Results") or []:
        for v in result.get("Vulnerabilities") or []:
            sev = v.get("Severity", "UNKNOWN")
            found[sev].add(v["VulnerabilityID"])
            if v.get("FixedVersion"):
                fixable[sev].add(v["VulnerabilityID"])
    return {s: (len(found[s]), len(fixable[s])) for s in SEVERITIES}


def fixable_findings(report: dict, severity: str) -> list[dict]:
    """One row per (target, package, installed, fixed version) with a fix, listing its CVE IDs."""
    rows: dict[tuple, dict] = {}
    for result in report.get("Results") or []:
        for v in result.get("Vulnerabilities") or []:
            if v.get("Severity") != severity or not v.get("FixedVersion"):
                continue
            # Language packages are grouped under "Node.js", "Python", ...; PkgPath says which install they are in.
            where = v.get("PkgPath") or result["Target"]
            key = (where, result.get("Class", ""), v["PkgName"], v["InstalledVersion"], v["FixedVersion"])
            rows.setdefault(key, {"cves": set()})["cves"].add(v["VulnerabilityID"])
    return [
        {"target": t, "class": c, "pkg": p, "installed": i, "fixed": f, "cves": sorted(r["cves"])}
        for (t, c, p, i, f), r in sorted(rows.items())
    ]


def report_md(image: str, report: dict) -> list[str]:
    md = [f"## `{image}`", ""]
    for severity in REPORTED:
        rows = fixable_findings(report, severity)
        md.append(f"### {severity.title()}: {len({c for r in rows for c in r['cves']})} fixable")
        if not rows:
            md += ["", "None.", ""]
            continue
        md += ["", "| Where | Package | Installed | Fixed in | CVEs |", "|---|---|---|---|---|"]
        for r in rows:
            md.append(
                f"| `{r['target']}` | {r['pkg']} | {r['installed']} | {r['fixed']} | "
                + ", ".join(f"[{c}](https://avd.aquasec.com/nvd/{c.lower()})" for c in r["cves"])
                + " |"
            )
        md.append("")
    return md


def cell(n: int, fix: int) -> str:
    return f"{n} ({fix} fixable)" if n else "0"


def main() -> None:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument(
        "images",
        nargs="*",
        help="images to scan (default: both workspace images at IMAGE_VERSION)",
    )
    p.add_argument(
        "--registry",
        help="scan <registry>/<image> remotely (ECR, GHCR) instead of the local Docker daemon",
    )
    p.add_argument(
        "--report",
        type=Path,
        help="write the fixable CRITICAL and HIGH findings to this markdown file",
    )
    p.add_argument(
        "--critical-paths",
        type=Path,
        help="write the paths of fixable CRITICAL findings outside OS packages to this file (one per line)",
    )
    args = p.parse_args()
    images = args.images or default_images()

    table = Table(title="CVEs by image (unique IDs)")
    for col in ["Image", *[s.title() for s in SEVERITIES], "Total"]:
        table.add_column(col)
    md = [
        "### Trivy CVE scan",
        "",
        f"Unique CVE IDs per image; fixable = a fixed version exists. Scanner: `{TRIVY.split('@')[0]}`.",
        "",
        "Findings accepted in `images/trivyignore.yaml` are left out.",
        "",
        "| Image | " + " | ".join(s.title() for s in SEVERITIES) + " | Total |",
        "|---" * (len(SEVERITIES) + 2) + "|",
    ]
    report = []
    critical, os_critical, high = set(), set(), set()
    critical_paths: set[str] = set()
    for image in images:
        console.print(f"scanning [bold]{image}[/] ...")
        scan = trivy_json(image, args.registry)
        for r in fixable_findings(scan, "CRITICAL"):
            critical.update(r["cves"])
            if r["class"] == "os-pkgs":
                os_critical.update(r["cves"])
            else:
                critical_paths.add(r["target"])
        for r in fixable_findings(scan, "HIGH"):
            high.update(r["cves"])
        report += report_md(image, scan)
        counts = count(scan)
        cells = [cell(*counts[s]) for s in SEVERITIES]
        total = cell(sum(n for n, _ in counts.values()), sum(f for _, f in counts.values()))
        table.add_row(image, *cells, total)
        md.append(f"| `{image}` | " + " | ".join(cells) + f" | {total} |")

    console.print(table)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a") as f:
            f.write("\n".join(md) + "\n")
    if args.report:
        text = "\n".join([*md, "", *report])  # counts table, then the findings
        if len(text) > REPORT_LIMIT:
            text = text[:REPORT_LIMIT].rsplit("\n", 1)[0] + "\n\n_Truncated; the run's log has the rest._\n"
        args.report.write_text(text)
        console.print(f"wrote {args.report}")
    if args.critical_paths:
        args.critical_paths.write_text("".join(f"{p}\n" for p in sorted(critical_paths)))
    console.print(f"fixable CRITICAL CVEs: {len(critical)} ({len(os_critical)} in OS packages)")
    if output := os.environ.get("GITHUB_OUTPUT"):
        with open(output, "a") as f:
            f.write(
                f"critical={len(critical)}\nos-critical={len(os_critical)}\ncritical-or-high={len(critical | high)}\n"
            )


if __name__ == "__main__":
    main()
