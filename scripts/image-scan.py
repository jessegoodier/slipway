#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "pyyaml>=6.0.4",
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
import datetime
import json
import os
import re
import subprocess
import sys
import tempfile
from collections import defaultdict
from pathlib import Path

import yaml
from rich.console import Console
from rich.table import Table

ROOT = Path(__file__).resolve().parent.parent
CONTAINERFILE = ROOT / "images/base/Containerfile"
TRIVY = "aquasec/trivy:0.76.2@sha256:8f6bb947dbc528902e11f2f5be52f7b519f6a39d5d148f41166f2040499768fb"
IGNOREFILE = ROOT / "images/trivyignore.yaml"  # accepted findings, each with the reason
IGNORE_ALLOWED_KEYS = frozenset({"id", "paths", "purls", "expired_at", "statement"})
SEVERITIES = ["CRITICAL", "HIGH", "MEDIUM", "LOW", "UNKNOWN"]
REPORTED = ["CRITICAL", "HIGH"]  # severities --report lists one by one
REPORT_LIMIT = 60_000  # GitHub issue bodies stop at 65,536 characters
console = Console()


def default_images() -> list[str]:
    m = re.search(r"^ARG IMAGE_VERSION=(\S+)$", CONTAINERFILE.read_text(), re.MULTILINE)
    if not m:
        sys.exit(f"ARG IMAGE_VERSION not found in {CONTAINERFILE}")
    return [f"workspace/{t}:{m[1]}" for t in ("base", "sre")]


def validate_ignorefile(path: Path) -> list[dict]:
    """Validate images/trivyignore.yaml against Trivy's schema and our scoping policy.

    Every entry must name why it is accepted (`statement`) and scope itself to specific `paths` or `purls` so a
    blanket CVE ignore cannot slip in. Fails closed on unknown keys (such as `expires_at` or `path` typos).
    """
    if not path.is_file():
        raise ValueError(f"ignore file not found: {path}")
    data = yaml.safe_load(path.read_text())
    if not isinstance(data, dict) or set(data) != {"vulnerabilities"}:
        raise ValueError(f"{path}: expected top-level mapping with only 'vulnerabilities'")
    entries = data["vulnerabilities"]
    if not isinstance(entries, list):
        raise TypeError(f"{path}: 'vulnerabilities' must be a list")
    for idx, entry in enumerate(entries):
        where = f"{path} vulnerabilities[{idx}]"
        if not isinstance(entry, dict):
            raise TypeError(f"{where}: expected a mapping")
        unknown = set(entry) - IGNORE_ALLOWED_KEYS
        if unknown:
            raise ValueError(f"{where}: unknown key(s): {', '.join(sorted(unknown))}")
        cve_id = entry.get("id")
        if not isinstance(cve_id, str) or not re.fullmatch(r"(CVE|GHSA)-\S+", cve_id):
            raise ValueError(f"{where}: invalid id {cve_id!r}")
        statement = entry.get("statement")
        if not isinstance(statement, str) or not statement.strip():
            raise ValueError(f"{where} ({cve_id}): non-empty 'statement' is required")
        paths = entry.get("paths")
        purls = entry.get("purls")
        if not paths and not purls:
            raise ValueError(f"{where} ({cve_id}): must scope via 'paths' or 'purls' (no global ignores)")
        if paths is not None and (
            not isinstance(paths, list)
            or not paths
            or not all(isinstance(p, str) and p and not p.startswith("/") for p in paths)
        ):
            raise ValueError(
                f"{where} ({cve_id}): 'paths' must be a non-empty list of relative image paths (no leading '/')"
            )
        if purls is not None and (
            not isinstance(purls, list)
            or not purls
            or not all(isinstance(p, str) and p.startswith("pkg:") for p in purls)
        ):
            raise ValueError(f"{where} ({cve_id}): 'purls' must be a non-empty list of 'pkg:...' strings")
        if "expired_at" in entry:
            exp = entry["expired_at"]
            if isinstance(exp, datetime.datetime):
                raise ValueError(
                    f"{where} ({cve_id}): 'expired_at' must be a YYYY-MM-DD date, not a timestamp"
                )
            if isinstance(exp, str):
                try:
                    datetime.date.fromisoformat(exp)
                except ValueError as err:
                    raise ValueError(f"{where} ({cve_id}): invalid 'expired_at' date {exp!r}") from err
            elif not isinstance(exp, datetime.date):
                raise ValueError(f"{where} ({cve_id}): 'expired_at' must be a YYYY-MM-DD date")
    return entries


def trivy_json(image: str, registry: str | None) -> dict:
    if not IGNOREFILE.is_file():
        sys.exit(f"ignore file not found: {IGNOREFILE}")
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
        "--show-suppressed",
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


def suppressed_ids(report: dict) -> set[str]:
    """Unique CVE IDs suppressed by trivyignore.yaml (requires --show-suppressed)."""
    ids: set[str] = set()
    for result in report.get("Results") or []:
        # Trivy 0.76 emits ExperimentalModifiedFindings; check ModifiedFindings too in case it graduates.
        modified = result.get("ModifiedFindings") or result.get("ExperimentalModifiedFindings") or []
        for m in modified:
            cve_id = (m.get("Finding") or {}).get("VulnerabilityID")
            if m.get("Type") == "vulnerability" and m.get("Status") == "ignored" and cve_id:
                ids.add(cve_id)
    return ids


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


def selftest() -> None:
    entries = validate_ignorefile(IGNOREFILE)
    assert entries, f"{IGNOREFILE} should have entries"

    def expect_invalid(content: str, label: str) -> None:
        with tempfile.TemporaryDirectory() as d:
            f = Path(d) / "trivyignore.yaml"
            f.write_text(content)
            try:
                validate_ignorefile(f)
            except ValueError, TypeError:
                return
            raise AssertionError(f"expected ValueError for {label}")

    expect_invalid("vulnerabilities:\n  - id: CVE-2026-1\n    statement: ok\n", "missing paths/purls")
    expect_invalid("vulnerabilities:\n  - id: CVE-2026-1\n    paths: [a]\n", "missing statement")
    expect_invalid(
        "vulnerabilities:\n  - id: CVE-2026-1\n    paths: [/abs/path]\n    statement: ok\n",
        "leading slash in path",
    )
    expect_invalid(
        "vulnerabilities:\n  - id: CVE-2026-1\n    paths: [a]\n    expires_at: 2027-01-31\n    statement: ok\n",
        "unknown key typo",
    )
    expect_invalid(
        "vulnerabilities:\n  - id: CVE-2026-1\n    paths: [a]\n    expired_at: not-a-date\n    statement: ok\n",
        "invalid date",
    )
    expect_invalid(
        "vulnerabilities:\n  - id: CVE-2026-1\n    purls: [setuptools@1.0]\n    statement: ok\n",
        "invalid purl",
    )

    sample = {
        "Results": [
            {
                "Target": "Node.js",
                "Vulnerabilities": [
                    {
                        "VulnerabilityID": "CVE-2026-9999",
                        "Severity": "HIGH",
                        "PkgName": "foo",
                        "InstalledVersion": "1.0.0",
                        "FixedVersion": "1.0.1",
                    }
                ],
                "ExperimentalModifiedFindings": [
                    {
                        "Type": "vulnerability",
                        "Status": "ignored",
                        "Finding": {"VulnerabilityID": "CVE-2026-140118"},
                    }
                ],
            }
        ]
    }
    assert suppressed_ids(sample) == {"CVE-2026-140118"}
    assert count(sample)["HIGH"] == (1, 1)
    assert len(fixable_findings(sample, "HIGH")) == 1
    print("selftest passed")


def main() -> None:
    if sys.argv[1:] == ["selftest"]:
        selftest()
        return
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
    try:
        ignore_entries = validate_ignorefile(IGNOREFILE)
    except (ValueError, TypeError) as err:
        sys.exit(str(err))

    table = Table(title="CVEs by image (unique IDs)")
    for col in ["Image", *[s.title() for s in SEVERITIES], "Total"]:
        table.add_column(col)
    md = [
        "### Trivy CVE scan",
        "",
        f"Unique CVE IDs per image; fixable = a fixed version exists. Scanner: `{TRIVY.split('@')[0]}`.",
        "",
        "| Image | " + " | ".join(s.title() for s in SEVERITIES) + " | Total |",
        "|---" * (len(SEVERITIES) + 2) + "|",
    ]
    report = []
    critical, os_critical, high, suppressed = set(), set(), set(), set()
    critical_paths: set[str] = set()
    for image in images:
        console.print(f"scanning [bold]{image}[/] ...")
        scan = trivy_json(image, args.registry)
        suppressed.update(suppressed_ids(scan))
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

    md += [
        "",
        f"Accepted in `images/trivyignore.yaml`: {len(suppressed)} unique CVE(s) suppressed.",
    ]
    stale = sorted({e["id"] for e in ignore_entries} - suppressed)
    if stale:
        md.append(
            f"Entries in `images/trivyignore.yaml` not seen in this scan (candidates for cleanup): {', '.join(stale)}."
        )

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
