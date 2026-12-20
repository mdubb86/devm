"""Pin: what devm relies on from `mutagen daemon run`.

devm runs the mutagen daemon as `mutagen daemon run` behind its setsid
shim (internal/host/mutagen.go, internal/mutagen/cli.go) and depends on:

  1. The `daemon run` process itself holds an exclusive flock on
     `<MUTAGEN_DATA_DIRECTORY>/daemon/daemon.lock` for its lifetime, so
     `lsof -t` on that file names its pid. mutagenLockPID, DaemonStart,
     AdoptMutagenDaemon and the mutagen watchdog all find the daemon
     this way.

  2. A second `daemon run` against a held lock exits non-zero and
     leaves the running daemon alone, so DaemonStart against a running
     daemon finds that daemon's pid.

  3. The daemon writes its log on stdout/stderr, which the shim
     captures into the mutagen log store.

  4. SIGTERM ends it and releases the lock: devm stops the daemon by
     signalling the lock holder.
"""
from __future__ import annotations

import os
import signal
import subprocess
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc
from helpers.wait import wait_until

pytestmark = pytest.mark.contract


def _lock_holder(lock_path: Path) -> int | None:
    """Return the pid holding lock_path, or None."""
    r = subprocess.run(
        ["lsof", "-t", str(lock_path)],
        capture_output=True, text=True, timeout=5,
    )
    if r.returncode != 0:
        return None
    line = r.stdout.strip().split()
    return int(line[0]) if line else None


def _daemon_run(data_dir: Path) -> subprocess.Popen:
    # A session of its own, as the shim gives it.
    return subprocess.Popen(
        [str(mc.binary_path()), "daemon", "run"],
        env=mc.env_for(data_dir),
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        start_new_session=True,
    )


def test_mutagen_daemon_run_lifecycle():
    # Short-path DataDir: macOS caps Unix socket paths at 104 bytes; see
    # helpers.mutagen_contract.short_data_dir.
    with mc.short_data_dir() as data_dir:
        _run_daemon_lifecycle(data_dir)


def _run_daemon_lifecycle(data_dir: Path) -> None:
    lock_path = data_dir / "daemon" / "daemon.lock"
    daemon = _daemon_run(data_dir)
    try:
        # (1) the daemon run process itself holds the lock.
        wait_until(lambda: _lock_holder(lock_path) is not None,
                   f"no process holds {lock_path}", proc=daemon, timeout=5)
        assert _lock_holder(lock_path) == daemon.pid, (
            f"{lock_path} is held by pid={_lock_holder(lock_path)}, not the "
            f"`daemon run` process pid={daemon.pid}: devm would adopt the wrong pid"
        )

        # (2) a second daemon run fails and leaves the first in place.
        second = subprocess.run(
            [str(mc.binary_path()), "daemon", "run"],
            env=mc.env_for(data_dir), capture_output=True, text=True,
            timeout=10, start_new_session=True,
        )
        assert second.returncode != 0, "a second `daemon run` ran beside the first"
        assert "unable to acquire daemon lock" in second.stderr, second.stderr
        assert _lock_holder(lock_path) == daemon.pid

        # (4) SIGTERM ends it and releases the lock.
        os.kill(daemon.pid, signal.SIGTERM)
        out, err = daemon.communicate(timeout=10)
    finally:
        if daemon.poll() is None:
            daemon.kill()
            daemon.communicate()
    assert _lock_holder(lock_path) is None, f"{lock_path} still held after SIGTERM"

    # (3) the daemon's log is on its stdio.
    assert "Session manager initialized" in out + err, (
        f"no daemon log on stdout/stderr; the shim would capture nothing:\n"
        f"stdout={out!r}\nstderr={err!r}"
    )
