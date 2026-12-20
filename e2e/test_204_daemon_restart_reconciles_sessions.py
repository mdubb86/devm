"""204: mutagen sessions survive a devm-e2e daemon bootout+bootstrap.

The devm daemon's startup (AdoptMutagenDaemon) stops the running
mutagen daemon and spawns a fresh one. Mutagen's own session database
lives on disk under MUTAGEN_DATA_DIRECTORY, independent of any
particular daemon process: a freshly spawned mutagen daemon pointed at
the same data dir reads the same sessions back.

This pins that a full `launchctl bootout` + `launchctl bootstrap` of
the e2e LaunchDaemon (a stronger action than `devm service restart`,
which does the same thing internally but leaves no window where NO
daemon is registered) still ends with the same mutagen session
identifiers present afterward.

Mutates the shared e2e daemon's launchd registration -> `install`
marker (single-process phase, `just e2e-install`).
"""
# NOTE: mutagen setup runs before devm.sh's install() and startup(), over the tart exec transport
from __future__ import annotations
import subprocess

import pytest

from helpers.lifecycle import restart_e2e_daemon
from helpers.mutagen_e2e import project_sessions

pytestmark = pytest.mark.install


@pytest.mark.timeout(240)
def test_daemon_restart_reconciles_sessions(devm, workspace):
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    before = project_sessions(workspace.vm_name)
    assert len(before) >= 1, f"expected at least one session for {workspace.vm_name!r}, got {before}"
    ids_before = sorted(s["identifier"] for s in before)

    restart_e2e_daemon()

    after = project_sessions(workspace.vm_name)
    ids_after = sorted(s["identifier"] for s in after)
    assert ids_after == ids_before, (
        f"mutagen session identifiers changed across daemon bootout+bootstrap: "
        f"before={ids_before} after={ids_after}"
    )
