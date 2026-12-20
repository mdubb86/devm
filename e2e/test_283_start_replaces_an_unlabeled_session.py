"""283: `devm start` replaces a session an earlier devm made without
labels: the config session of before its rename, devm-config-<p>.

The test makes that session by hand while the VM runs, then restarts
the daemon and stops the VM with `tart stop`, the state a project is in
when devm was upgraded under it and the VM later stopped outside devm
(284 covers a `devm stop`). The session is then paused if the watchdog
saw the VM stopped, or still unpaused and waiting out mutagen's
reconnect interval. The next `devm start` (SetupVolumesPhase's
retireUnlabeledSessions) resumes it, which reconnects it, waits until it
is synchronizing, flushes it, terminates it, and every session the
project is left with carries the devm-project label.

Restarts the shared e2e daemon -> `install` marker (`just e2e-install`).
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.lifecycle import restart_e2e_daemon
from helpers.mutagen_e2e import CONFIG_SYNC_LABEL, entity_sessions, sync_create, sync_list

pytestmark = pytest.mark.install


@pytest.mark.timeout(600)
def test_start_replaces_an_unlabeled_session(devm, workspace):
    workspace.write_devmyaml()  # default repos.main only
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    legacy = f"devm-config-{workspace.vm_name}"
    r = sync_create(legacy, str(workspace.path), f"devm@devm-{workspace.vm_name}:/home/devm",
                    "--ignore", "*", "--ignore", "!devm.yaml")
    assert r.returncode == 0, f"creating the unlabeled session failed:\n{r.stderr}"
    assert [s for s in sync_list() if s["name"] == legacy], "the unlabeled session must exist"

    restart_e2e_daemon()
    r = subprocess.run(["tart", "stop", workspace.vm_name], capture_output=True, timeout=60)
    assert r.returncode == 0, f"tart stop failed:\n{r.stderr.decode()}"
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    assert not [s for s in sync_list() if s["name"] == legacy], "the unlabeled session must be gone"
    sessions = entity_sessions(workspace.vm_name, CONFIG_SYNC_LABEL)
    assert len(sessions) == 1, f"the labelled config session must exist: {sessions}"
