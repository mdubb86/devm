"""Tear down an e2e project and prove it left nothing behind.

`devm teardown` removes a project's VM, daemon state file, iron-proxy
and mutagen sessions. It keeps the rest on purpose, as user data in a
real install: the volume mirrors, secrets and jump key
(internal/host/host_stop.go: destroyProjectSteps), the folder
record, released but kept (internal/host/folder_binding.go), and
its iron-proxy log store. For an e2e project they are debris, so once a
teardown leaves no residue `teardown_project` removes them. A project's
log store is registered as evidence from the start (register_project)
and only a passing test removes it (conftest.py:
pytest_runtest_teardown calls settle_project_logs); the VM's lines are
in the daemon's store, which every project shares and no test removes.
run.sh's end-of-run sweep (e2e/scripts/sweep.sh: _e2e_slot_leftovers)
reports whatever survives as leaked: a project torn down without this
helper.
"""
from __future__ import annotations

import fcntl
import json
import os
import re
import shutil
import stat
import subprocess
from pathlib import Path

from . import mutagen_e2e, registry, slot, wait
from .pool import state_file_path

# Projects torn down cleanly in the running test whose log stores wait
# for its outcome.
_logs_awaiting_outcome: list[str] = []
# Every project the running test registered.
_registered_this_test: list[str] = []


class ProjectTeardownError(RuntimeError):
    """`devm teardown` left part of the project behind, or the check for
    what it left could not run."""

    def __init__(self, project_id: str, td: subprocess.CompletedProcess, left: str):
        self.project_id = project_id
        self.td = td
        self.left = left
        super().__init__(
            f"`devm teardown --yes` exited {td.returncode} for {project_id} "
            f"and it left: {left}\nstdout:\n{td.stdout}\nstderr:\n{td.stderr}"
        )


def project_residue(project_id: str) -> list[str]:
    """What a project still has running or recorded: its tart VM, its
    daemon state file, its iron-proxy process, its mutagen sessions in the
    e2e daemon. Empty means nothing was left behind."""
    residue = []
    r = subprocess.run(
        ["tart", "list", "--format=json"],
        capture_output=True, text=True, timeout=10, check=True,
    )
    if any(e["Name"] == project_id for e in json.loads(r.stdout)):
        residue.append(f"tart VM {project_id}")
    if state_file_path(project_id).exists():
        residue.append(f"state file {state_file_path(project_id)}")
    p = subprocess.run(
        ["pgrep", "-f", f"{re.escape(str(slot.RUNTIME_DIR))}/iron-proxy/{re.escape(project_id)}\\.yaml( |$)"],
        capture_output=True, text=True, timeout=10, check=False,
    )
    if p.returncode not in (0, 1):
        raise RuntimeError(f"pgrep failed (rc={p.returncode}): {p.stderr}")
    if p.returncode == 0:
        residue.append(f"iron-proxy pid(s) {p.stdout.split()}")
    sessions = [row["name"] for row in mutagen_e2e.project_sessions(project_id)]
    if sessions:
        residue.append(f"mutagen session(s) {sessions}")
    return residue


def kept_paths(project_id: str) -> list[Path]:
    """The per-project paths `devm teardown` keeps: the volume mirror dir
    (internal/host/volumes.go), the secret store dir and the jump
    key pair, all from slot (tools/e2e-slot)."""
    return [
        slot.RUNTIME_DIR / project_id,
        slot.project_secrets_dir(project_id),
        *slot.jump_key_paths(project_id),
    ]


def log_store(project_id: str) -> Path:
    """The project's iron-proxy log store (slot.project_log_store)."""
    return slot.project_log_store(project_id)


# How long `devm teardown` gets: a test's workspace project, and a
# helpers.e2e_project (ssh_mac_jump.py), which tears down a VM it
# reached over ssh.
WORKSPACE_TEARDOWN_TIMEOUT = 60
E2E_PROJECT_TEARDOWN_TIMEOUT = 120
# project_residue's checks: tart list, pgrep, the mutagen session list.
RESIDUE_CHECK_BOUND = 10 + 10 + mutagen_e2e.SYNC_LIST_TIMEOUT


class FolderRecordsLockError(RuntimeError):
    """The folder records' lock was not free within RECORDS_LOCK_TIMEOUT."""


# How long a teardown waits for the folder records' lock.
RECORDS_LOCK_TIMEOUT = 30.0


def _try_flock(f) -> bool:
    try:
        fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError:
        return False
    return True


def _remove_folder_records(project_id: str) -> None:
    """Remove every folder record naming project_id, under the records'
    flock, which the daemon and the devm CLI take to read or write them
    (folder_binding.go: lockFolderRecords)."""
    d = slot.FOLDER_RECORDS_DIR
    if not d.is_dir():
        return
    with open(d / ".lock", "a") as lock:
        # Bounded as the sweep bounds it (`lockf -t 30`): a daemon stuck
        # holding the lock fails this teardown, naming it, instead of
        # hanging the fixture until pytest's timeout.
        try:
            wait.wait_until(lambda: _try_flock(lock), f"the folder records' lock {d / '.lock'}",
                            timeout=RECORDS_LOCK_TIMEOUT)
        except AssertionError as e:
            raise FolderRecordsLockError(str(e)) from e
        for rec in sorted(d.glob("*.json")):
            if json.loads(rec.read_text())["project"] == project_id:
                rec.unlink()


def check_project_id(project_id: str) -> None:
    """Refuse any id but an e2e project's (slot.PROJECT_ID), so no id can
    name a path outside the e2e slot."""
    if not slot.PROJECT_ID.fullmatch(project_id):
        raise ValueError(f"refusing non-e2e project id {project_id!r}")
    root = slot.RUNTIME_DIR.resolve()
    for path in kept_paths(project_id):
        parent = path.parent.resolve()
        if parent != root and root not in parent.parents:
            raise ValueError(
                f"refusing project id {project_id!r}: {path} is outside {root}"
            )


def _rmtree(path: Path) -> None:
    """rmtree that, refused for permission (a read-only Go module cache in
    a volume mirror), gives the owner full access to every dir in the
    tree and tries once more. Any other error, or a second refusal,
    raises."""
    try:
        shutil.rmtree(path)
    except PermissionError:
        _chmod_dir(path)

        def fail(e: OSError) -> None:
            raise e

        # Top-down, so each dir is opened up before it is listed.
        for root, dirs, _ in os.walk(path, onerror=fail):
            for d in dirs:
                sub = os.path.join(root, d)
                if not os.path.islink(sub):
                    _chmod_dir(sub)
        shutil.rmtree(path)


def _chmod_dir(d: str | Path) -> None:
    os.chmod(d, os.stat(d).st_mode | stat.S_IRWXU)


def remove_kept_paths(project_id: str) -> None:
    """Remove what `devm teardown` keeps for an e2e project, except its
    log store (settle_project_logs)."""
    check_project_id(project_id)
    for path in kept_paths(project_id):
        if path.is_dir() and not path.is_symlink():
            _rmtree(path)
        else:
            path.unlink(missing_ok=True)
    _remove_folder_records(project_id)


def register_project(project_id: str) -> None:
    """Register a project before anything of it exists: its log store
    counts as evidence, which the end-of-run sweep leaves in place, until
    a passing test's settle_project_logs removes it. Every path that never
    gets there (an interrupt, a teardown that failed or timed out, a VM
    the sweep force-deleted) keeps it."""
    check_project_id(project_id)
    registry.append("evidence", project_id)
    if project_id not in _registered_this_test:
        _registered_this_test.append(project_id)


def settle_project_logs(*, test_passed: bool) -> None:
    """Settle the running test's projects. A pass removes the log stores
    of those it tore down cleanly, then drops every one's evidence entry,
    so a project the test tore down without the helper has its store
    reported as leaked by the end-of-run sweep. Anything else leaves
    both."""
    torn_down = list(_logs_awaiting_outcome)
    registered = list(_registered_this_test)
    _logs_awaiting_outcome.clear()
    _registered_this_test.clear()
    if not test_passed:
        return
    for project_id in torn_down:
        store = log_store(project_id)
        # A project whose iron-proxy never started has no store. rmtree
        # refuses a symlink or a file, so neither is followed or taken
        # for a store.
        if store.exists() or store.is_symlink():
            shutil.rmtree(store)
    for project_id in dict.fromkeys(torn_down + registered):
        registry.remove("evidence", project_id)


def teardown_project(
    devm_path: str, cwd: str | Path, project_id: str, *, timeout: float,
) -> subprocess.CompletedProcess:
    """Run `devm teardown --yes` in `cwd` and check the project left no
    residue; then remove the files teardown keeps by design and leave its
    log store to the test's outcome. Raises ProjectTeardownError, leaving
    every file in place, if anything teardown should have removed is still
    there or the check cannot run. The exit code is the caller's to judge:
    a project whose devm.yaml teardown refuses never had anything to
    remove."""
    register_project(project_id)
    td = subprocess.run(
        [devm_path, "teardown", "--yes"],
        cwd=str(cwd), capture_output=True, text=True, timeout=timeout, check=False,
    )
    try:
        residue = project_residue(project_id)
    except (RuntimeError, subprocess.SubprocessError) as e:
        # A check that cannot run never reads as "nothing left".
        raise ProjectTeardownError(
            project_id, td, f"unknown, the residue check failed: {e}",
        ) from e
    if residue:
        raise ProjectTeardownError(project_id, td, ", ".join(residue))
    remove_kept_paths(project_id)
    if project_id not in _logs_awaiting_outcome:
        _logs_awaiting_outcome.append(project_id)
    return td
