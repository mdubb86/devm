"""200: mutagen daemon lifecycle — the devm daemon replaces it on restart.

The devm daemon starts `mutagen daemon run` behind the setsid shim, in
a session of its own, so the mutagen daemon outlives the devm daemon;
the shim writes its output to the mutagen log store. On its own
startup the devm daemon (AdoptMutagenDaemon, internal/host/
mutagen.go) stops whatever mutagen daemon holds the data dir's lock and
starts a fresh one, so the daemon always runs with this build's env.

Pins:
  - A mutagen daemon holds the e2e data dir's lock, with the e2e
    identity's MUTAGEN_DATA_DIRECTORY and MUTAGEN_SSH_PATH.
  - After `devm service restart` the old mutagen daemon is gone and a
    new one, with the same env, holds the lock.

Uses `service restart`: it shells to sudo internally and is auto-marked
`install` by conftest's hint grep, so it runs in the single-process
install-marker phase (`just e2e-install`).
"""
from __future__ import annotations

import os
import subprocess

import psutil
import pytest

from helpers.lifecycle import wait_e2e_daemon_serving
from helpers.mutagen_e2e import mutagen_data_dir
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm

_LOCK_PATH = os.path.join(mutagen_data_dir(), "daemon", "daemon.lock")
_EXPECTED_ENV = {
    "MUTAGEN_DATA_DIRECTORY": str(mutagen_data_dir()),
    "MUTAGEN_SSH_PATH": str(RUNTIME_DIR / "mutagen-ssh-dir"),
}


def _mutagen_daemon() -> psutil.Process:
    """The process holding the mutagen daemon's data-dir lock."""
    r = subprocess.run(["lsof", "-t", _LOCK_PATH], capture_output=True, text=True)
    out = r.stdout.strip()
    assert out, f"no process holds {_LOCK_PATH} — mutagen daemon not running"
    return psutil.Process(int(out.splitlines()[0]))


def _mutagen_env(p: psutil.Process) -> dict[str, str]:
    env = p.environ()
    return {k: env.get(k, "") for k in _EXPECTED_ENV}


def _still_running(p: psutil.Process) -> bool:
    """Whether p's process, not a later holder of its PID, still runs."""
    try:
        return psutil.Process(p.pid).create_time() == p.create_time()
    except psutil.NoSuchProcess:
        return False


@pytest.mark.timeout(120)
def test_mutagen_daemon_lifecycle(devm_path):
    wait_e2e_daemon_serving()

    before = _mutagen_daemon()
    assert _mutagen_env(before) == _EXPECTED_ENV

    # `service restart` returns once the new devm daemon answers /health,
    # which it does only after it has replaced the mutagen daemon.
    r = subprocess.run([devm_path, "service", "restart"], capture_output=True, timeout=90)
    assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"

    assert not _still_running(before), (
        f"mutagen daemon pid={before.pid} still runs after `devm service restart`: "
        f"the new devm daemon must stop it and start a fresh one"
    )
    after = _mutagen_daemon()
    assert after.pid != before.pid or after.create_time() != before.create_time()
    assert _mutagen_env(after) == _EXPECTED_ENV
