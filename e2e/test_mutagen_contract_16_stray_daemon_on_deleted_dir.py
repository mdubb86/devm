"""Pin: a mutagen daemon whose data dir is deleted under it lets a second
daemon start on the same paths, and its clean exit then unlinks the
second one's socket; SIGKILL does not.

mutagen's daemon lock is an fcntl lock on daemon.lock: a daemon still
running after the dir is deleted holds its lock on the deleted file, so
`daemon start` on the recreated dir takes a fresh lock beside it. On a
clean exit (SIGTERM) the old daemon closes its listener, and Go unlinks
the listener's path, daemon.sock, which is now the new daemon's socket:
the new daemon keeps running but no client can reach it. SIGKILL runs no
cleanup and leaves the socket alone.

devm relies on this in two places: `devm uninstall` stops the daemon
before deleting the runtime dir
(internal/installer/service.go: removeRuntimeDir), and the e2e sweep
kills a stray daemon with SIGKILL, never SIGTERM
(e2e/scripts/sweep.sh: purge_e2e_slot_leftovers).
"""
from __future__ import annotations

import os
import shutil
import signal
import subprocess
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc
from helpers.wait import wait_until

pytestmark = pytest.mark.contract


def _lock_holder(lock: Path) -> int | None:
    r = subprocess.run(["lsof", "-t", str(lock)], capture_output=True, text=True, timeout=5)
    fields = r.stdout.split()
    return int(fields[0]) if r.returncode == 0 and fields else None


def _start(data_dir: Path) -> int:
    mc.run(["daemon", "start"], data_dir=data_dir)
    lock = data_dir / "daemon" / "daemon.lock"
    wait_until(lambda: _lock_holder(lock) is not None, f"no daemon holds {lock}")
    sock = data_dir / "daemon" / "daemon.sock"
    wait_until(sock.exists, f"the daemon never bound {sock}")
    pid = _lock_holder(lock)
    assert pid is not None
    return pid


def _alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False


def _gone(pid: int) -> bool:
    return not _alive(pid)


@pytest.mark.parametrize("sig, socket_survives", [
    (signal.SIGTERM, False),
    (signal.SIGKILL, True),
])
def test_stray_daemon_exit_and_the_live_socket(sig, socket_survives):
    pids: list[int] = []
    with mc.short_data_dir() as data_dir:
        try:
            stray = _start(data_dir)
            pids.append(stray)

            shutil.rmtree(data_dir / "daemon")
            live = _start(data_dir)
            pids.append(live)
            assert live != stray and _alive(stray), \
                "a second daemon started only after the first one exited"

            os.kill(stray, sig)
            wait_until(lambda: _gone(stray), f"daemon {stray} did not exit on {sig.name}")
            assert _alive(live)

            sock = data_dir / "daemon" / "daemon.sock"
            assert sock.exists() == socket_survives
            listed = mc.run(["sync", "list"], data_dir=data_dir, check=False,
                            env={"MUTAGEN_DISABLE_AUTOSTART": "1"})
            assert (listed.returncode == 0) == socket_survives, listed.stderr
        finally:
            for pid in pids:
                if _alive(pid):
                    os.kill(pid, signal.SIGKILL)
