#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = []
# ///
"""Make sure a change that ships raises the version that releases it.

publish.yml publishes a service's image only under a new appVersion, and a chart only under a new version (it never
overwrites one). A PR that changes either without raising the version merges code that no published image or chart
contains, so main and what clusters run drift apart.

  check [--base REF]   fail unless every chart that the diff from REF (default origin/main) ships raised its versions
  bump [--base REF]    raise them: the patch of version, and of appVersion where a service changed
  selftest

CI runs `check` on every pull request. A red check: run `bump`, commit, push. Renovate PRs raise the versions themselves
(bumpVersions in renovate.json); keep its file lists in step with SERVICE_CHART.
"""

import argparse
import fnmatch
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

# Which chart releases each service's image (publish.yml tags it with that chart's appVersion).
SERVICE_CHART = {
    "workspace-gateway": "slipway",
    "github-credential-provider": "slipway",
    "bedrock-finops-proxy": "slipway-bedrock",
}
CHARTS = sorted(set(SERVICE_CHART.values()))

# Files under services/ that are not in any image: tests, docs, and tools that only run on a laptop. A change to only
# these releases nothing. Everything else under a service (or services/shared, which every image copies) ships.
NOT_SHIPPED = (
    "*_test.go",
    "*/testdata/*",
    "*.md",
    "services/shared/db/dbtest/*",  # a helper for the tests
    "services/workspace-gateway/cmd/*",  # kind-open: runs on the laptop, not in the image
)


def ships(path: str) -> bool:
    return not any(fnmatch.fnmatch(path, p) for p in NOT_SHIPPED)


def required(changed: list[str]) -> dict[str, set[str]]:
    """chart -> the fields it must raise: "version" for any change to the chart or its images, "appVersion" too when
    one of its images changed."""
    need: dict[str, set[str]] = {}
    for path in changed:
        parts = path.split("/")
        if parts[0] == "charts" and len(parts) > 2 and parts[1] in CHARTS:
            need.setdefault(parts[1], set()).add("version")
        if parts[0] != "services" or len(parts) < 3 or not ships(path):
            continue
        services = (
            list(SERVICE_CHART) if parts[1] == "shared" else [parts[1]] if parts[1] in SERVICE_CHART else []
        )
        for s in services:
            need.setdefault(SERVICE_CHART[s], set()).update({"version", "appVersion"})
    return need


def field(chart_yaml: str, name: str) -> tuple[int, ...] | None:
    m = re.search(rf'^{name}: "?(\d+)\.(\d+)\.(\d+)"?', chart_yaml, re.MULTILINE)
    return tuple(int(x) for x in m.groups()) if m else None


def missing(need: dict[str, set[str]], old: dict[str, str], new: dict[str, str]) -> list[str]:
    """What is not raised, as "<chart> <field> <old>": the new value must be greater than the base's."""
    out = []
    for chart, fields in sorted(need.items()):
        for f in sorted(fields):
            before, after = field(old.get(chart, ""), f), field(new[chart], f)
            if before is not None and (after is None or after <= before):
                out.append(f"{chart} {f} {'.'.join(map(str, before))}")
    return out


def raise_patch(chart_yaml: str, f: str) -> str:
    def up(m: re.Match) -> str:
        return f"{m[1]}{int(m[2]) + 1}{m[3]}"

    out, n = re.subn(rf'^({f}: "?\d+\.\d+\.)(\d+)("?)', up, chart_yaml, count=1, flags=re.MULTILINE)
    return out if n == 1 else sys.exit(f"Chart.yaml: no {f}")


def git(*args: str) -> str:
    return subprocess.run(["git", *args], cwd=ROOT, capture_output=True, text=True, check=True).stdout


def at_base(base: str, chart: str) -> str:
    r = subprocess.run(
        ["git", "show", f"{base}:charts/{chart}/Chart.yaml"],
        cwd=ROOT,
        capture_output=True,
        text=True,
        check=False,
    )
    return r.stdout if r.returncode == 0 else ""  # a new chart has nothing to raise


def selftest() -> None:
    assert required(["services/workspace-gateway/main.go"]) == {"slipway": {"version", "appVersion"}}
    assert required(["services/bedrock-finops-proxy/go.sum"]) == {
        "slipway-bedrock": {"version", "appVersion"}
    }
    assert required(["services/shared/db/db.go"]) == {
        "slipway": {"version", "appVersion"},
        "slipway-bedrock": {"version", "appVersion"},
    }
    assert required(["charts/slipway/values.yaml"]) == {"slipway": {"version"}}
    for quiet in (
        "services/workspace-gateway/waking_test.go",
        "services/workspace-gateway/cmd/kind-open/main.go",
        "services/shared/db/dbtest/dbtest.go",
        "services/bedrock-finops-proxy/testdata/x.json",
        "services/README.md",
        "docs/install.md",
        "charts/README.md",
    ):
        assert required([quiet]) == {}, quiet
    old = {
        "slipway": "version: 0.1.3\nappVersion: 0.1.0\n",
        "slipway-bedrock": 'version: 0.1.0\nappVersion: "0.1.0"\n',
    }
    need = {"slipway": {"version", "appVersion"}, "slipway-bedrock": {"version"}}
    assert missing(need, old, old) == [
        "slipway appVersion 0.1.0",
        "slipway version 0.1.3",
        "slipway-bedrock version 0.1.0",
    ]
    new = {c: raise_patch(raise_patch(y, "version"), "appVersion") for c, y in old.items()}
    assert new["slipway-bedrock"] == 'version: 0.1.1\nappVersion: "0.1.1"\n', new
    assert missing(need, old, new) == []
    assert missing(need, {}, old) == []  # a new chart
    assert missing(
        {"slipway": {"version"}}, old, {**old, "slipway": "version: 0.1.2\nappVersion: 0.1.0\n"}
    ) == ["slipway version 0.1.3"]  # lowered is not raised
    print("selftest passed")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("command", choices=["check", "bump", "selftest"])
    p.add_argument(
        "--base", default="origin/main", help="what the change is compared with (default: %(default)s)"
    )
    a = p.parse_args()
    if a.command == "selftest":
        selftest()
        return 0
    merge_base = git("merge-base", a.base, "HEAD").strip()
    # Committed changes, plus the working tree's for `bump` before a commit.
    changed = git("diff", "--name-only", merge_base, *([] if a.command == "bump" else ["HEAD"])).split()
    need = required(changed)
    old = {c: at_base(merge_base, c) for c in CHARTS}
    new = {c: (ROOT / "charts" / c / "Chart.yaml").read_text() for c in CHARTS}
    todo = missing(need, old, new)
    if a.command == "check":
        if not todo:
            print("versions raised for: " + (", ".join(sorted(need)) or "nothing that ships changed"))
            return 0
        for t in todo:
            print(f"::error::{t} is not raised, so publish.yml would not release this change")
        print("Run: scripts/chart-version.py bump, then commit Chart.yaml.")
        return 1
    for t in todo:
        chart, f, _ = t.split()
        path = ROOT / "charts" / chart / "Chart.yaml"
        path.write_text(raise_patch(path.read_text(), f))
        print(f"raised {chart} {f}")
    if not todo:
        print("nothing to raise")
    return 0


if __name__ == "__main__":
    sys.exit(main())
