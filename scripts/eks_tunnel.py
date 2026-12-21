#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.14,<3.15"
# dependencies = []
# ///

"""Reach a private EKS API through SSM Session Manager (infra/terraform/envs/eks-quark8s-1/bastion.tf).

  kubeconfig  write the cluster's kubeconfig context (`just kubeconfig`): it dials a local port, and gets its token from:
  token       kubectl's credential plugin: open the tunnel if it is not already up, then run `aws eks get-token`

So kubectl, helm and kubectl-ate open the tunnel themselves. It keeps running in the background until SSM closes it when
idle (20 min by default); the next command reopens it. Anything local can dial the port, but still needs an IAM token,
and kubectl verifies the cluster's own certificate through the tunnel.
"""

import argparse
import base64
import fcntl
import json
import os
import re
import shutil
import signal
import socket
import ssl
import subprocess
import sys
import tempfile
import time
from pathlib import Path

# Local port per cluster, so tunnels to several can be open at once. Others get 16443.
PORTS = {"eks-quark8s-1": 16443}
CLUSTER_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$")
STATE = Path.home() / ".cache/quark8s"
ONLINE_TIMEOUT = 180  # a new bastion takes about a minute to register with SSM
OPEN_TIMEOUT = 30


def cluster_port(cluster: str) -> int:
    if not CLUSTER_NAME.fullmatch(cluster):
        raise SystemExit(f"invalid cluster name: {cluster!r}")
    return PORTS.get(cluster, 16443)


def log(message: str) -> None:
    print(message, file=sys.stderr, flush=True)  # stdout belongs to `token`'s credential


def aws(a: argparse.Namespace, *args: str) -> list[str]:
    return ["aws", "--profile", a.profile, "--region", a.region, *args]


def aws_json(a: argparse.Namespace, *args: str):
    out = subprocess.run([*aws(a, *args), "--output", "json"], check=True, stdout=subprocess.PIPE, text=True)
    return json.loads(out.stdout)


def is_open(port: int, host: str) -> bool:
    """Whether a TLS server answers through the tunnel. A dead session can leave the port listening, so connecting is
    not enough. Not a security check: kubectl verifies the certificate."""
    context = ssl.create_default_context()
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    try:
        with (
            socket.create_connection(("127.0.0.1", port), timeout=5) as sock,
            context.wrap_socket(sock, server_hostname=host),
        ):
            return True
    except OSError:
        return False


def stop_old_tunnel(pid_file: Path, port: int) -> None:
    """Stop a tunnel that no longer answers, after checking that its PID was not reused by something else."""
    if not pid_file.exists():
        return
    pid = int(pid_file.read_text())
    ps = subprocess.run(["ps", "-o", "command=", "-p", str(pid)], check=False, capture_output=True, text=True)
    if "start-session" in (command := ps.stdout) and str(port) in command:
        os.killpg(pid, signal.SIGKILL)  # its own group: the aws CLI and session-manager-plugin; may be hung
        time.sleep(1)
    pid_file.unlink()


def online_bastion(a: argparse.Namespace) -> str:
    """The bastion's instance ID, once SSM can reach it."""
    deadline = time.monotonic() + ONLINE_TIMEOUT
    waiting = False
    while True:
        ids = aws_json(
            a, "ec2", "describe-instances", "--query", "Reservations[].Instances[].InstanceId", "--filters",
            f"Name=tag:Name,Values={a.cluster}-bastion", "Name=instance-state-name,Values=pending,running",
        )  # fmt: skip
        if not ids:
            raise SystemExit(
                f"{a.cluster} has no running bastion. Is the cluster up? (terraform apply creates it)"
            )
        online = aws_json(
            a, "ssm", "describe-instance-information", "--query", "InstanceInformationList[].InstanceId",
            "--filters", f"Key=InstanceIds,Values={','.join(ids)}", "Key=PingStatus,Values=Online",
        )  # fmt: skip
        if online:
            return online[0]
        if time.monotonic() > deadline:
            raise SystemExit(f"Bastion {ids[0]} did not come online in SSM within {ONLINE_TIMEOUT} s.")
        if not waiting:
            log(f"Waiting for bastion {ids[0]} to register with SSM...")
            waiting = True
        time.sleep(5)


def ensure_tunnel(a: argparse.Namespace) -> None:
    port = cluster_port(a.cluster)
    STATE.mkdir(parents=True, exist_ok=True)
    pid_file, log_file = STATE / f"tunnel-{a.cluster}.pid", STATE / f"tunnel-{a.cluster}.log"
    with (STATE / f"tunnel-{a.cluster}.lock").open("w") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)  # parallel kubectl calls open one tunnel
        if is_open(port, a.host):
            return
        require_plugin()
        stop_old_tunnel(pid_file, port)
        target = online_bastion(a)
        parameters = {"host": [a.host], "portNumber": ["443"], "localPortNumber": [str(port)]}
        command = aws(
            a, "ssm", "start-session", "--target", target,
            "--document-name", "AWS-StartPortForwardingSessionToRemoteHost", "--parameters", json.dumps(parameters),
        )  # fmt: skip
        with log_file.open("w") as out:
            tunnel = subprocess.Popen(
                command,
                stdin=subprocess.DEVNULL,
                stdout=out,
                stderr=subprocess.STDOUT,
                start_new_session=True,
            )
        pid_file.write_text(str(tunnel.pid))
        deadline = time.monotonic() + OPEN_TIMEOUT
        while time.monotonic() < deadline and tunnel.poll() is None:
            if is_open(port, a.host):
                return
            time.sleep(0.5)
        raise SystemExit(f"The tunnel to {a.cluster} did not open:\n{log_file.read_text()[-2000:]}")


def require_plugin() -> None:
    if not shutil.which("session-manager-plugin"):
        raise SystemExit(
            "Install the AWS Session Manager plugin (session-manager-plugin): "
            "https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-install-plugin.html"
        )


def token(a: argparse.Namespace) -> None:
    ensure_tunnel(a)
    command = aws(a, "eks", "get-token", "--cluster-name", a.cluster, "--output", "json")
    os.execvp(command[0], command)


def kubeconfig(a: argparse.Namespace) -> None:
    require_plugin()
    cluster = aws_json(a, "eks", "describe-cluster", "--name", a.cluster)["cluster"]
    write_kubeconfig(a, cluster["endpoint"].removeprefix("https://"), cluster["certificateAuthority"]["data"])
    log(f"kubectl context {a.cluster} now reaches the private API through SSM.")


def write_kubeconfig(a: argparse.Namespace, host: str, ca_data: str) -> None:
    def config(*args: str) -> None:
        subprocess.run(["kubectl", "config", *args], check=True, stdout=subprocess.DEVNULL)

    with tempfile.NamedTemporaryFile(suffix=".crt") as ca:
        ca.write(base64.b64decode(ca_data))
        ca.flush()
        config(
            "set-cluster", a.cluster, f"--server=https://127.0.0.1:{cluster_port(a.cluster)}", f"--tls-server-name={host}",
            f"--certificate-authority={ca.name}", "--embed-certs=true",
        )  # fmt: skip
    plugin_args = (
        f"token --cluster {a.cluster} --profile {a.profile} --region {a.region} --host {host}".split()
    )
    config(
        "set-credentials", a.cluster, "--exec-api-version=client.authentication.k8s.io/v1beta1",
        f"--exec-command={Path(__file__).resolve()}", *(f"--exec-arg={arg}" for arg in plugin_args),
    )  # fmt: skip
    config("set-context", a.cluster, f"--cluster={a.cluster}", f"--user={a.cluster}")
    config("use-context", a.cluster)


def main() -> None:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = ap.add_subparsers(required=True)
    for run in (kubeconfig, token):
        command = commands.add_parser(run.__name__)
        command.set_defaults(run=run)
        command.add_argument("--cluster", required=True)
        command.add_argument("--profile", required=True)
        command.add_argument("--region", required=True)
        if run is token:
            command.add_argument("--host", required=True, help="the EKS API's own hostname")
    a = ap.parse_args()
    try:
        a.run(a)
    except subprocess.CalledProcessError as e:
        raise SystemExit(e.returncode) from None  # the command already printed why


if __name__ == "__main__":
    main()
