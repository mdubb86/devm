"""134: an adopted iron-proxy's death shows as MISSING at once, until the
daemon runs it again.

The scenario that fooled `devm status` on buzztrack (2026-07-31):
iron-proxy was adopted after a daemon restart, then died, and status
kept reporting `iron-proxy: ok`. Status reads the daemon's state cache
(/handshake). The supervisor watches every adopted process for exit; the
daemon records the iron-proxy missing at once and, after the
supervisor's restart delay, heals it
(docs/superpowers/specs/2026-11-23-daemon-heals-iron-proxy-design.md).

Sequence: cold-start → devm service restart (iron-proxy now adopted) →
SIGKILL shim + iron-proxy → poll /handshake (what status renders; fast
enough to see the restart delay), then ps → assert:
  - MISSING within a second of the kill, and never `ok` while no
    iron-proxy runs (the lie);
  - then a new iron-proxy, a different process from the killed ones (PID
    and start time), and `devm status` reports `iron-proxy: ok`.
"""
from __future__ import annotations

import json
import os
import signal
import subprocess
import time

import psutil
import pytest

from helpers.direct import UnixSocketHTTP, socket_path

pytestmark = pytest.mark.devm


def _iron_proxy_pids_for(project_id: str) -> list[int]:
    """Return all PIDs (shim + child) matching this project's iron-proxy."""
    r = subprocess.run(
        ["ps", "-axo", "pid=,command="],
        capture_output=True, text=True, check=True,
    )
    needle = f"/iron-proxy/{project_id}.yaml"
    pids: list[int] = []
    for line in r.stdout.splitlines():
        if needle in line:
            pids.append(int(line.strip().split(None, 1)[0]))
    return pids


def _iron_proxy_child_pid(project_id: str) -> int | None:
    """PID of the iron-proxy child (not the shim). Same as test_44's helper
    but explicit about skipping the shim entry."""
    r = subprocess.run(
        ["ps", "-axo", "pid=,command="],
        capture_output=True, text=True, check=True,
    )
    needle = f"/iron-proxy/{project_id}.yaml"
    for line in r.stdout.splitlines():
        if needle in line and "devm-setsid-shim" not in line:
            return int(line.strip().split(None, 1)[0])
    return None


def _status_iron_proxy_line(devm_path: str, workspace_path: str) -> str:
    """Run `devm status` in the project workspace, return the iron-proxy line.

    `devm status` uses non-zero exit codes as semantic signals (e.g. rc=4
    for a MISSING iron-proxy is expected and CORRECT — the whole point of
    this test is to observe that state). Parse the output regardless of
    exit code. Missing iron-proxy line in output signals daemon
    unreachability — the caller's polling logic surfaces that.
    """
    r = subprocess.run(
        [devm_path, "status"],
        cwd=workspace_path, capture_output=True, timeout=30, check=False,
    )
    for line in r.stdout.decode().splitlines():
        if "iron-proxy:" in line:
            return line.strip()
    return ""


def _handshake_proxy_status(project_id: str) -> str:
    """The iron-proxy status the daemon's /handshake reports for the
    project — what `devm status` renders — or "" when it has none."""
    conn = UnixSocketHTTP(socket_path())
    try:
        conn.request("GET", f"/handshake?name={project_id}")
        resp = conn.getresponse()
        assert resp.status == 200, f"GET /handshake returned {resp.status}"
        body = json.loads(resp.read())
    finally:
        conn.close()
    return (body.get("proxy") or {}).get("status", "")


@pytest.mark.timeout(600)
@pytest.mark.slow
def test_devm_status_reflects_adopted_iron_proxy_death(
    devm, workspace, sandbox_name,
):
    workspace.write_devmyaml(
        no_repo=True,
        services={"sleep": {"exec": ["/bin/sleep", "infinity"], "restart": "always"}},
        network={"allow": ["httpbin.org"]},
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  true\n"
        "}\n"
    )

    # 1. Cold-start.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    pid_before = _iron_proxy_child_pid(workspace.slug)
    assert pid_before is not None, "iron-proxy should be running after cold-start"

    # 2. Service restart — iron-proxy now adopted.
    r = subprocess.run(
        [devm.path, "service", "restart"],
        capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"
    pid_after_restart = _iron_proxy_child_pid(workspace.slug)
    assert pid_after_restart == pid_before, (
        f"iron-proxy PID changed across service restart: "
        f"{pid_before} → {pid_after_restart}. Adoption failed; "
        f"cannot exercise adopted-supervisor status path."
    )

    # 3. Kill iron-proxy AND its shim.
    pids_to_kill = _iron_proxy_pids_for(workspace.slug)
    assert len(pids_to_kill) >= 2, (
        f"expected both shim + iron-proxy PIDs, got {pids_to_kill}"
    )
    killed = {pid: psutil.Process(pid).create_time() for pid in pids_to_kill}
    for pid in pids_to_kill:
        os.kill(pid, signal.SIGKILL)
    killed_at = time.monotonic()

    # 4. Poll /handshake and pgrep until a new iron-proxy runs and the
    # daemon reports it ok. The killed processes' PIDs, reused by
    # another process, are not a new iron-proxy: compare start times.
    def new_proxies() -> list[int]:
        out = []
        for pid in _iron_proxy_pids_for(workspace.slug):
            try:
                if killed.get(pid) != psutil.Process(pid).create_time():
                    out.append(pid)
            except psutil.NoSuchProcess:
                pass
        return out

    saw_missing = False
    lie = ""
    respawned: list[int] = []
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        # /handshake first, then ps: a respawn landing between the two
        # reads then shows as missing-and-alive, never as ok-and-dead, so
        # ok with none alive is a real lie.
        status = _handshake_proxy_status(workspace.slug)
        alive = new_proxies()
        # The daemon learns of the exit from the kernel within
        # milliseconds; a second is far past that, and far short of the
        # watchdog's 60 s pass.
        if not alive and status == "ok" and (saw_missing or time.monotonic() - killed_at > 1.0):
            lie = lie or (
                f"/handshake says ok {time.monotonic() - killed_at:.2f}s after the "
                f"iron-proxy was killed, with none running"
            )
        if not alive and status == "missing":
            saw_missing = True
        if alive and status == "ok":
            respawned = alive
            break
        time.sleep(0.05)

    assert not lie, (
        f"devm status LIED: the daemon reported iron-proxy ok while none ran: {lie}"
    )
    assert saw_missing, "the dead adopted iron-proxy was never reported missing"
    assert respawned, (
        f"the adopted iron-proxy was not run again within 60s; "
        f"/handshake: {_handshake_proxy_status(workspace.slug)!r}"
    )
    assert "iron-proxy: ok" in _status_iron_proxy_line(devm.path, str(workspace.path))
