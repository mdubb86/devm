"""281: the watchdog ends the mutagen sessions of a VM deleted outside
`devm teardown`.

A daemon restart leaves the running VM unsupervised, so `tart stop`
and `tart delete` remove it for good (a supervised VM would be started
again after the stop). The mutagen-sessions watchdog check
(internal/host/watchdog_check_mutagen_sessions.go) finds the
project's sessions by their devm-project label, sees no VM in `tart
list`, and terminates them within two watchdog intervals (60s each).

Restarts the shared e2e daemon -> `install` marker (`just e2e-install`).
"""
from __future__ import annotations

import subprocess
import time

import pytest

from helpers.lifecycle import restart_e2e_daemon
from helpers.mutagen_e2e import project_sessions

pytestmark = pytest.mark.install


@pytest.mark.timeout(600)
def test_watchdog_ends_sessions_of_a_deleted_vm(devm, workspace):
    workspace.write_devmyaml()  # default repos.main only
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"
    assert project_sessions(workspace.vm_name), "devm start must create the project's sessions"

    restart_e2e_daemon()
    for argv in (["tart", "stop", workspace.vm_name], ["tart", "delete", workspace.vm_name]):
        r = subprocess.run(argv, capture_output=True, timeout=60)
        assert r.returncode == 0, f"{' '.join(argv)} failed:\n{r.stderr.decode()}"

    deadline = time.monotonic() + 150
    sessions = project_sessions(workspace.vm_name)
    while sessions and time.monotonic() < deadline:
        time.sleep(5)
        sessions = project_sessions(workspace.vm_name)
    assert not sessions, f"the watchdog left the deleted VM's sessions: {[s['name'] for s in sessions]}"
