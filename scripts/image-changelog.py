#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = []
# ///

"""Draft the charts/slipway/files/workspaces/changelog.yaml entry for a new IMAGE_VERSION: the tool and agent versions that moved.

Compares the working tree with a git ref (default HEAD): the `ARG <NAME>_VERSION=` pins in images/base/Containerfile
and the [tools] of the workspace mise.toml files. Run it after scripts/image-bump-tools.py and scripts/image-bump-versions.py
(update-workspace-images does), before committing. It prepends one entry for the new IMAGE_VERSION, or does nothing
when IMAGE_VERSION did not move or already has an entry. Edit the drafted title and changes by hand before merging:
the quark8s dashboard shows them to users.

Examples:
  ./scripts/image-changelog.py              # draft from the uncommitted bump
  ./scripts/image-changelog.py --base main  # draft from everything since main
  ./scripts/image-changelog.py --dry-run    # print the entry only
"""

import argparse
import datetime
import re
import subprocess
import sys
import tomllib
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
CONTAINERFILE = "images/base/Containerfile"
CHANGELOG = ROOT / "charts/slipway/files/workspaces/changelog.yaml"
ARG = re.compile(r"^ARG ([A-Z0-9_]+)_VERSION=(\S+)$", re.MULTILINE)
# ARG names whose plain title-casing reads wrong; the rest become e.g. CHROME_DEVTOOLS_MCP -> "Chrome Devtools Mcp".
NAMES = {
    "CLAUDE_CODE": "Claude Code",
    "CODEX": "Codex",
    "KIRO": "Kiro CLI",
    "BOB": "Bob",
    "PI": "Pi",
    "NODE": "Node.js",
    "RUST": "Rust",
    "RUSTUP": "rustup",
    "UV": "uv",
    "RUFF": "ruff",
    "GH": "GitHub CLI (gh)",
    "MISE": "mise",
    "CHROME": "Chrome for Testing",
    "CHROME_DEVTOOLS_MCP": "Chrome DevTools MCP",
    "VSCODIUM": "VSCodium",
    "PRE_COMMIT": "pre-commit",
    "JUST": "just",
    "YQ": "yq",
}
# Agents lead the entry: they are what users notice first.
AGENTS = ["CLAUDE_CODE", "CODEX", "KIRO", "BOB", "PI"]


def git_show(ref: str, path: str) -> str:
    r = subprocess.run(
        ["git", "-C", str(ROOT), "show", f"{ref}:{path}"], capture_output=True, text=True, check=False
    )
    return r.stdout if r.returncode == 0 else ""


def args_of(text: str) -> dict[str, str]:
    """ARG name (without _VERSION) -> version; the first pin wins when a stage repeats an ARG."""
    out: dict[str, str] = {}
    for name, version in ARG.findall(text):
        out.setdefault(name, version)
    return out


def mise_tools(text: str) -> dict[str, str]:
    if not text:
        return {}
    tools = tomllib.loads(text).get("tools", {})
    return {name: spec["version"] if isinstance(spec, dict) else spec for name, spec in tools.items()}


def moves(old: dict[str, str], new: dict[str, str]) -> list[tuple[str, str, str]]:
    """(name, old, new) for every pin that changed or appeared, in new's order."""
    return [(k, old.get(k, ""), v) for k, v in new.items() if old.get(k) != v]


def describe(name: str, old: str, new: str) -> str:
    return f"{name} {old} → {new}." if old else f"{name} {new} (new)."


def draft(base: str) -> tuple[str, str, list[str]] | None:
    """(old IMAGE_VERSION, new IMAGE_VERSION, changes), or None when IMAGE_VERSION did not move."""
    old_args = args_of(git_show(base, CONTAINERFILE))
    new_args = args_of((ROOT / CONTAINERFILE).read_text())
    old_v, new_v = old_args.pop("IMAGE", ""), new_args.pop("IMAGE", "")
    if not new_v or old_v == new_v:
        return None
    moved = moves(old_args, new_args)
    moved.sort(key=lambda m: AGENTS.index(m[0]) if m[0] in AGENTS else len(AGENTS))
    changes = [describe(NAMES.get(k, k.replace("_", " ").title()), o, n) for k, o, n in moved]
    for f in sorted((ROOT / "images").glob("**/mise.toml")):
        rel = f.relative_to(ROOT).as_posix()
        persona = f.parent.name
        for k, o, n in moves(mise_tools(git_show(base, rel)), mise_tools(f.read_text())):
            k = k.split(":")[-1].split("/")[-1]  # "github:dolthub/dolt" -> "dolt"
            changes.append(
                describe(k, o, n) if persona == "base" else f"{describe(k, o, n)[:-1]} ({persona})."
            )
    return old_v, new_v, changes


def entry(version: str, changes: list[str]) -> str:
    title = "Agent and tool updates" if changes else "Rebuild with the latest system packages"
    lines = [
        f"- version: {version}",
        f'  date: "{datetime.date.today().isoformat()}"',
        f"  title: {title}",
        "  changes:",
    ]
    for c in changes or ["Ubuntu packages updated to their latest security fixes."]:
        lines.append(f"    - {yaml_str(c)}")
    return "\n".join(lines) + "\n"


def yaml_str(s: str) -> str:
    """s as a YAML plain scalar when that is safe, else double-quoted."""
    if re.fullmatch(r"[A-Za-z0-9][^:#\"'\n]*", s) and not s.endswith(" "):
        return s
    return '"' + s.replace("\\", "\\\\").replace('"', '\\"') + '"'


def prepend(text: str, block: str) -> str:
    """Insert block before the first entry, after the header comments."""
    m = re.search(r"^- version:", text, re.MULTILINE)
    if not m:
        return text.rstrip("\n") + "\n\n" + block
    return text[: m.start()] + block + "\n" + text[m.start() :]


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--base", default="HEAD", help="git ref to compare with (default: %(default)s)")
    p.add_argument("--dry-run", action="store_true", help="print the entry, change nothing")
    a = p.parse_args()

    d = draft(a.base)
    if not d:
        print("IMAGE_VERSION did not move; nothing to draft")
        return 0
    old_v, new_v, changes = d
    block = entry(new_v, changes)
    if a.dry_run:
        sys.stdout.write(block)
        return 0
    text = CHANGELOG.read_text()
    if re.search(rf"^- version: {re.escape(new_v)}$", text, re.MULTILINE):
        print(f"{new_v} already has an entry")
        return 0
    CHANGELOG.write_text(prepend(text, block))
    print(f"drafted {new_v} (from {old_v}) in {CHANGELOG.relative_to(ROOT)}: {len(changes)} change(s)")
    return 0


if __name__ == "__main__":
    assert yaml_str("Codex 0.1 → 0.2.") == "Codex 0.1 → 0.2."
    assert yaml_str("a: b") == '"a: b"'
    assert (
        prepend("# h\n\n- version: 0.1.0\n", "- version: 0.2.0\n")
        == "# h\n\n- version: 0.2.0\n\n- version: 0.1.0\n"
    )
    assert moves({"A": "1"}, {"A": "2", "B": "3"}) == [("A", "1", "2"), ("B", "", "3")]
    sys.exit(main())
