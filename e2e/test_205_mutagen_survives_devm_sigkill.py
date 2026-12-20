"""205: mutagen sessions restore after a SIGKILL of the devm-e2e daemon.

Unlike test_204 (a deliberate bootout+bootstrap), this reproduces the
ungraceful case: SIGKILL the devm-e2e daemon PID directly. The
LaunchDaemon plist has KeepAlive=true, so launchd relaunches it
automatically with no explicit action from this test. The mutagen
daemon, detached in its own session, outlives the SIGKILL; the new
devm-e2e daemon's startup path (AdoptMutagenDaemon) stops it and
spawns a fresh one against the SAME MUTAGEN_DATA_DIRECTORY, which
restores the prior session set from its on-disk database.

Marked `install`: SIGKILLing the shared e2e daemon and waiting on
launchd's relaunch is disruptive to any other test sharing the
daemon mid-run, same class of risk as test_204's launchctl dance.
"""
from __future__ import annotations
import os
import signal
import subprocess
import time

import pytest

from helpers.lifecycle import wait_e2e_daemon_serving
from helpers.mutagen_e2e import project_sessions

pytestmark = pytest.mark.install


def _daemon_pid(devm_path: str) -> int | None:
    r = subprocess.run(["pgrep", "-f", f"{devm_path} serve"], capture_output=True, text=True)
    if r.returncode != 0:
        return None
    lines = r.stdout.strip().split()
    return int(lines[0]) if lines else None


@pytest.mark.timeout(180)
def test_mutagen_survives_devm_sigkill(devm, devm_path, workspace):
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    before = project_sessions(workspace.vm_name)
    assert len(before) >= 1, f"expected at least one session for {workspace.vm_name!r}, got {before}"
    ids_before = sorted(s["identifier"] for s in before)

    pid = _daemon_pid(devm_path)
    assert pid is not None, "devm-e2e daemon PID not found via pgrep"

    os.kill(pid, signal.SIGKILL)

    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        try:
            os.kill(pid, 0)
        except ProcessLookupError:
            break
        time.sleep(0.2)
    else:
        pytest.fail(f"daemon (pid {pid}) still alive 10s after SIGKILL")

    wait_e2e_daemon_serving()

    deadline = time.monotonic() + 10
    after: list[dict] = []
    while time.monotonic() < deadline:
        after = project_sessions(workspace.vm_name)
        if sorted(s["identifier"] for s in after) == ids_before:
            break
        time.sleep(0.5)

    ids_after = sorted(s["identifier"] for s in after)
    assert ids_after == ids_before, (
        f"mutagen sessions did not restore within 10s of the devm-e2e daemon's "
        f"relaunch: before={ids_before} after={ids_after}"
    )
