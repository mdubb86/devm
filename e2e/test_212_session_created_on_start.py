"""212: `devm start` creates exactly one mutagen sync session for the
project's primary repo, named `devm-<projectID>-<label>`.

SessionName (internal/mutagen/session_name.go) fixes this
shape. With no other `repos:`/`volumes:` entries, BuildEntities
produces exactly one SessionEntity (the primary), so the project's
sessions are that one and its config-sync session.
"""
# NOTE: mutagen setup runs before devm.sh's install() and startup(), over the tart exec transport
from __future__ import annotations
import subprocess

import pytest

from helpers.mutagen_e2e import CONFIG_SYNC_LABEL, entity_sessions, project_sessions, session_name

pytestmark = pytest.mark.devm


@pytest.mark.timeout(180)
def test_session_created_on_start(devm, workspace):
    workspace.write_devmyaml()  # default repos.main only
    label = workspace.bare_repo_label()

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    names = sorted(s["name"] for s in project_sessions(workspace.vm_name))
    expected = sorted(session_name(workspace.vm_name, e) for e in (label, CONFIG_SYNC_LABEL))
    assert names == expected, f"expected the sessions {expected!r}, got {names!r}"

    sessions = entity_sessions(workspace.vm_name, label)
    assert len(sessions) == 1, f"expected exactly one session for {label!r}, got {sessions}"
    # WaitForInitialSync fires before devm start returns, so the
    # session should be past initial-scan and into steady-state
    # watching.
    # Mutagen 0.19+ reports statuses in lowercase; earlier versions used
    # capitalized "Watching". Accept both forms.
    status = sessions[0]["status"]
    assert status.lower() in ("watching", "connected-beta", "connecting-beta"), (
        f"expected Watching-class status, got {status}"
    )
