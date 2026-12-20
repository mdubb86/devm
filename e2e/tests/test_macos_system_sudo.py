"""Offline tests for helpers.macos_system.sudo: a timed-out command never
outlives it. `sudo` is a stub on PATH that runs the command as the test
user, either relaying SIGTERM (as real sudo does) or ignoring it (a sudo
stuck past its grace); the command writes its pid so the test can check
it is gone."""
from __future__ import annotations

import os
import subprocess
from pathlib import Path

import pytest

from helpers import macos_system
from helpers.selftest_stubs import warm_stub_dir
from helpers.wait import wait_until

pytestmark = pytest.mark.selftest

# Each stub sets its trap before it starts the command, so once the
# command has written its pid the stub is in the state the test is about.
_RELAYING = r'''#!/usr/bin/env bash
shift  # -n
trap 'kill -TERM "$!"' TERM
"$@" &
wait "$!"; wait "$!"
'''

_STUCK = r'''#!/usr/bin/env bash
shift  # -n
if [ "$1" = kill ]; then exec "$@"; fi
trap '' TERM
"$@" &
wait
'''

# The command: ignores SIGTERM too, as a root command sudo cannot reach would.
_COMMAND = 'trap "" TERM; echo $$ > "$PIDFILE"; sleep 60 & wait'


def _alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    stat = subprocess.run(["ps", "-o", "stat=", "-p", str(pid)],
                          capture_output=True, text=True, check=False).stdout
    return bool(stat.strip()) and not stat.startswith("Z")


@pytest.fixture(scope="module")
def stub_dirs(tmp_path_factory) -> dict[str, Path]:
    return {name: warm_stub_dir(tmp_path_factory.mktemp(name), {"sudo": body})
            for name, body in (("relaying", _RELAYING), ("stuck", _STUCK))}


def _popen_started(pidfile: Path) -> type[subprocess.Popen]:
    """A Popen that, for the `sudo -n bash` call under test, returns once
    the command has written pidfile. sudo()'s timeout clock starts after
    Popen returns, so the timeout always finds the command running, however
    long the stub took to start. Every other Popen (stop_sudo's pgrep and
    `sudo -n kill`) is left alone."""
    class Started(subprocess.Popen):
        def __init__(self, *args, **kwargs):
            super().__init__(*args, **kwargs)
            if list(args[0][:3]) != ["sudo", "-n", "bash"]:
                return
            try:
                wait_until(lambda: pidfile.exists() and pidfile.stat().st_size,
                           f"{args[0]} never wrote its pid to {pidfile}", proc=self)
            except BaseException:
                # sudo() never gets this Popen to stop, so stop it here.
                macos_system.stop_sudo(self)
                raise
    return Started


@pytest.fixture
def stub_sudo(stub_dirs, tmp_path: Path, monkeypatch):
    def install(kind: str) -> Path:
        monkeypatch.setenv("PATH", f"{stub_dirs[kind]}:{os.environ['PATH']}")
        pidfile = tmp_path / "pid"
        monkeypatch.setenv("PIDFILE", str(pidfile))
        monkeypatch.setattr(macos_system, "_STOP_GRACE", 1)
        monkeypatch.setattr(subprocess, "Popen", _popen_started(pidfile))
        return pidfile
    return install


def test_timeout_relayed_sigterm_stops_the_command(stub_sudo):
    pidfile = stub_sudo("relaying")
    with pytest.raises(subprocess.TimeoutExpired):
        macos_system.sudo("bash", "-c", "echo $$ > \"$PIDFILE\"; exec sleep 60", timeout=1)
    assert not _alive(int(pidfile.read_text()))


def test_timeout_kills_a_command_sudo_does_not_stop(stub_sudo):
    pidfile = stub_sudo("stuck")
    with pytest.raises(subprocess.TimeoutExpired):
        macos_system.sudo("bash", "-c", _COMMAND, timeout=1)
    assert not _alive(int(pidfile.read_text()))
