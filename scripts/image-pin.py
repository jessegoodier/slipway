#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.12"
# dependencies = []
# ///
"""Pin the published workspace images in charts/slipway/values.yaml: IMAGE_VERSION of images/base/Containerfile, by digest.

update-workspace-images runs it once ci-workspace-image-build has published the images. It raises the chart's patch version
too, so that the new pins are a new chart. `check` changes nothing and fails if the chart pins another version.
Needs docker (buildx), to ask the registry for the digests. Then roll out: upgrade each team's release, `just team-migrate`.
"""

import argparse
import re
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CONTAINERFILE = ROOT / "images/base/Containerfile"
CHART = ROOT / "charts/slipway"
IMAGES = ("base", "sre")


def image_version() -> str:
    m = re.search(r"^ARG IMAGE_VERSION=(\d+\.\d+\.\d+)$", CONTAINERFILE.read_text(), re.MULTILINE)
    return m[1] if m else sys.exit(f"ARG IMAGE_VERSION not found in {CONTAINERFILE}")


def digest(image: str) -> str:
    r = subprocess.run(
        ["docker", "buildx", "imagetools", "inspect", image, "--format", "{{.Manifest.Digest}}"],
        capture_output=True, text=True, check=False,
    )  # fmt: skip
    if r.returncode or not re.fullmatch(r"sha256:[0-9a-f]{64}", r.stdout.strip()):
        sys.exit(f"{image}: {r.stderr.strip() or r.stdout.strip()}")
    return r.stdout.strip()


def repository(values: str, name: str) -> str:
    m = re.search(
        rf"^    {name}:\n      repository: (\S+)\n      digest: sha256:[0-9a-f]{{64}}$", values, re.MULTILINE
    )
    return m[1] if m else sys.exit(f"values.yaml: workspaces.images.{name} has no repository and digest")


def pin(values: str, version: str, digests: dict[str, str]) -> str:
    values, n = re.subn(r"^  version: \S+$", f"  version: {version}", values, flags=re.MULTILINE)
    if n != 1:
        sys.exit("values.yaml: expected one workspaces.version")
    for name, d in digests.items():
        line = rf"^(    {name}:\n      repository: \S+\n      digest: )sha256:[0-9a-f]{{64}}$"
        values, n = re.subn(line, rf"\g<1>{d}", values, flags=re.MULTILINE)
        if n != 1:
            sys.exit(f"values.yaml: expected one workspaces.images.{name}")
    return values


def raise_patch(chart: str) -> str:
    def up(m: re.Match) -> str:
        return f"version: {m[1]}.{int(m[2]) + 1}"

    chart, n = re.subn(r"^version: (\d+\.\d+)\.(\d+)$", up, chart, flags=re.MULTILINE)
    return chart if n == 1 else sys.exit("Chart.yaml: expected one version")


def selftest() -> None:
    values = (CHART / "values.yaml").read_text()
    new = {"base": "sha256:" + "a" * 64, "sre": "sha256:" + "b" * 64}
    out = pin(values, "9.8.7", new)
    changed = [line for old, line in zip(values.splitlines(), out.splitlines(), strict=True) if old != line]
    assert changed == ["  version: 9.8.7", f"      digest: {new['base']}", f"      digest: {new['sre']}"], (
        changed
    )
    assert (
        raise_patch("a: 1\nversion: 0.1.9\nappVersion: 0.1.9\n")
        == "a: 1\nversion: 0.1.10\nappVersion: 0.1.9\n"
    )
    for name in IMAGES:
        repository(values, name)
    print("selftest passed")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("command", nargs="?", choices=["pin", "check", "selftest"], default="pin")
    a = p.parse_args()
    if a.command == "selftest":
        selftest()
        return 0
    f, version = CHART / "values.yaml", image_version()
    values = f.read_text()
    pinned = re.search(r"^  version: (\S+)$", values, re.MULTILINE)
    if a.command == "check":
        print(f"Containerfile {version}, chart {pinned and pinned[1]}")
        return 0 if pinned and pinned[1] == version else 1
    new = pin(values, version, {n: digest(f"{repository(values, n)}:{version}") for n in IMAGES})
    if new == values:
        print(f"{version} is already pinned")
        return 0
    f.write_text(new)
    chart = CHART / "Chart.yaml"
    chart.write_text(raise_patch(chart.read_text()))
    print(f"pinned workspace images {version}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
