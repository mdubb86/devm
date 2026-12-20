"""Silent-stall detection: corrupt a running project's mutagen sessions
out-of-band and prove the daemon's health signal catches it.

Covers the end-to-end wiring the unit tests cannot: the real mutagen
0.18.1 binary rendering `.Conflicts` through the template, the
monitor subscriber parsing the three-field line, the expected-vs-actual
pass firing on missing sessions, and the HaltedOnRoot* branches reaching
the state cache and surfacing in `devm status --json`.

Scenarios:
  A. Out-of-band terminate: `mutagen sync terminate` on a volume
     session while the project is running. Missing-pass must flip that
     label to {dead, "missing"}.
  B. Mac mirror directory removed from underneath mutagen. Mutagen
     settles on HaltedOnRootDeletion (or similar); the denylist maps
     it to dead with the matching reason.

Not covered here (follow-up):
  - Induced .Conflicts > 0 (needs synchronized Mac/guest writes to
    the same path; flaky as a one-shot test).
  - Daemon death / respawn path (covered by separate contract tests).
"""
from __future__ import annotations

import json
import shutil
import subprocess
import time

import pytest

from helpers.mutagen_e2e import (
    entity_sessions, mirror_path, mutagen_bin, mutagen_data_dir,
)

pytestmark = pytest.mark.devm


def _mutagen_terminate(session_id: str) -> None:
    subprocess.run(
        [str(mutagen_bin()), "sync", "terminate", session_id],
        capture_output=True, text=True, timeout=15,
        env={"MUTAGEN_DATA_DIRECTORY": str(mutagen_data_dir())},
        check=True,
    )


def _status_json(devm) -> dict:
    r = devm.status(json_out=True, timeout=30)
    return json.loads(r.stdout.decode())


def _project_row(status: dict, project: str) -> dict:
    """Pluck the project row from `devm status --json`. The outer shape
    is single-project: {daemon, health, project?}. The nested project
    object carries the sandbox name as `sandbox`."""
    p = status.get("project")
    if p is None:
        raise AssertionError(
            f"no 'project' key in status --json; top-level keys = "
            f"{sorted(status.keys())!r}"
        )
    if p.get("sandbox") != project:
        raise AssertionError(
            f"project mismatch: expected sandbox={project!r}, "
            f"got {p.get('sandbox')!r}"
        )
    return p


def _wait_for_session_state(
    devm, project: str, label: str, expected_state: str,
    *, timeout: float = 10.0, expected_reason: str | None = None,
) -> dict:
    """Poll `devm status --json` for up to `timeout` seconds waiting for
    project[label] to reach expected_state. Returns the session dict.
    Monitor tick cadence is ~1-1.5s, so 10s covers ~7 ticks."""
    deadline = time.time() + timeout
    last_seen: dict = {}
    while time.time() < deadline:
        row = _project_row(_status_json(devm), project)
        mh = row.get("mutagen_health") or {}
        sessions = mh.get("sessions") or {}
        last_seen = sessions.get(label) or {}
        if last_seen.get("state") == expected_state:
            if expected_reason is None or last_seen.get("reason") == expected_reason:
                return last_seen
        time.sleep(0.5)
    pytest.fail(
        f"timed out waiting for project={project} session={label} "
        f"state={expected_state}"
        f"{f' reason={expected_reason}' if expected_reason else ''}; "
        f"last observed {last_seen!r}"
    )


@pytest.mark.timeout(600)
@pytest.mark.slow
def test_mutagen_silent_stall_detection(devm, workspace, sandbox_name):
    workspace.write_devmyaml(volumes={"scratch": "/var/lib/scratch"})
    devm.approve()

    # Cold-start the project so both the primary repo session and the
    # scratch volume session exist, plus config-sync.
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    # Baseline: every expected session should land ok. mutagen_health
    # may be present with state=ok, or (if the aggregate rolls up
    # cleanly) carry no "hint" key.
    baseline = _project_row(_status_json(devm), sandbox_name)
    mh = baseline.get("mutagen_health") or {}
    assert mh.get("state") in (None, "ok"), (
        f"expected mutagen_health absent or ok at baseline; got {mh!r}"
    )

    # --- Scenario A: terminate the scratch session out-of-band ---
    rows = entity_sessions(sandbox_name, "scratch")
    assert len(rows) == 1, f"expected exactly one scratch session, got {rows}"
    _mutagen_terminate(rows[0]["identifier"])

    sess = _wait_for_session_state(
        devm, sandbox_name, "scratch", "dead",
        expected_reason="missing", timeout=15.0,
    )
    assert sess["state"] == "dead" and sess["reason"] == "missing", (
        f"expected scratch={{dead,missing}}; got {sess!r}"
    )

    # The project aggregate should also roll up to dead with a hint.
    row = _project_row(_status_json(devm), sandbox_name)
    mh = row.get("mutagen_health") or {}
    assert mh.get("state") == "dead", f"aggregate should be dead; got {mh!r}"
    assert "devm start" in (mh.get("hint") or ""), (
        f"dead hint should mention `devm start`; got {mh.get('hint')!r}"
    )

    # --- Scenario B: rm the primary repo's Mac mirror dir ---
    primary_label = workspace.bare_repo_label()
    mirror = mirror_path(sandbox_name, primary_label)
    assert mirror.exists(), f"primary mirror missing before test: {mirror}"
    shutil.rmtree(mirror)

    # Mutagen's scanner notices the root vanishing and flips the
    # session to HaltedOnRootDeletion (or one of the HaltedOnRoot*
    # variants). The denylist maps each HaltedOnRoot* to dead with
    # the status as the reason verbatim.
    sess = _wait_for_session_state(
        devm, sandbox_name, primary_label, "dead",
        timeout=30.0,  # scanner cadence is slower than the monitor tick
    )
    assert sess["state"] == "dead", f"expected dead, got {sess!r}"
    assert sess["reason"].startswith("HaltedOnRoot"), (
        f"expected HaltedOnRoot* reason verbatim; got {sess['reason']!r}"
    )
