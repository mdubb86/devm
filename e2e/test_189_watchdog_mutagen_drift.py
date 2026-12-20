"""189: state watchdog respawns the mutagen daemon after an out-of-band kill.

The mutagen daemon is daemon-wide (not per-project). Kill its process,
verify the state watchdog notices within its tick and respawns it.
Also verifies the daemon log carries the drift-detection line.
"""
from __future__ import annotations

import os
import signal
import subprocess
from datetime import datetime, timezone

import pytest

from helpers import wait
from helpers.daemon_log import daemon_log_matching, daemon_log_msgs
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


_MUTAGEN_LOCK = str(RUNTIME_DIR / "mutagen" / "data" / "daemon" / "daemon.lock")


def _mutagen_daemon_pid() -> int | None:
    # ps identifies BOTH the prod and e2e mutagen daemons as
    # `mutagen daemon run` — they differ only by MUTAGEN_DATA_DIRECTORY,
    # invisible to ps. The lock file uniquely identifies the e2e daemon,
    # so lsof on it returns the right pid regardless of what other
    # mutagen processes exist. Same pattern as test_202.
    r = subprocess.run(["lsof", "-t", _MUTAGEN_LOCK], capture_output=True, text=True, timeout=10)
    if r.returncode != 0:
        return None
    pid = r.stdout.strip().split("\n")[0]
    return int(pid) if pid else None


@pytest.mark.timeout(600)
def test_watchdog_respawns_mutagen_daemon(devm, workspace):
    workspace.write_devmyaml()
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, r.stderr.decode()
    pid = _mutagen_daemon_pid()
    assert pid is not None, "mutagen daemon should be running"
    # The log builds up across runs: only what this kill causes counts.
    t0 = datetime.now(timezone.utc)

    os.kill(pid, signal.SIGKILL)

    def gone() -> bool:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            return True
        return False
    wait.wait_until(gone, f"mutagen daemon pid {pid} to die after SIGKILL", timeout=10)

    respawned: list[int] = []

    def respawned_pid() -> bool:
        new_pid = _mutagen_daemon_pid()
        if new_pid is not None and new_pid != pid:
            respawned.append(new_pid)
            return True
        return False
    wait.wait_until(respawned_pid, "the watchdog to respawn the mutagen daemon", timeout=90)

    # The watchdog logs the drift once its repair returns, which can be
    # after the new daemon is already visible.
    drift: list[dict] = []

    def drift_logged() -> bool:
        drift[:] = daemon_log_matching(devm.path, t0, "watchdog: drift on mutagen")
        return bool(drift)
    try:
        wait.wait_until(drift_logged, "the watchdog to log the mutagen drift", timeout=30, interval=0.5)
    except AssertionError:
        msgs = daemon_log_msgs(devm.path, t0)
        raise AssertionError(
            "expected watchdog drift log for mutagen after the kill; last 30 lines since:\n"
            + "\n".join(msgs[-30:])
        ) from None
    assert all(r["level"] == "WARN" for r in drift), drift
