#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = [
#     "boto3[crt]>=1.44.20",  # for kind.py, which this imports
#     "pyyaml>=6.0.4",
#     "rich>=15.0.0",
# ]
# ///

"""Set quark8s up on this machine (`just install`): ask for its settings and save them in .env.

Each question offers a default: the value already in .env, else one worked out from this machine. Enter accepts it,
"none" clears an optional one. The justfile loads .env, and scripts/kind.py and kind.just read the settings from it.
.env-template lists every setting and what it means; add a new one there and to SETTINGS.

Lines in .env that aren't quark8s's settings are kept. Nothing secret is asked for or saved.

Examples:
  ./scripts/install.py              # ask, save, and offer to start quark8s
  ./scripts/install.py --defaults   # save the defaults without asking
"""

import argparse
import importlib.util
import os
import re
import shutil
import subprocess
import sys
from collections.abc import Callable
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

from rich.console import Console
from rich.markup import escape
from rich.table import Table

ROOT = Path(__file__).resolve().parent.parent
ENV, TEMPLATE = ROOT / ".env", ROOT / ".env-template"
_spec = importlib.util.spec_from_file_location("kind", ROOT / "scripts/kind.py")
kind = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(kind)

console = Console()


# ---- What each answer must look like: an error message, or None. Every value also has to pass SAFE, so .env needs no
# quoting whichever tool reads it (just, direnv, a shell).
SAFE = re.compile(r"[A-Za-z0-9_.,:/@%+~=-]*")


def check_email(v: str) -> str | None:
    return None if kind.valid_identity(v, "") else "not an email address"


def check_groups(v: str) -> str | None:
    return None if kind.valid_identity("a@b.co", v) else "use letters, digits, _ . - and commas"


def check_number(low: int, high: int) -> Callable[[str], str | None]:
    def check(v: str) -> str | None:
        return (
            None
            if v.isascii() and v.isdigit() and low <= int(v) <= high
            else f"use a number from {low} to {high}"
        )

    return check


def check_url(v: str) -> str | None:
    try:
        u = urlsplit(v)
        ok = (
            u.scheme == "https"
            and u.hostname
            and v == f"https://{u.netloc}"
            and "@" not in v
            and (u.port or 443) > 0
        )
    except ValueError:
        ok = False
    return None if ok else "use https://host or https://host:port, with nothing after it"


def check_teams(v: str) -> str | None:
    ids = v.split(",")
    ok = len(set(ids)) == len(ids) and all(re.fullmatch(r"[a-z0-9]{1,12}", t) for t in ids)
    return (
        None if ok else "use different ids of up to 12 lowercase letters and digits, with commas between them"
    )


def check_pattern(pattern: str, message: str) -> Callable[[str], str | None]:
    return lambda v: None if re.fullmatch(pattern, v) else message


# ---- Defaults worked out from this machine


def signed_in() -> tuple[str, str]:
    """The identity the running cluster uses, so re-running `install` doesn't sign you in as someone else."""
    return (shutil.which("kubectl") and kind.current_identity(kind.teams()[0])) or ("", "")


def default_email() -> str:
    return signed_in()[0] or kind.out(["git", "config", "user.email"])[1]


def default_size() -> tuple[int, int]:
    """CPUs and GiB: the running cluster's, so re-running `install` doesn't resize it, else this machine's default."""
    running = kind.node_size() if kind.LINUX and shutil.which("kubectl") else None
    return (running[0], round(running[1] / 2**20)) if running else (kind.DEFAULT_CPU, kind.DEFAULT_MEMORY_GIB)


def default_url() -> str:
    return ""


def default_app() -> str:
    repo = kind.github_repo()
    return f"quark8s-{repo.split('/')[0]}"[:34] if repo else ""


@dataclass
class Setting:
    key: str
    question: str
    default: Callable[[], str]
    check: Callable[[str], str | None]
    optional: bool = False  # may be left empty
    advanced: bool = False  # only asked about on request


SETTINGS = [
    Setting("QUARK8S_EMAIL", "Email to sign in as", default_email, check_email),
    Setting("QUARK8S_CPU", "CPUs for the cluster", lambda: str(default_size()[0]), check_number(4, 512)),
    Setting(
        "QUARK8S_MEMORY",
        "Memory for the cluster, in GiB",
        lambda: str(default_size()[1]),
        check_number(kind.MIN_MEMORY_GIB, 4096),
    ),
    Setting(
        "QUARK8S_URL",
        "Another address you open quark8s at, such as a Tailscale one",
        default_url,
        check_url,
        optional=True,
    ),
    Setting(
        "QUARK8S_SSH",
        "SSH to workspaces: disabled, public, vpn or tailscale",
        lambda: "disabled",
        lambda v: None if v in kind.SSH_MODES else f"use one of: {', '.join(kind.SSH_MODES)}",
    ),
    Setting(
        "QUARK8S_SSH_HOST",
        "Name or address people SSH to (public and vpn need one)",
        lambda: "",
        check_pattern(r"[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?", "use a host name or an IPv4 address"),
        optional=True,
    ),
    Setting(
        "QUARK8S_GITHUB_APP",
        "Name for your GitHub App, unique on GitHub",
        default_app,
        check_pattern(r"[A-Za-z0-9][A-Za-z0-9-]{0,33}", "use up to 34 letters, digits and -"),
        optional=True,
    ),
    Setting(
        "QUARK8S_GROUPS",
        "Groups you are in",
        lambda: signed_in()[1] or kind.DEFAULT_GROUPS,
        check_groups,
        advanced=True,
    ),
    Setting(
        "QUARK8S_PERSONAS",
        "Persona for each group, as group=persona (docs/personas.md)",
        lambda: kind.DEFAULT_PERSONAS,
        lambda v: kind.persona_rules_problem(v, kind.personas()),
        advanced=True,
    ),
    Setting(
        "QUARK8S_CLUSTER",
        "Name of the kind cluster",
        lambda: kind.DEFAULT_CLUSTER,
        kind.cluster_name_problem,
        advanced=True,
    ),
    Setting(
        "QUARK8S_PORT", "Port to serve quark8s on", lambda: "8080", check_number(1024, 65535), advanced=True
    ),
    Setting(
        "QUARK8S_LISTEN",
        "Addresses to serve it on: localhost, or all (no login: anyone who reaches the port is you)",
        lambda: "localhost",
        lambda v: None if v in kind.LISTEN_ADDRESSES else f"use one of: {', '.join(kind.LISTEN_ADDRESSES)}",
        advanced=True,
    ),
    Setting(
        "QUARK8S_GITHUB_ORG",
        "Organization that owns the GitHub App (none: your account)",
        lambda: "",
        check_pattern(r"[A-Za-z0-9][A-Za-z0-9-]{0,38}", "not a GitHub organization name"),
        optional=True,
        advanced=True,
    ),
    Setting(
        "QUARK8S_GITHUB_APP_SLUG",
        "Existing GitHub App slug (github.com/apps/<slug>; optional)",
        lambda: "",
        check_pattern(r"[A-Za-z0-9][A-Za-z0-9-]{0,63}", "use letters, digits and -"),
        optional=True,
        advanced=True,
    ),
    Setting(
        "QUARK8S_GITHUB_APP_CLIENT_ID",
        "Existing GitHub App OAuth Client ID (optional; written to Secret/github-app)",
        lambda: "",
        check_pattern(r"[A-Za-z0-9._-]+", "use letters, digits, ., _ or -"),
        optional=True,
        advanced=True,
    ),
    Setting(
        "QUARK8S_GITHUB_APP_CLIENT_SECRET",
        "Existing GitHub App OAuth Client Secret (optional; written to Secret/github-app)",
        lambda: "",
        check_pattern(r"[^\s]+", "must not contain whitespace"),
        optional=True,
        advanced=True,
    ),
    Setting(
        "QUARK8S_TEAMS",
        "Teams to install, each a separate quark8s",
        lambda: kind.DEFAULT_TEAMS,
        check_teams,
        advanced=True,
    ),
    Setting(
        "QUARK8S_IMAGES",
        f"Registry of the workspace images, or local to build them (none: {kind.DEFAULT_IMAGES})",
        lambda: "",
        check_pattern(
            r"local|[a-z0-9.-]+(:[0-9]+)?(/[a-z0-9._-]+)+", "use registry/path, lowercase, or local"
        ),
        optional=True,
        advanced=True,
    ),
    Setting(
        "KUBECONFIG",
        "File for kubectl's settings (none: ~/.kube/config)",
        lambda: "",
        check_pattern(r"[^:]+", "use one file name"),
        optional=True,
        advanced=True,
    ),
]


def problem(s: Setting, value: str) -> str | None:
    if not value:
        return None if s.optional else "this one is needed"
    if not SAFE.fullmatch(value):
        return "use only letters, digits and _ . , : / @ % + ~ = -"
    return s.check(value)


# ---- .env


def read_env(text: str) -> dict[str, str]:
    """KEY=value lines; quotes around a value are dropped."""
    found = re.findall(r"^(?:export )?([A-Za-z_][A-Za-z0-9_]*)=(.*)$", text, re.MULTILINE)
    return {k: re.sub(r"""^(["'])(.*)\1$""", r"\2", v.strip()) for k, v in found}


def merge_env(text: str, values: dict[str, str]) -> str:
    """Sets the given keys in place, adds the ones that are missing, and leaves every other line alone."""
    for key, value in values.items():
        line = f"{key}={value}"
        text, n = re.subn(rf"^(?:export )?{key}=.*$", lambda _, line=line: line, text, flags=re.MULTILINE)
        if n == 0:
            text = text + ("" if not text or text.endswith("\n") else "\n") + line + "\n"
    return text


def write_env(values: dict[str, str]) -> None:
    base = ENV if ENV.exists() else TEMPLATE
    tmp = ENV.with_name(".env.new")
    tmp.write_text(merge_env(base.read_text(), values))
    tmp.chmod(ENV.stat().st_mode & 0o777 if ENV.exists() else 0o600)
    tmp.replace(ENV)


# ---- The conversation


def ask(s: Setting, default: str) -> str:
    hint = escape(f"[{default or 'none'}]")
    while True:
        answer = console.input(f"{s.question} [dim]{hint}[/]: ").strip()
        value = "" if s.optional and answer.lower() == "none" else answer or default
        if not (error := problem(s, value)):
            return value
        console.print(f"  [red]{error}[/]")


def yes(question: str, default: bool) -> bool:
    answer = console.input(f"{question} [dim]{escape('[Y/n]' if default else '[y/N]')}[/]: ").strip().lower()
    return answer.startswith("y") if answer else default


def start_from(s: Setting, saved: dict[str, str]) -> str:
    """What .env says, if that is still valid (an optional setting may have been cleared on purpose), else the default."""
    return saved[s.key] if s.key in saved and not problem(s, saved[s.key]) else s.default()


def missing_tools() -> list[str]:
    needed = ("docker" if kind.LINUX else "colima", "go", "kubectl", "curl", "git", "just")
    return [t for t in needed if not shutil.which(t)]


def next_steps(values: dict[str, str]) -> None:
    port, url = values["QUARK8S_PORT"], values["QUARK8S_URL"]
    steps = [
        ("just kind-up", "create or update the cluster and build any missing images"),
        ("just kind-open", f"serve it at http://localhost:{port}/quark8s/dashboard"),
    ]
    if url and urlsplit(url).hostname.endswith(".ts.net"):
        tailscale_port = urlsplit(url).port or 443
        steps.append(
            (
                f"tailscale serve --bg --https={tailscale_port} http://127.0.0.1:{port}",
                f"also serve it at {url}",
            )
        )
    if not values.get("QUARK8S_GITHUB_APP_CLIENT_ID"):
        base = url or f"http://localhost:{port}"
        steps.append((f"open {base}/quark8s/admin/github", "optional: create or connect a GitHub App"))
    console.print()
    for command, why in steps:
        console.print(f"[cyan]{escape(command)}[/]  [dim]# {escape(why)}[/]", soft_wrap=True)


def start() -> int:
    """`just kind-up` with the .env just written: the outer `just` exported the old one's values, which would win."""
    ours = {s.key for s in SETTINGS}
    env = {k: v for k, v in os.environ.items() if k not in ours}
    return subprocess.run(["just", "kind-up"], cwd=ROOT, env=env, check=False).returncode


def install(defaults: bool) -> int:
    if not defaults and not sys.stdin.isatty():
        console.print("[red]nobody to ask: run it in a terminal, or pass --defaults[/]")
        return 1
    saved = read_env(ENV.read_text()) if ENV.exists() else {}
    values = {s.key: start_from(s, saved) for s in SETTINGS}
    if not defaults:
        console.print('Press Enter to accept the value in brackets. Type "none" to clear an optional one.\n')
        for s in (s for s in SETTINGS if not s.advanced):
            values[s.key] = ask(s, values[s.key])
        if yes("\nChange advanced settings?", False):
            for s in (s for s in SETTINGS if s.advanced):
                values[s.key] = ask(s, values[s.key])
    # Relative to whoever reads it, so saved as a full path (.kubeconfig, which .envrc resolves, is kept).
    if (path := values["KUBECONFIG"]) and path != ".kubeconfig":
        values["KUBECONFIG"] = str(ROOT / Path(path).expanduser())
    if bad := {s.key: e for s in SETTINGS if (e := problem(s, values[s.key]))}:
        for key, error in bad.items():
            console.print(f"[red]{key}: {error}[/]")
        console.print("nothing saved")
        return 1
    write_env(values)

    table = Table(title=f"Saved in {ENV.name}", title_justify="left", show_header=False)
    for s in SETTINGS:
        table.add_row(s.key, escape(values[s.key]) or "[dim]none[/]")
    console.print(table)
    missing = missing_tools()
    if missing:
        console.print(f"[yellow]Install these before starting quark8s: {', '.join(missing)}[/]")
    if not defaults and not missing and yes("Start quark8s now?", True) and (code := start()):
        return code
    next_steps(values)
    return 0


def selftest() -> int:
    """Pure checks (CI runs them)."""
    template = read_env(TEMPLATE.read_text())
    assert set(template) == {s.key for s in SETTINGS}, set(template) ^ {s.key for s in SETTINGS}
    by_key = {s.key: s for s in SETTINGS}
    for key, value in template.items():
        if value:
            issue = problem(by_key[key], value)
            assert issue is None, f"Invalid .env-template value for {key}: {issue}"

    good = {
        "QUARK8S_EMAIL": ["a@b.co", "1+me@users.noreply.github.com"],
        "QUARK8S_GROUPS": ["quark8s_users", "a,b"],
        "QUARK8S_CPU": ["4", "14"],
        "QUARK8S_MEMORY": ["12", "64"],
        "QUARK8S_CLUSTER": ["quark8s", "quark8s-2"],
        "QUARK8S_PORT": ["8080"],
        "QUARK8S_LISTEN": ["localhost", "all"],
        "QUARK8S_URL": ["", "https://h.ts.net", "https://h.ts.net:8443"],
        "QUARK8S_SSH": ["disabled", "public", "vpn", "tailscale"],
        "QUARK8S_SSH_HOST": ["", "ssh.example.com", "10.0.0.1"],
        "QUARK8S_GITHUB_APP": ["", "my-quark8s"],
        "QUARK8S_GITHUB_ORG": ["", "acme"],
        "QUARK8S_GITHUB_APP_SLUG": ["", "my-quark8s"],
        "QUARK8S_GITHUB_APP_CLIENT_ID": ["", "Iv23liABC123"],
        "QUARK8S_GITHUB_APP_CLIENT_SECRET": ["", "secret_value_123"],
        "QUARK8S_IMAGES": ["", "local", "ghcr.io/me/repo", "localhost:5001/x"],
        "QUARK8S_TEAMS": ["dev", "acme,globex"],
        "QUARK8S_PERSONAS": ["quark8s_profile_engineering=engineering", "a=base,b=engineering"],
        "KUBECONFIG": ["", ".kubeconfig", "~/.kube/config"],
    }
    bad = {
        "QUARK8S_EMAIL": ["", "me", "a@b", "a b@c.co", 'a"@b.co', "a@b.co\nX=1"],
        "QUARK8S_GROUPS": ["", "a b", "a;b", "$(id)"],
        "QUARK8S_CPU": ["", "0", "x", "1.5", "-4", "٤"],
        "QUARK8S_MEMORY": ["11", "14Gi"],
        "QUARK8S_CLUSTER": ["", "-a", "A", "a.b"],
        "QUARK8S_PORT": ["80", "65536"],
        "QUARK8S_LISTEN": ["", "All", "0.0.0.0", "10.0.0.1"],
        "QUARK8S_URL": [
            "http://h",
            "h.ts.net",
            "https://",
            "https://h/x",
            "https://h:x",
            "https://u@h",
            "https://h:99999",
        ],
        "QUARK8S_SSH": ["", "on", "Public"],
        "QUARK8S_SSH_HOST": ["-x", "a b", "h:22", "u@h"],
        "QUARK8S_GITHUB_APP": ["-x", "a b", "x" * 35],
        "QUARK8S_GITHUB_ORG": ["a/b"],
        "QUARK8S_GITHUB_APP_SLUG": ["-x", "a b"],
        "QUARK8S_GITHUB_APP_CLIENT_ID": ["a b", "a/b"],
        "QUARK8S_GITHUB_APP_CLIENT_SECRET": ["has space", "line1\nline2"],
        "QUARK8S_PERSONAS": ["", "a", "a=nope", "a=base,", "a=base b=base"],
        "QUARK8S_IMAGES": ["ghcr.io", "ghcr.io/Me/x", "ghcr.io/me/x:1", "ghcr.io/me/x@sha256:0"],
        "QUARK8S_TEAMS": ["", "Acme", "a-b", "a,", "a,a", "a" * 13],
        "KUBECONFIG": ["a:b", "a b", "$HOME/x"],
    }
    assert set(good) == set(bad) == set(by_key)
    for key, vs in good.items():
        for v in vs:
            assert problem(by_key[key], v) is None, (key, v, problem(by_key[key], v))
    for key, vs in bad.items():
        for v in vs:
            assert problem(by_key[key], v), (key, v)

    url = by_key["QUARK8S_URL"]
    assert start_from(url, {"QUARK8S_URL": ""}) == "", "cleared on purpose: stays cleared"
    assert start_from(url, {"QUARK8S_URL": "https://h"}) == "https://h"
    port = by_key["QUARK8S_PORT"]
    assert [start_from(port, d) for d in ({}, {"QUARK8S_PORT": ""}, {"QUARK8S_PORT": "x"})] == ["8080"] * 3

    old = "# mine\nOTHER='keep me'\nexport QUARK8S_CPU=2\nQUARK8S_EMAIL=\"x@y.z\"\nXQUARK8S_CPU=9"
    assert read_env(old)["QUARK8S_EMAIL"] == "x@y.z" and read_env(old)["OTHER"] == "keep me"
    new = merge_env(old, {"QUARK8S_CPU": "8", "QUARK8S_URL": r"a\1"})
    assert (
        new
        == "# mine\nOTHER='keep me'\nQUARK8S_CPU=8\nQUARK8S_EMAIL=\"x@y.z\"\nXQUARK8S_CPU=9\nQUARK8S_URL=a\\1\n"
    )
    assert merge_env(new, {"QUARK8S_CPU": "8"}) == new
    console.print("[green]selftest passed[/]")
    return 0


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument(
        "--defaults", action="store_true", help="save the defaults without asking, and don't start anything"
    )
    p.add_argument("cmd", nargs="?", choices=["selftest"], help="pure checks (CI)")
    a = p.parse_args()
    try:
        return selftest() if a.cmd == "selftest" else install(a.defaults)
    except KeyboardInterrupt, EOFError:
        console.print("\nstopped")
        return 130


if __name__ == "__main__":
    sys.exit(main())
