"""Lifecycle helpers — shared shapes that drive devm CLI state transitions.

Extracted from per-test inline boilerplate. If a pattern is used by
three or more test files, it belongs here.
"""
from __future__ import annotations

import subprocess

from .direct import UnixSocketHTTP, socket_path
from . import slot
from .tart import TartSandbox
from .wait import wait_until

# pytest-timeout budget for a test whose setup is one cold start followed
# by a short body. A cold start takes 85-96 s on a loaded host, most of it
# the FirstBoot filestash ffmpeg apt install.
COLD_START_TEST_TIMEOUT = 180


def stop_and_wait_stopped(devm, sandbox_name: str, *, timeout: float = 15.0) -> None:
    """Run `devm stop` (failing on a non-zero exit) and wait up to
    `timeout` seconds for tart to report the sandbox 'stopped'."""
    devm.stop()
    state = TartSandbox(name=sandbox_name).wait_state("stopped", timeout=timeout)
    assert state == "stopped", (
        f"sandbox {sandbox_name} not stopped {timeout}s after `devm stop`; "
        f"tart reports {state!r}"
    )


def restart_e2e_daemon(timeout: float = 30.0) -> None:
    """`launchctl bootout` + `bootstrap` the e2e LaunchDaemon (sudo) and
    wait until the new daemon serves (wait_e2e_daemon_serving). A VM
    running before keeps running, but the new daemon does not supervise
    it: nothing starts it again when it stops."""
    stop_e2e_daemon(timeout=timeout)
    start_e2e_daemon(timeout=timeout)


def stop_e2e_daemon(timeout: float = 30.0) -> None:
    """`launchctl bootout` the e2e LaunchDaemon (sudo) and wait until
    launchd has removed the job. The processes it adopted (iron-proxies,
    the VMs) keep running."""
    r = subprocess.run(["sudo", "launchctl", "bootout", slot.LAUNCHD_TARGET_DAEMON], capture_output=True, timeout=30)
    # bootout can legitimately race with an already-exiting job; only
    # fail loud on an unexpected error shape.
    assert r.returncode == 0 or b"No such process" in r.stderr, (
        f"launchctl bootout {slot.LAUNCHD_TARGET_DAEMON} failed: {r.stderr.decode()!r}"
    )
    # bootout returns before launchd has removed the job; a bootstrap
    # before then fails with "Bootstrap failed: 5: Input/output error".
    wait_until(lambda: not _e2e_service_loaded(), f"launchd removed {slot.LAUNCHD_TARGET_DAEMON}", timeout=timeout)


def start_e2e_daemon(timeout: float = 30.0) -> None:
    """`launchctl bootstrap` the e2e LaunchDaemon (sudo) and wait until
    the daemon serves."""
    r = subprocess.run(["sudo", "launchctl", "bootstrap", "system", str(slot.LAUNCHD_PLIST_DAEMON)], capture_output=True, timeout=30)
    assert r.returncode == 0, f"launchctl bootstrap {str(slot.LAUNCHD_PLIST_DAEMON)} failed: {r.stderr.decode()!r}"
    wait_e2e_daemon_serving(timeout=timeout)


def _e2e_service_loaded() -> bool:
    """Whether launchd holds the e2e LaunchDaemon job."""
    r = subprocess.run(["launchctl", "print", slot.LAUNCHD_TARGET_DAEMON], capture_output=True, timeout=10)
    if r.returncode == 0:
        return True
    if b"Could not find service" in r.stderr:
        return False
    raise AssertionError(
        f"launchctl print {slot.LAUNCHD_TARGET_DAEMON} exited {r.returncode}: {r.stderr.decode()!r}"
    )


def _e2e_daemon_serving() -> bool:
    conn = UnixSocketHTTP(socket_path())
    try:
        conn.request("GET", "/health")
        status = conn.getresponse().status
    except (FileNotFoundError, ConnectionRefusedError):
        # No socket file yet, or a file a dead daemon left behind or a
        # new one has bound but not yet listens on.
        return False
    finally:
        conn.close()
    assert status == 200, f"devm-e2e daemon GET /health returned {status}"
    return True


def wait_e2e_daemon_serving(timeout: float = 30.0) -> None:
    """Wait until the e2e daemon answers GET /health on its socket: it
    serves only once its startup (mutagen, iron-proxy and softnet
    adoption) is done. Neither `devm status`, which exits 0 with the
    daemon unreachable, nor the socket file, which a killed daemon
    leaves behind and a new one binds before it listens, shows that. A
    caller that stopped the previous daemon waits for it to be gone
    first, so the answer can only come from the new one."""
    wait_until(_e2e_daemon_serving, "devm-e2e daemon serving on its socket", timeout=timeout)
