"""101: the daemon heals a dead iron-proxy, with its secrets, on its own.

docs/superpowers/specs/2026-11-23-daemon-heals-iron-proxy-design.md. The
daemon rebuilds a dead iron-proxy from the project's last applied config,
with secret values from its on-disk store, in both cases a spawned
iron-proxy's supervisor restart does not cover:

  A. An adopted iron-proxy dies (killed after `devm service restart`):
     status reads MISSING, then a new iron-proxy runs (a different PID
     and start time), its on-disk config carries the secrets transform,
     its env carries the secret's value, the VM still sees the opaque
     token, the allow-listed host is reachable through it, and status
     reads ok.
  B. The iron-proxy dies while the daemon is down: the daemon's start
     brings it back the same way.

Also pins that adoption never churns a still-alive iron-proxy.
"""
from __future__ import annotations

import subprocess
import textwrap
import time

import psutil
import pytest
import yaml

from helpers.direct import UnixSocketHTTP, socket_path
from helpers.exec_retry import devm_exec_with_retry
from helpers.lifecycle import start_e2e_daemon, stop_e2e_daemon
from helpers.proxy import kill_project_proxy, project_proxy_pid, project_proxy_running
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


def _iron_proxy_config(project_id: str) -> dict | None:
    path = RUNTIME_DIR / "iron-proxy" / f"{project_id}.yaml"
    if not path.exists():
        return None
    return yaml.safe_load(path.read_text())


def _has_secret_transform(config: dict, secret_name: str) -> bool:
    env_var = f"DEVM_SECRET_{secret_name.upper()}"
    for transform in config.get("transforms", []):
        if transform.get("name") != "secrets":
            continue
        for entry in transform.get("config", {}).get("secrets", []):
            if entry.get("source", {}).get("var") == env_var:
                return True
    return False


def _handshake_proxy_status(project_id: str) -> str:
    """The iron-proxy status /handshake reports for the project (what
    `devm status` renders), or "" when it has none."""
    import json
    conn = UnixSocketHTTP(socket_path())
    try:
        conn.request("GET", f"/handshake?name={project_id}")
        resp = conn.getresponse()
        assert resp.status == 200, f"GET /handshake returned {resp.status}"
        body = json.loads(resp.read())
    finally:
        conn.close()
    return (body.get("proxy") or {}).get("status", "")


def _identity(pid: int) -> tuple[int, float]:
    return pid, psutil.Process(pid).create_time()


def _wait_healed(project_id: str, dead: tuple[int, float], timeout: float = 60.0) -> int:
    """Wait for a new iron-proxy (not the dead one, by PID and start
    time) that /handshake reports ok; return its PID."""
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        status = _handshake_proxy_status(project_id)
        pid = project_proxy_pid(project_id)
        if pid is not None:
            try:
                if _identity(pid) != dead and status == "ok":
                    return pid
            except psutil.NoSuchProcess:
                pass
        time.sleep(0.2)
    raise AssertionError(
        f"no healed iron-proxy for {project_id} within {timeout}s; "
        f"/handshake: {_handshake_proxy_status(project_id)!r}"
    )


@pytest.mark.timeout(420)
def test_daemon_heals_dead_iron_proxy(devm, workspace, sandbox_name, devm_path):
    secret_name = f"e2e_secret_{sandbox_name.replace('-', '_')}"
    secret_value = "s3kr3tv4l"
    token_form = f"__DEVM_SECRET_{secret_name}__"
    secret_env = f"DEVM_SECRET_{secret_name.upper()}"

    proc = subprocess.run(
        [devm.path, "secret", "set", secret_name],
        input=secret_value.encode() + b"\n",
        capture_output=True, timeout=15,
        cwd=str(workspace.path),
    )
    assert proc.returncode == 0, proc.stderr.decode()

    def assert_healed_with_secrets(pid: int) -> None:
        cfg = _iron_proxy_config(workspace.slug)
        assert cfg is not None and _has_secret_transform(cfg, secret_name), (
            f"the healed iron-proxy's config lacks the secrets transform; config={cfg}"
        )
        assert psutil.Process(pid).environ().get(secret_env) == secret_value, (
            f"the healed iron-proxy (pid {pid}) does not carry {secret_env}"
        )
        r = subprocess.run(
            [devm.path, "shell", "--", "bash", "-c", "echo $AUTH_TOKEN"],
            cwd=str(workspace.path), capture_output=True, timeout=60,
        )
        assert r.returncode == 0, f"env check failed:\n{r.stderr.decode()}"
        assert r.stdout.decode().strip() == token_form
        allowed = devm_exec_with_retry(
            devm.path,
            ["curl", "-sf", "-o", "/dev/null", "-w", "%{http_code}",
             "--max-time", "15", "https://api.github.com/octocat"],
            cwd=str(workspace.path), timeout=60,
        )
        assert allowed.returncode == 0 and allowed.stdout.decode().strip() == "200", (
            f"expected 200 through the healed iron-proxy; got {allowed.stdout!r} "
            f"(stderr={allowed.stderr.decode()!r})"
        )
        status = subprocess.run([devm.path, "status"], cwd=str(workspace.path),
                                capture_output=True, timeout=30)
        assert "iron-proxy: ok" in status.stdout.decode(), status.stdout.decode()

    try:
        workspace.devm_yaml_path.write_text(textwrap.dedent(f"""\
            project:
              name: {workspace.vm_name}
            env:
              AUTH_TOKEN: !secret {secret_name}
            network:
              allow:
              - host: api.github.com
                secrets:
                - {secret_name}
        """))
        devm.approve()
        r = subprocess.run(
            [devm.path, "start"],
            cwd=str(workspace.path), capture_output=True, timeout=300,
        )
        assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"
        pid_before = project_proxy_pid(workspace.slug)
        assert pid_before is not None

        # Cross the adoption seam; an adopted-but-alive proxy is not churned.
        r = subprocess.run([devm_path, "service", "restart"], capture_output=True, timeout=90)
        assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"
        assert project_proxy_pid(workspace.slug) == pid_before, (
            "adoption churned a still-alive iron-proxy"
        )

        # A. The adopted iron-proxy dies: MISSING, then healed with secrets.
        dead = _identity(pid_before)
        kill_project_proxy(workspace.slug)
        # Reported missing within a second; the heal waits the
        # supervisor's 1 s restart delay first, so it cannot come sooner.
        deadline = time.monotonic() + 1.0
        while _handshake_proxy_status(workspace.slug) != "missing":
            assert time.monotonic() < deadline, "the dead iron-proxy was not reported missing within 1s"
            time.sleep(0.02)
        pid_a = _wait_healed(workspace.slug, dead)
        assert_healed_with_secrets(pid_a)

        # B. It dies while the daemon is down: the daemon's start heals it.
        stop_e2e_daemon()
        dead = _identity(pid_a)
        kill_project_proxy(workspace.slug)
        assert not project_proxy_running(workspace.slug)
        start_e2e_daemon()
        pid_b = _wait_healed(workspace.slug, dead)
        assert_healed_with_secrets(pid_b)
    finally:
        devm.secret_delete(secret_name)
