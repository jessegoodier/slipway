#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "rich>=15.0.0",
# ]
# ///

"""Keep images/base/scripts/sha256sums.txt, the committed sha256 of every file the builds download by URL.

images/base/scripts/fetch-verified.sh refuses a download whose URL has no line here or whose bytes hash differently.
This script derives the URL of every such download from the pinned versions (Containerfile ARGs for both architectures,
and the tool versions in .github/workflows/ci.yml), then:

  (default)  adds a line for each URL that has none, drops lines no pin uses any more. A new sum is the sha256 of the
             bytes downloaded here; when upstream publishes a checksum file it must agree, or nothing is written.
             Chrome for Testing publishes none: its sum is trust on first use, then pinned.
  --check    offline: exit 1 if a pinned URL has no line or a line has no pin (pre-commit runs this)
  --verify   re-download every URL and compare with its committed sum (slow; finds an asset replaced upstream)

scripts/image-bump-tools.py runs the default mode after it moves a pin; run it by hand after editing an ARG it covers.
"""

import argparse
import base64
import hashlib
import json
import re
import sys
import urllib.request
from dataclasses import dataclass
from pathlib import Path

from rich.console import Console

ROOT = Path(__file__).resolve().parent.parent
CONTAINERFILE = ROOT / "images/base/Containerfile"
CI = ROOT / ".github/workflows/ci.yml"
SUMS = ROOT / "images/base/scripts/sha256sums.txt"
HEADER = """\
# sha256 of every file the workspace image build (and CI) downloads by URL: "<sha256>  <url>".
# images/base/scripts/fetch-verified.sh checks downloads against these lines; scripts/image-checksums.py writes them
# (cross-checked with upstream's checksum file where there is one). Do not edit by hand.
"""
console = Console()

# images/base/scripts/arch.sh naming per architecture.
ARCHES = {
    "amd64": {"gnu": "x86_64", "node": "x64", "go": "amd64", "cft": "linux64"},
    "arm64": {"gnu": "aarch64", "node": "arm64", "go": "arm64", "cft": "linux-arm64"},
    "any": {},  # one download for both architectures (npm package tarballs)
}
# Asset.sums value for npm registry tarballs: checked against the version's `dist.integrity` (sha512) instead of a file.
NPM_INTEGRITY = "npm-integrity"
NPM = "https://registry.npmjs.org"


@dataclass(frozen=True)
class Asset:
    """One download: its URL template, the upstream checksum file's (None: none published), the pin it follows."""

    version_arg: str
    url: str
    sums: str | None
    arches: tuple[str, ...] = ("amd64", "arm64")


GH = "https://github.com"
ASSETS = (
    Asset(
        "NODE_VERSION",
        "https://nodejs.org/dist/v{v}/node-v{v}-linux-{node}.tar.xz",
        "https://nodejs.org/dist/v{v}/SHASUMS256.txt",
    ),
    Asset(
        "UV_VERSION",
        GH + "/astral-sh/uv/releases/download/{v}/uv-{gnu}-unknown-linux-gnu.tar.gz",
        GH + "/astral-sh/uv/releases/download/{v}/uv-{gnu}-unknown-linux-gnu.tar.gz.sha256",
    ),
    Asset(
        "RUFF_VERSION",
        GH + "/astral-sh/ruff/releases/download/{v}/ruff-{gnu}-unknown-linux-gnu.tar.gz",
        GH + "/astral-sh/ruff/releases/download/{v}/ruff-{gnu}-unknown-linux-gnu.tar.gz.sha256",
    ),
    Asset(
        "JUST_VERSION",
        GH + "/casey/just/releases/download/{v}/just-{v}-{gnu}-unknown-linux-musl.tar.gz",
        GH + "/casey/just/releases/download/{v}/SHA256SUMS",
    ),
    Asset(
        "YQ_VERSION",
        GH + "/mikefarah/yq/releases/download/v{v}/yq_linux_{go}.tar.gz",
        GH + "/mikefarah/yq/releases/download/v{v}/checksums-bsd",
    ),
    Asset(
        "GH_VERSION",
        GH + "/cli/cli/releases/download/v{v}/gh_{v}_linux_{go}.tar.gz",
        GH + "/cli/cli/releases/download/v{v}/gh_{v}_checksums.txt",
    ),
    Asset(
        "MISE_VERSION",
        GH + "/jdx/mise/releases/download/v{v}/mise-v{v}-linux-{node}.tar.gz",
        GH + "/jdx/mise/releases/download/v{v}/SHASUMS256.txt",
    ),
    Asset(
        "RUSTUP_VERSION",
        "https://static.rust-lang.org/rustup/archive/{v}/{gnu}-unknown-linux-gnu/rustup-init",
        "https://static.rust-lang.org/rustup/archive/{v}/{gnu}-unknown-linux-gnu/rustup-init.sha256",
    ),
    Asset(  # rolling "nightly" release: only the dated assets are immutable names; upstream publishes no checksum file
        "BLE_VERSION",
        GH + "/akinomyoga/ble.sh/releases/download/nightly/ble-nightly-{v}.tar.xz",
        None,
        ("any",),
    ),
    Asset(
        "VSCODIUM_VERSION",
        GH + "/VSCodium/vscodium/releases/download/{v}/vscodium-reh-web-linux-{node}-{v}.tar.gz",
        GH + "/VSCodium/vscodium/releases/download/{v}/vscodium-reh-web-linux-{node}-{v}.tar.gz.sha256",
    ),
    Asset(
        "T3_VERSION",
        GH + "/pingdotgg/t3code/releases/download/v{v}/t3-{v}-linux-{node}.tar.gz",
        GH + "/pingdotgg/t3code/releases/download/v{v}/SHA256SUMS",
    ),
    Asset(
        "CHROME_VERSION",
        "https://storage.googleapis.com/chrome-for-testing-public/{v}/{cft}/chrome-{cft}.zip",
        None,
    ),
    Asset(
        "GOOD_BRANCH_MANAGER_VERSION",
        GH
        + "/JesseGoodier/good-branch-manager-extension/releases/download/v{v}/good-branch-manager-{v}.vsix",
        None,
        ("any",),
    ),
    # Vendored npm packages replaced in the image (scripts/patch-npm-package.sh).
    Asset("NPM_TAR_VERSION", NPM + "/tar/-/tar-{v}.tgz", NPM_INTEGRITY, ("any",)),
    Asset("VSCODIUM_TAR_VERSION", NPM + "/tar/-/tar-{v}.tgz", NPM_INTEGRITY, ("any",)),
    Asset(
        "VSCODIUM_SHELL_QUOTE_VERSION", NPM + "/shell-quote/-/shell-quote-{v}.tgz", NPM_INTEGRITY, ("any",)
    ),
    Asset("VSCODIUM_UNDICI_VERSION", NPM + "/undici/-/undici-{v}.tgz", NPM_INTEGRITY, ("any",)),
    Asset("VSCODIUM_WS_VERSION", NPM + "/ws/-/ws-{v}.tgz", NPM_INTEGRITY, ("any",)),
    # CI only (go, kubernetes, lint jobs), amd64 runners.
    Asset(
        "ACTIONLINT_VERSION",
        GH + "/rhysd/actionlint/releases/download/v{v}/actionlint_{v}_linux_{go}.tar.gz",
        GH + "/rhysd/actionlint/releases/download/v{v}/actionlint_{v}_checksums.txt",
        ("amd64",),
    ),
    Asset(
        "GOLANGCI_LINT_VERSION",
        GH + "/golangci/golangci-lint/releases/download/v{v}/golangci-lint-{v}-linux-{go}.tar.gz",
        GH + "/golangci/golangci-lint/releases/download/v{v}/golangci-lint-{v}-checksums.txt",
        ("amd64",),
    ),
    Asset(
        "KUBECONFORM_VERSION",
        GH + "/yannh/kubeconform/releases/download/v{v}/kubeconform-linux-{go}.tar.gz",
        GH + "/yannh/kubeconform/releases/download/v{v}/CHECKSUMS",
        ("amd64",),
    ),
    Asset(
        "HELM_VERSION",
        "https://get.helm.sh/helm-v{v}-linux-{go}.tar.gz",
        "https://get.helm.sh/helm-v{v}-linux-{go}.tar.gz.sha256sum",
        ("amd64",),
    ),
)
CI_ARGS = {"ACTIONLINT_VERSION", "GOLANGCI_LINT_VERSION", "HELM_VERSION", "KUBECONFORM_VERSION"}
VERSION = re.compile(r"[0-9A-Za-z.+-]+")
SUM_LINE = re.compile(r"([0-9a-f]{64})  (https://\S+)")


def pins() -> dict[str, str]:
    """ARG -> version: each Containerfile ARG must have one value across stages; CI_ARGS come from ci.yml."""
    text = CONTAINERFILE.read_text()
    out = {}
    for arg in {a.version_arg for a in ASSETS} - CI_ARGS:
        values = set(re.findall(rf"^ARG {arg}=(\S+)$", text, re.MULTILINE))
        if len(values) != 1:
            sys.exit(f"expected one value for ARG {arg} in {CONTAINERFILE}, found {sorted(values) or 'none'}")
        out[arg] = values.pop()
    ci_text = CI.read_text()
    for arg in sorted(CI_ARGS):
        m = re.findall(rf'^\s+{arg}: "?([0-9.]+)"?$', ci_text, re.MULTILINE)
        if len(m) != 1:
            sys.exit(f"expected one {arg} in {CI}")
        out[arg] = m[0]
    for arg, v in out.items():  # trust boundary: these go into URLs
        if not VERSION.fullmatch(v):
            sys.exit(f"unexpected version {v!r} for {arg}")
    return out


def required(versions: dict[str, str]) -> dict[str, str | None]:
    """URL -> its upstream checksum file URL (None when upstream publishes none), for every pinned download."""
    out = {}
    for a in ASSETS:
        for arch in a.arches:
            fmt = {"v": versions[a.version_arg], **ARCHES[arch]}
            out[a.url.format(**fmt)] = a.sums.format(**fmt) if a.sums else None  # NPM_INTEGRITY has no fields
    return out


def read_sums(path: Path = SUMS) -> dict[str, str]:
    sums = {}
    for n, line in enumerate(path.read_text().splitlines() if path.exists() else [], 1):
        if not line.strip() or line.startswith("#"):
            continue
        m = SUM_LINE.fullmatch(line)
        if not m or m[2] in sums:
            sys.exit(f"{path}:{n}: not '<sha256>  <url>' or a duplicate URL")
        sums[m[2]] = m[1]
    return sums


def write_sums(sums: dict[str, str]) -> None:
    SUMS.write_text(HEADER + "".join(f"{sha}  {url}\n" for url, sha in sorted(sums.items())))


def fetch(url: str) -> bytes:
    req = urllib.request.Request(url, headers={"User-Agent": "quark8s-image-checksums"})
    with urllib.request.urlopen(req, timeout=120) as r:
        return r.read()


def sha256_of_url(url: str) -> str:
    h = hashlib.sha256()
    req = urllib.request.Request(url, headers={"User-Agent": "quark8s-image-checksums"})
    with urllib.request.urlopen(req, timeout=600) as r:
        for chunk in iter(lambda: r.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def upstream_sum(sums_text: str, name: str) -> str | None:
    """The sha256 a checksum file gives for name: GNU/BSD lines naming it (BSD's SHA256 line first), or a bare hash."""
    lines = [ln for ln in sums_text.splitlines() if re.search(rf"(^|[\s*/(]){re.escape(name)}([\s)]|$)", ln)]
    lines = [ln for ln in lines if re.match(r"SHA-?256 ", ln)] or lines
    for ln in lines:
        if m := re.search(r"\b[0-9a-fA-F]{64}\b", ln):
            return m[0].lower()
    bare = re.fullmatch(r"\s*([0-9a-fA-F]{64})\s*", sums_text)
    return bare[1].lower() if bare else None


def npm_pinned_sum(url: str) -> str:
    """sha256 of an npm registry tarball whose sha512 matches the registry's `dist.integrity` for that version."""
    m = re.fullmatch(re.escape(NPM) + r"/([a-z0-9._-]+)/-/\1-([0-9A-Za-z.+-]+)\.tgz", url)
    if not m:
        sys.exit(f"not an npm registry tarball URL: {url}")
    integrity = json.loads(fetch(f"{NPM}/{m[1]}/{m[2]}"))["dist"]["integrity"]
    data = fetch(url)
    got = "sha512-" + base64.b64encode(hashlib.sha512(data).digest()).decode()
    if got != integrity:
        sys.exit(f"MISMATCH {url}: downloaded {got}, the registry says {integrity}")
    return hashlib.sha256(data).hexdigest()


def pinned_sum(url: str, sums_url: str | None) -> str:
    """sha256 of url's bytes, which must equal upstream's published sum when there is one."""
    if sums_url == NPM_INTEGRITY:
        return npm_pinned_sum(url)
    got = sha256_of_url(url)
    if sums_url is None:
        console.print(f"  [yellow]no upstream checksums[/]: {url} (pinned as downloaded)")
        return got
    want = upstream_sum(fetch(sums_url).decode(), url.rsplit("/", 1)[1])
    if want is None:
        sys.exit(f"{sums_url} has no sha256 for {url}")
    if want != got:
        sys.exit(f"MISMATCH {url}: downloaded {got}, {sums_url} says {want}")
    return got


def problems(need: dict[str, str | None], have: dict[str, str]) -> list[str]:
    return [f"no sha256 for {u}" for u in sorted(set(need) - set(have))] + [
        f"stale line (no pin uses it): {u}" for u in sorted(set(have) - set(need))
    ]


def selftest() -> None:
    name = "just-1.0.0-x86_64-unknown-linux-musl.tar.gz"
    a, b = "a" * 64, "b" * 64
    assert upstream_sum(f"{a}  just-1.0.0-aarch64-unknown-linux-musl.tar.gz\n{b}  {name}\n", name) == b, "GNU"
    assert upstream_sum(f"{b} *./{name}\n", name) == b, "rustup style"
    assert upstream_sum(f"MD5 ({name}) = 1234\nSHA256 ({name}) = {b}\n", name) == b, "BSD"
    assert upstream_sum(f"{b}\n", name) == b, "bare sidecar"
    assert upstream_sum(f"{a}  {name}.sig\n", name) is None, "another file's line"
    need = required(pins())
    assert all(u.startswith("https://") for u in need)
    assert problems(need, read_sums()) == [], "the committed sums must cover exactly the pinned URLs"
    print("image-checksums selftest ok")


def main() -> int:
    if sys.argv[1:] == ["selftest"]:
        selftest()
        return 0
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    mode = p.add_mutually_exclusive_group()
    mode.add_argument(
        "--check", action="store_true", help="offline: exit 1 unless the sums match the pins exactly"
    )
    mode.add_argument(
        "--verify", action="store_true", help="re-download everything and compare with the sums"
    )
    a = p.parse_args()

    need, have = required(pins()), read_sums()
    if a.check:
        found = problems(need, have)
        for line in found:
            console.print(f"[red]✗[/] {line}")
        if found:
            console.print("run scripts/image-checksums.py to record them")
        return 1 if found else 0
    if a.verify:
        bad = [u for u, sha in sorted(have.items()) if sha256_of_url(u) != sha]
        for u in bad:
            console.print(f"[red]CHANGED UPSTREAM[/] {u}")
        console.print(f"{len(have) - len(bad)}/{len(have)} match")
        return 1 if bad else 0

    new = {u: have[u] for u in need if u in have}
    for url in sorted(set(need) - set(have)):
        console.print(f"hashing {url}")
        new[url] = pinned_sum(url, need[url])
    if new != have:
        write_sums(new)
        console.print(
            f"updated {SUMS.relative_to(ROOT)}: {len(set(need) - set(have))} added, {len(set(have) - set(need))} removed"
        )
    else:
        console.print("sha256sums.txt is up to date")
    return 0


if __name__ == "__main__":
    sys.exit(main())
