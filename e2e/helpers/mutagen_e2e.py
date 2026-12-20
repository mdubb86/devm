"""Shared helpers for e2e tests that inspect mutagen session state
directly: Mac-side mirror paths, generated session config paths,
session naming, and `mutagen sync <verb>` invocations against the e2e
identity's mutagen data dir.

These duplicate the Go-side formulas (rather than shelling out to a
devm subcommand) so a test can independently verify the daemon did
what it claims — see internal/mutagen/session_name.go (SessionName),
internal/mutagen/labels.go (ProjectLabel, EntityLabel and their
selectors), internal/mutagen/config_file.go (ConfigSyncLabel), mirror
paths via internal/host/volumes.go, and
internal/host/mutagen.go (mutagenSessionsDir, mutagenDataDir).
Any change to those formulas needs a matching update here.
"""
from __future__ import annotations
import json
import os
import subprocess
from pathlib import Path

from . import slot


# How long a `mutagen sync list` gets.
SYNC_LIST_TIMEOUT = 20


def mutagen_bin() -> Path:
    return slot.RUNTIME_DIR / "bin" / "mutagen"


def mutagen_data_dir() -> Path:
    return slot.RUNTIME_DIR / "mutagen" / "data"


def mutagen_sessions_dir() -> Path:
    return slot.RUNTIME_DIR / "mutagen" / "sessions"


def mirror_path(project_id: str, label: str) -> Path:
    """Mac-side mirror dir for one entity: <RuntimeDir>/<projectID>/<label>."""
    return slot.RUNTIME_DIR / project_id / label


def session_config_path(project_id: str, label: str) -> Path:
    """Generated mutagen sync config yaml for one entity."""
    return mutagen_sessions_dir() / project_id / f"{label}.yml"


def session_name(project_id: str, label: str) -> str:
    return f"devm-{project_id}-{label}"


CONFIG_SYNC_LABEL = "config-sync"


def _project_selector(project_id: str) -> str:
    return f"devm-project={project_id}"


def project_sessions(project_id: str) -> list[dict]:
    """Every session of one project: its repo/volume sessions and its
    config-sync session, all labelled with the project."""
    return sync_list(_project_selector(project_id))


def entity_sessions(project_id: str, label: str) -> list[dict]:
    """One project's sessions for one entity: a repo or volume label, or
    CONFIG_SYNC_LABEL. devm makes one per entity, so a test asserting
    "exactly one session" for a repo or volume selects it here — the
    project's sessions always include its config-sync session too."""
    return sync_list(f"{_project_selector(project_id)},devm-entity={label}")


def _mutagen_env() -> dict[str, str]:
    # MUTAGEN_DISABLE_AUTOSTART: with the slot's daemon down, a call fails
    # instead of starting a second daemon that lacks the tart transport.
    return {
        **os.environ,
        "MUTAGEN_DATA_DIRECTORY": str(mutagen_data_dir()),
        "MUTAGEN_SSH_PATH": str(slot.RUNTIME_DIR / "mutagen-ssh-dir"),
        "MUTAGEN_DISABLE_AUTOSTART": "1",
    }


def sync_list(label_selector: str = "") -> list[dict]:
    """Run `mutagen sync list --template '{{json .}}'` against the e2e
    mutagen data dir and return the parsed rows (each a dict with at
    least "identifier", "name", "status"): the sessions label_selector
    selects, or every session when it is empty."""
    args = [str(mutagen_bin()), "sync", "list"]
    if label_selector:
        args += ["--label-selector", label_selector]
    r = subprocess.run(
        args + ["--template", "{{json .}}"],
        capture_output=True, text=True, timeout=SYNC_LIST_TIMEOUT, env=_mutagen_env(),
    )
    if r.returncode != 0:
        raise RuntimeError(f"mutagen sync list failed: {r.stderr}")
    stdout = r.stdout.strip()
    return json.loads(stdout) if stdout else []


def sync_create(name: str, alpha: str, beta: str, *flags: str,
                timeout: float = 120.0) -> subprocess.CompletedProcess:
    """Run `mutagen sync create --name <name> <flags> <alpha> <beta>`
    against the e2e mutagen data dir, with no labels: the shape of a
    session an earlier devm made."""
    return subprocess.run(
        [str(mutagen_bin()), "sync", "create", "--name", name, *flags, alpha, beta],
        capture_output=True, text=True, timeout=timeout, env=_mutagen_env(),
    )


def sync_terminate(session_id: str, timeout: float = 30.0) -> subprocess.CompletedProcess:
    """Run `mutagen sync terminate <id>` — removes the session outright,
    the state a project is in when its sessions were lost while the VM
    was stopped."""
    return subprocess.run(
        [str(mutagen_bin()), "sync", "terminate", session_id],
        capture_output=True, text=True, timeout=timeout, env=_mutagen_env(),
    )


def sync_flush(session_id: str, timeout: float = 60.0) -> subprocess.CompletedProcess:
    """Run `mutagen sync flush <id>` — blocks until the sync cycle
    completes."""
    return subprocess.run(
        [str(mutagen_bin()), "sync", "flush", session_id],
        capture_output=True, text=True, timeout=timeout, env=_mutagen_env(),
    )


def flush_all(project_id: str) -> None:
    """Flush every mutagen session of one project, blocking until each
    sync cycle completes. Fails if the project has no sessions or any
    flush fails, so a sync problem surfaces here rather than as a
    missing file further down the test."""
    sessions = project_sessions(project_id)
    assert sessions, f"no mutagen sessions for project {project_id!r}"
    for s in sessions:
        r = sync_flush(s["identifier"])
        assert r.returncode == 0, f"sync flush {s['name']} failed:\n{r.stderr}"
