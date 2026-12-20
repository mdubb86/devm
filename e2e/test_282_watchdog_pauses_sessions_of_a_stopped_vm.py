"""282: the watchdog pauses the mutagen sessions of a VM that stopped
with nothing to start it again, and a `devm start` resumes them.

A daemon restart leaves the running VM unsupervised (the new daemon
does not re-supervise it), so after a `tart stop` it stays stopped and
its sessions stay unpaused and redialing. (A supervised VM is started
again after a stop like that, and its sessions are left alone.) The
mutagen-sessions watchdog check
(internal/host/watchdog_check_mutagen_sessions.go) sees the VM
stopped in `tart list`, unsupervised, and pauses them within two
watchdog intervals (60s each). The next `devm start` resumes the same
sessions.

Restarts the shared e2e daemon -> `install` marker (`just e2e-install`).
"""
from __future__ import annotations

import subprocess
import time

import pytest

from helpers.lifecycle import restart_e2e_daemon
from helpers.mutagen_e2e import project_sessions

pytestmark = pytest.mark.install


@pytest.mark.timeout(720)
def test_watchdog_pauses_sessions_of_a_stopped_vm(devm, workspace):
    workspace.write_devmyaml()  # default repos.main only
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"
    before = project_sessions(workspace.vm_name)
    assert before, "devm start must create the project's sessions"
    assert not any(s["paused"] for s in before), f"sessions start unpaused: {before}"

    restart_e2e_daemon()
    r = subprocess.run(["tart", "stop", workspace.vm_name], capture_output=True, timeout=60)
    assert r.returncode == 0, f"tart stop failed:\n{r.stderr.decode()}"

    deadline = time.monotonic() + 150
    sessions = project_sessions(workspace.vm_name)
    while not all(s["paused"] for s in sessions) and time.monotonic() < deadline:
        time.sleep(5)
        sessions = project_sessions(workspace.vm_name)
    assert all(s["paused"] for s in sessions), (
        f"the watchdog left the stopped VM's sessions unpaused: "
        f"{[(s['name'], s['paused']) for s in sessions]}"
    )
    assert {s["identifier"] for s in sessions} == {s["identifier"] for s in before}, (
        "the watchdog pauses the sessions; it does not end them"
    )

    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start after tart stop failed:\n{r.stderr.decode()}"
    after = project_sessions(workspace.vm_name)
    assert {s["identifier"] for s in after} == {s["identifier"] for s in before}
    assert not any(s["paused"] for s in after), f"devm start must resume them: {after}"
