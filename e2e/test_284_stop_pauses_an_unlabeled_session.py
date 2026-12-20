"""284: `devm stop` pauses a session an earlier devm made without
labels, and the next `devm start` replaces it with a labelled one.

The test makes such a session by hand while the VM runs: the
devm-config-<p> config session of before the rename, which a project
running when devm was upgraded still has. `devm stop` (StopPhase) finds
it by its guest, flushes it and pauses it, as it does the labelled
sessions, keeping its sync history. A second `devm stop` leaves it
paused. The next `devm start` resumes, flushes and terminates it, and
the project is left with labelled sessions only.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.mutagen_e2e import CONFIG_SYNC_LABEL, entity_sessions, sync_create, sync_list

pytestmark = pytest.mark.devm


def _legacy(name: str) -> list[dict]:
    return [s for s in sync_list() if s["name"] == name]


@pytest.mark.timeout(600)
def test_stop_pauses_an_unlabeled_session(devm, workspace):
    workspace.write_devmyaml()  # default repos.main only
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    legacy = f"devm-config-{workspace.vm_name}"
    r = sync_create(legacy, str(workspace.path), f"devm@devm-{workspace.vm_name}:/home/devm",
                    "--ignore", "*", "--ignore", "!devm.yaml")
    assert r.returncode == 0, f"creating the unlabeled session failed:\n{r.stderr}"

    for attempt in ("stop", "repeated stop"):
        r = subprocess.run([devm.path, "stop"], cwd=str(workspace.path),
                           capture_output=True, timeout=120)
        assert r.returncode == 0, f"devm {attempt} failed:\n{r.stderr.decode()}"
        rows = _legacy(legacy)
        assert len(rows) == 1 and rows[0]["paused"] is True, (
            f"after the {attempt}, the unlabeled session must exist and be paused: {rows}"
        )

    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"
    assert not _legacy(legacy), "devm start must replace the unlabeled session"
    sessions = entity_sessions(workspace.vm_name, CONFIG_SYNC_LABEL)
    assert len(sessions) == 1, f"the labelled config session must exist: {sessions}"
