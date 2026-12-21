"""The pinned Agent Substrate release (k8s/substrate/release.json) and the checks every Substrate script runs on it.

One file names the release quark8s runs: the tag, the commit it dereferences to, the sha256 digest of every released
image index, the gVisor tarballs the SandboxConfig pins, and the sha256 of each upstream file we vendor. Scripts read
it instead of keeping their own copies:

  install_substrate.py, slipway_platform.py,     clone `commit` and refuse a checkout whose HEAD is anything else
  substrate_counter_demo.py
  mirror_substrate.py                            copies an image only if ghcr serves the pinned digest; gVisor as before
  install_substrate.py, slipway_platform.py      after ate-setup, every Substrate image running in ate-system must be
                                                 a pinned digest (ate-setup resolves tags itself, so this is the check)
  substrate-bump.py                              writes this file, and `--verify` checks the repo agrees with it

Standard library only, so the uv scripts import it with no extra dependency (`import substrate_release`: a script's
own directory is first on sys.path).
"""

import hashlib
import json
import re
import subprocess
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
RELEASE_FILE = ROOT / "k8s/substrate/release.json"
UPSTREAM = "https://github.com/agent-substrate/substrate.git"
SOURCE_REPO = "ghcr.io/agent-substrate/substrate"

# The images a release publishes (upstream docs/dev/releasing.md "Release images"); mirror_substrate.py copies them all.
IMAGES = (
    "ate-idp-server",
    "ateapi",
    "atecontroller",
    "atelet",
    "atenet",
    "ateworker-gvisor",
    "ateworker-microvm",
    "kubernetes-secrets",
    "objectstore-plugin",
    "podcertcontroller",
    "envoy-dataplane",
)

# Files that pin the worker image by digest. Each must name exactly the release's ateworker-gvisor digest.
WORKER_POOL_FILES = ("k8s/substrate/demo/counter/workerpool.yaml",)
# Terraform variable defaults that must equal the release tag (ate-setup's --image-tag comes from them).
TERRAFORM_TAG_FILES = ("infra/terraform/envs/eks-quark8s-1/variables.tf",)
# Local copy -> upstream path. Vendored files must stay byte-identical to the pinned commit's; a bump that changes one
# stops until it is re-vendored by hand (and its consumers reviewed).
VENDORED = {
    "k8s/substrate/vendor/v1.0.0/pkg/postgressetup/setup.sql": "pkg/postgressetup/setup.sql",
    "services/github-credential-provider/credprovider/credprovider.proto": "api/credprovider/v1/credprovider.proto",
    "services/github-credential-provider/credprovider/credprovider.pb.go": "api/credprovider/v1/credprovider.pb.go",
    "services/github-credential-provider/credprovider/credprovider_grpc.pb.go": "api/credprovider/v1/credprovider_grpc.pb.go",
}

SHA256 = re.compile(r"[0-9a-f]{64}")
DIGEST = re.compile(r"sha256:[0-9a-f]{64}")
COMMIT = re.compile(r"[0-9a-f]{40}")
TAG = re.compile(r"v\d+\.\d+\.\d+")
WORKER_DIGEST = re.compile(r"ateworker-gvisor@(sha256:[0-9a-f]{64})")
TF_TAG = re.compile(r'variable "substrate_image_tag" \{[^}]*?default\s*=\s*"([^"]+)"', re.DOTALL)


@dataclass(frozen=True)
class GVisorAsset:
    name: str  # SandboxConfig version name (v6, v7, ...)
    release: str  # gVisor release (20261102.0)
    arch: str  # x86_64 | aarch64
    sha256: str


@dataclass(frozen=True)
class Release:
    version: str
    commit: str
    published: str
    images: dict[str, str]  # image name -> index digest (sha256:...)
    gvisor: tuple[GVisorAsset, ...]
    vendored: dict[str, str]  # upstream path -> sha256 at commit

    def image_ref(self, name: str, repo: str = SOURCE_REPO) -> str:
        return f"{repo}/{name}@{self.images[name]}"


def parse(data: dict) -> Release:
    """Release from release.json's content; raises ValueError on anything malformed (the file is a trust root)."""
    rel = Release(
        version=data["version"],
        commit=data["commit"],
        published=data["published"],
        images=dict(data["images"]),
        gvisor=tuple(GVisorAsset(**g) for g in data["gvisor"]),
        vendored=dict(data["vendored"]),
    )
    problems = []
    if not TAG.fullmatch(rel.version):
        problems.append(f"version {rel.version!r} is not vX.Y.Z")
    if not COMMIT.fullmatch(rel.commit):
        problems.append(f"commit {rel.commit!r} is not a full 40-character sha")
    if set(rel.images) != set(IMAGES):
        problems.append(f"images must be exactly {sorted(IMAGES)}")
    problems += [
        f"image {n}: {d!r} is not sha256:<64 hex>" for n, d in rel.images.items() if not DIGEST.fullmatch(d)
    ]
    problems += [
        f"gVisor {g.release}/{g.arch}: bad sha256" for g in rel.gvisor if not SHA256.fullmatch(g.sha256)
    ]
    if not rel.gvisor:
        problems.append("no gVisor assets")
    if set(rel.vendored) != set(VENDORED.values()):
        problems.append(f"vendored must cover exactly {sorted(VENDORED.values())}")
    problems += [f"vendored {p}: bad sha256" for p, s in rel.vendored.items() if not SHA256.fullmatch(s)]
    if problems:
        raise ValueError(f"{RELEASE_FILE.relative_to(ROOT)}: " + "; ".join(problems))
    return rel


def load() -> Release:
    return parse(json.loads(RELEASE_FILE.read_text()))


def dump(rel: Release) -> str:
    return (
        json.dumps(
            {
                "version": rel.version,
                "commit": rel.commit,
                "published": rel.published,
                "images": dict(sorted(rel.images.items())),
                "gvisor": [g.__dict__ for g in rel.gvisor],
                "vendored": dict(sorted(rel.vendored.items())),
            },
            indent=2,
        )
        + "\n"
    )


def sha256_file(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def repo_problems(rel: Release, root: Path = ROOT) -> list[str]:
    """Where the repository disagrees with the pinned release (offline; empty means consistent)."""
    problems = []
    want = rel.images["ateworker-gvisor"]
    for f in WORKER_POOL_FILES:
        found = WORKER_DIGEST.findall((root / f).read_text())
        if found != [want]:
            problems.append(f"{f}: ateworker-gvisor digest {found or 'missing'}, release.json has {want}")
    for f in TERRAFORM_TAG_FILES:
        m = TF_TAG.search((root / f).read_text())
        if not m or m[1] != rel.version:
            problems.append(
                f"{f}: substrate_image_tag default {m[1] if m else 'missing'}, release.json has {rel.version}"
            )
    for local, upstream in VENDORED.items():
        if sha256_file(root / local) != rel.vendored[upstream]:
            problems.append(f"{local} differs from upstream {upstream} at {rel.commit[:7]}: re-vendor it")
    return problems


def check_checkout(src: Path, rel: Release) -> None:
    """Refuse a Substrate checkout whose HEAD is not the pinned commit (a stale cache or a moved ref)."""
    head = subprocess.run(
        ["git", "-C", str(src), "rev-parse", "HEAD"], capture_output=True, text=True, check=True
    ).stdout.strip()
    if head != rel.commit:
        raise SystemExit(f"{src} is at {head}, not the pinned Substrate {rel.version} ({rel.commit})")


def running_image_problems(context: str, rel: Release, namespace: str = "ate-system") -> list[str]:
    """Substrate images running in namespace whose digest is not the pinned one for that image name.

    ate-setup takes a tag and resolves it to a digest itself, so a tag moved upstream (or in a mirror) would install
    unnoticed; this compares what actually runs with release.json. Images that are not Substrate's are ignored.
    """
    out = subprocess.run(
        [
            "kubectl",
            "--context",
            context,
            "-n",
            namespace,
            "get",
            "deploy,daemonset,statefulset",
            "-o",
            "json",
        ],
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    problems, seen = [], 0
    for item in json.loads(out)["items"]:
        spec = item["spec"]["template"]["spec"]
        for c in spec.get("containers", []) + spec.get("initContainers", []):
            image = c["image"]
            name = image.split("@")[0].split("/")[-1].split(":")[0]
            if name not in rel.images:
                continue
            seen += 1
            digest = image.split("@")[1] if "@" in image else None
            if digest != rel.images[name]:
                kind, obj = item["kind"], item["metadata"]["name"]
                problems.append(
                    f"{kind}/{obj} {c['name']}: {image} is not the pinned {name}@{rel.images[name]}"
                )
    if not seen:
        problems.append(f"no Substrate images found in {namespace}")
    return problems


def selftest() -> None:
    rel = load()
    assert parse(json.loads(dump(rel))) == rel, "dump/parse round trip"
    bad = json.loads(dump(rel))
    bad["images"]["atenet"] = "latest"
    try:
        parse(bad)
    except ValueError:
        pass
    else:
        raise AssertionError("a tag in place of a digest must be refused")
    bad = json.loads(dump(rel))
    bad["commit"] = bad["commit"][:7]
    try:
        parse(bad)
    except ValueError:
        pass
    else:
        raise AssertionError("an abbreviated commit must be refused")
    assert WORKER_DIGEST.findall("x/ateworker-gvisor@sha256:" + "a" * 64) == ["sha256:" + "a" * 64]
    assert (
        TF_TAG.search('variable "substrate_image_tag" {\n  type = string\n  default = "v9.9.9"\n}')[1]
        == "v9.9.9"
    )
