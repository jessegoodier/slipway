#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "pyyaml>=6.0.3",
#     "rich>=15.0.0",
# ]
# ///

"""Pin Agent Substrate to its newest stable release: write k8s/substrate/release.json and the files that must agree.

Picks the newest non-prerelease GitHub release of agent-substrate/substrate that is at least --min-age old (default 7d;
the same supply-chain cooldown as image-bump-tools.py, longer because a Substrate bump changes the platform), then
records, all resolved here and never trusted from a tag later:

  commit     the tag dereferenced to its commit (every script clones exactly this and checks HEAD)
  images     sha256 of each released image index on ghcr, computed from the manifest bytes, with amd64 and arm64
  gvisor     the tarballs and sha256 sums in manifests/ate-install/sandboxconfig-gvisor.yaml at that commit
  vendored   sha256 of the upstream files we vendor; the bump stops if any changed (re-vendor by hand first)

It also checks that k8s/substrate/patches/ate-setup-aws.patch still applies to the new commit, then rewrites the worker
pool digests and the Terraform substrate_image_tag defaults. Rolling it out is manual (see the printed steps).

  ./scripts/substrate-bump.py --check        exit 1 if a newer release is pinnable, change nothing
  ./scripts/substrate-bump.py                pin the newest release (no-op when already pinned)
  ./scripts/substrate-bump.py --version v1.0.1   pin that release (still at least --min-age old)
  ./scripts/substrate-bump.py --verify       offline: the repository agrees with release.json (pre-commit runs this)
  ./scripts/substrate-bump.py selftest
"""

import argparse
import datetime as dt
import hashlib
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.request

import substrate_release as sr
import yaml
from rich.console import Console
from rich.table import Table

console = Console()
API = "https://api.github.com/repos/agent-substrate/substrate"
RAW = "https://raw.githubusercontent.com/agent-substrate/substrate/{commit}/{path}"
GHCR_TOKEN = "https://ghcr.io/token?scope=repository:{repo}:pull"
GHCR_MANIFEST = "https://ghcr.io/v2/{repo}/manifests/{ref}"
INDEX_TYPES = (
    "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json"
)
REQUIRED_PLATFORMS = {("linux", "amd64"), ("linux", "arm64")}
PATCH = sr.ROOT / "k8s/substrate/patches/ate-setup-aws.patch"
SANDBOXCONFIG = "manifests/ate-install/sandboxconfig-gvisor.yaml"
GVISOR_URL = re.compile(r"gs://gvisor/releases/release/(\d+\.\d+)/(x86_64|aarch64)/gvisor\.tar\.zstd")


def get(url: str, headers: dict | None = None) -> bytes:
    headers = {"User-Agent": "quark8s-substrate-bump", **(headers or {})}
    if url.startswith("https://api.github.com/") and (token := os.environ.get("GITHUB_TOKEN")):
        headers["Authorization"] = f"Bearer {token}"
    with urllib.request.urlopen(urllib.request.Request(url, headers=headers), timeout=60) as r:
        return r.read()


def get_json(url: str, headers: dict | None = None) -> dict | list:
    return json.loads(get(url, headers))


def parse_age(s: str) -> dt.timedelta:
    m = re.fullmatch(r"(\d+)([dh])", s)
    if not m:
        raise argparse.ArgumentTypeError("use <n>d or <n>h")
    return dt.timedelta(days=int(m[1])) if m[2] == "d" else dt.timedelta(hours=int(m[1]))


def semver(tag: str) -> tuple[int, ...]:
    return tuple(int(x) for x in tag[1:].split("."))


def pick_release(
    releases: list[dict], now: dt.datetime, min_age: dt.timedelta, want: str | None
) -> dict | None:
    """Newest stable (not draft, not prerelease, plain vX.Y.Z) release published at least min_age before now."""
    ok = [
        r
        for r in releases
        if not r["draft"]
        and not r["prerelease"]
        and sr.TAG.fullmatch(r["tag_name"])
        and now - dt.datetime.fromisoformat(r["published_at"]) >= min_age
        and (want is None or r["tag_name"] == want)
    ]
    return max(ok, key=lambda r: semver(r["tag_name"]), default=None)


def tag_commit(tag: str) -> str:
    obj = get_json(f"{API}/git/ref/tags/{tag}")["object"]
    if obj["type"] == "tag":  # annotated: one more hop to the commit
        obj = get_json(f"{API}/git/tags/{obj['sha']}")["object"]
    if obj["type"] != "commit" or not sr.COMMIT.fullmatch(obj["sha"]):
        sys.exit(f"tag {tag} does not name a commit: {obj}")
    return obj["sha"]


def image_digest(name: str, tag: str) -> str:
    """sha256 of the image index ghcr serves for tag, computed from its bytes; both platforms must be in it."""
    repo = f"{sr.SOURCE_REPO.removeprefix('ghcr.io/')}/{name}"
    token = get_json(GHCR_TOKEN.format(repo=repo))["token"]
    body = get(
        GHCR_MANIFEST.format(repo=repo, ref=tag), {"Authorization": f"Bearer {token}", "Accept": INDEX_TYPES}
    )
    index = json.loads(body)
    platforms = {(m["platform"]["os"], m["platform"]["architecture"]) for m in index.get("manifests", [])}
    if missing := REQUIRED_PLATFORMS - platforms:
        sys.exit(f"{name}:{tag} has no {sorted(missing)} manifest")
    return "sha256:" + hashlib.sha256(body).hexdigest()


def gvisor_assets(sandboxconfig: str) -> tuple[sr.GVisorAsset, ...]:
    out = []
    for version in yaml.safe_load(sandboxconfig)["spec"]["versions"]:
        for asset in version["assets"].values():
            m = GVISOR_URL.fullmatch(asset["gvisor"]["url"])
            if not m:
                sys.exit(f"unexpected gVisor URL in {SANDBOXCONFIG}: {asset['gvisor']['url']}")
            out.append(sr.GVisorAsset(version["name"], m[1], m[2], asset["gvisor"]["sha256"]))
    return tuple(out)


def patch_applies(commit: str) -> bool:
    with tempfile.TemporaryDirectory(prefix="substrate-bump-") as d:
        git = ["git", "-C", d]
        subprocess.run([*git, "init", "-q"], check=True)
        subprocess.run([*git, "fetch", "-q", "--depth", "1", sr.UPSTREAM, commit], check=True)
        subprocess.run([*git, "checkout", "-q", "FETCH_HEAD"], check=True)
        return subprocess.run([*git, "apply", "--check", str(PATCH)], check=False).returncode == 0


def resolve(tag: str, published: str) -> sr.Release:
    commit = tag_commit(tag)
    console.print(f"{tag} -> commit {commit}")
    images = {}
    for name in sr.IMAGES:
        images[name] = image_digest(name, tag)
        console.print(f"  {name:20} {images[name]}")
    gvisor = gvisor_assets(get(RAW.format(commit=commit, path=SANDBOXCONFIG)).decode())
    vendored = {
        path: hashlib.sha256(get(RAW.format(commit=commit, path=path))).hexdigest()
        for path in sr.VENDORED.values()
    }
    return sr.parse(
        {
            "version": tag,
            "commit": commit,
            "published": published[:10],
            "images": images,
            "gvisor": [g.__dict__ for g in gvisor],
            "vendored": vendored,
        }
    )


def rewrite_repo(old: sr.Release, new: sr.Release) -> None:
    for f in sr.WORKER_POOL_FILES:
        path = sr.ROOT / f
        text = path.read_text().replace(old.images["ateworker-gvisor"], new.images["ateworker-gvisor"])
        text = re.sub(r"ateworker-gvisor:v\d+\.\d+\.\d+", f"ateworker-gvisor:{new.version}", text)
        path.write_text(text)
    for f in sr.TERRAFORM_TAG_FILES:
        path = sr.ROOT / f
        text = path.read_text()
        m = sr.TF_TAG.search(text)
        path.write_text(text[: m.start(1)] + new.version + text[m.end(1) :])
    sr.RELEASE_FILE.write_text(sr.dump(new))


def verify() -> int:
    rel = sr.load()
    problems = sr.repo_problems(rel)
    for p in problems:
        console.print(f"[red]✗[/] {p}")
    if not problems:
        console.print(f"[green]✓[/] repository agrees with Substrate {rel.version} ({rel.commit[:7]})")
    return 1 if problems else 0


def selftest() -> None:
    sr.selftest()
    now = dt.datetime(2026, 12, 9, tzinfo=dt.UTC)
    rel = lambda tag, day, pre=False: {
        "tag_name": tag,
        "draft": False,
        "prerelease": pre,
        "published_at": f"2026-{day}T00:00:00Z",
    }
    releases = [
        rel("v1.0.0", "11-05"),
        rel("v1.0.1", "11-20"),
        rel("v1.1.0-rc.1", "12-08", True),
        rel("v1.0.2", "12-08"),
    ]
    assert pick_release(releases, now, dt.timedelta(days=7), None)["tag_name"] == "v1.0.1", (
        "cooldown and prerelease"
    )
    assert pick_release(releases, now, dt.timedelta(0), None)["tag_name"] == "v1.0.2"
    assert pick_release(releases, now, dt.timedelta(days=7), "v1.0.0")["tag_name"] == "v1.0.0"
    assert pick_release(releases, now, dt.timedelta(days=7), "v1.0.2") is None, (
        "a pinned version obeys the cooldown"
    )
    cfg = (
        "spec:\n  versions:\n  - name: v7\n    assets:\n      amd64:\n        gvisor:\n"
        '          url: "gs://gvisor/releases/release/20261102.0/x86_64/gvisor.tar.zstd"\n'
        f'          sha256: "{"a" * 64}"\n'
    )
    assert gvisor_assets(cfg) == (sr.GVisorAsset("v7", "20261102.0", "x86_64", "a" * 64),)
    assert verify() == 0, "the committed repository must agree with release.json"
    print("substrate-bump selftest ok")


def main() -> int:
    if sys.argv[1:] == ["selftest"]:
        selftest()
        return 0
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--check", action="store_true", help="report only; exit 1 if a newer release is pinnable")
    p.add_argument(
        "--verify", action="store_true", help="offline: check the repository agrees with release.json"
    )
    p.add_argument("--version", help="pin this tag instead of the newest")
    p.add_argument(
        "--min-age", type=parse_age, default=parse_age("7d"), help="cooldown, <n>d or <n>h (default 7d)"
    )
    a = p.parse_args()
    if a.verify:
        return verify()

    current = sr.load()
    now = dt.datetime.now(dt.UTC)
    picked = pick_release(get_json(f"{API}/releases?per_page=50"), now, a.min_age, a.version)
    if picked is None:
        sys.exit(f"no stable release {a.version or ''} at least {a.min_age} old")
    tag = picked["tag_name"]
    table = Table("", "version", "commit", title="Agent Substrate")
    table.add_row("pinned", current.version, current.commit[:12])
    table.add_row("newest stable", tag, f"published {picked['published_at'][:10]}")
    console.print(table)
    if summary := os.environ.get("GITHUB_STEP_SUMMARY"):
        with open(summary, "a") as f:
            f.write(
                f"### Agent Substrate\n\npinned {current.version}, newest stable at least {a.min_age} old: {tag}\n\n"
            )
    if a.check:
        newer = semver(tag) > semver(current.version)
        console.print("update available" if newer else "up to date")
        return 1 if newer else 0
    if tag == current.version:
        console.print("already pinned")
        return 0

    new = resolve(tag, picked["published_at"])
    changed = [p for p in sr.VENDORED.values() if new.vendored[p] != current.vendored[p]]
    if changed:
        sys.exit(f"upstream changed vendored files {changed}: re-vendor them (and review their users) first")
    if not patch_applies(new.commit):
        sys.exit(f"{PATCH.relative_to(sr.ROOT)} does not apply to {tag}: rebase it first")
    rewrite_repo(current, new)
    if problems := sr.repo_problems(new):
        sys.exit("\n".join(problems))
    console.print(f"[green]pinned Substrate {tag}[/] ({new.commit})")
    console.print(
        "Roll out on EKS: `just substrate-mirror` (copies the pinned images and gVisor tarballs), "
        "`terraform apply` (substrate_image_tag), then `just platform`. Any other cluster: `just platform`. kind: `just kind-up`."
    )
    return 0


if __name__ == "__main__":
    sys.exit(main())
