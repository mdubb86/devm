"""Offline tests for how a run.sh SIGTERM ends a pytest run: every test,
whatever its marker, stops the way Ctrl-C would, so fixture teardowns
(the workspace fixture's `devm teardown`) still run."""
from __future__ import annotations

import os
import signal
import subprocess
import sys
from pathlib import Path

import pytest

from helpers.wait import wait_until

pytestmark = pytest.mark.selftest

E2E_DIR = Path(__file__).resolve().parents[1]

_CHILD_TEST = '''
import os, time
from pathlib import Path
import pytest

STATE = Path(os.environ["SIGTERM_STATE"])

@pytest.fixture
def resource():
    try:
        yield
    finally:
        (STATE / "cleaning").touch()
        time.sleep(2)
        (STATE / "cleaned").touch()

def test_waits(resource):
    (STATE / "ready").touch()
    time.sleep(60)
'''


def test_sigterm_runs_fixture_teardown(tmp_path):
    """The child loads the same plugin e2e/conftest.py loads. A first
    SIGTERM interrupts the test; a second one, as uv forwards while the
    teardown runs, must not cut the teardown short."""
    (tmp_path / "test_child.py").write_text(_CHILD_TEST)
    state = tmp_path / "state"
    state.mkdir()
    env = {**os.environ, "SIGTERM_STATE": str(state), "PYTHONPATH": str(E2E_DIR)}
    proc = subprocess.Popen(
        [sys.executable, "-m", "pytest", "-p", "helpers.sigterm", "-p", "no:cacheprovider",
         "--rootdir", str(tmp_path), "-q", str(tmp_path / "test_child.py")],
        cwd=tmp_path, env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
    )
    try:
        wait_until((state / "ready").exists, "ready never appeared", proc=proc)
        proc.send_signal(signal.SIGTERM)
        wait_until((state / "cleaning").exists, "cleaning never appeared", proc=proc)
        proc.send_signal(signal.SIGTERM)
        out, _ = proc.communicate(timeout=30)
    finally:
        if proc.poll() is None:
            proc.kill()
            proc.wait()
    assert (state / "cleaned").exists(), f"fixture teardown did not finish:\n{out}"
    assert proc.returncode == pytest.ExitCode.INTERRUPTED, out


def test_e2e_conftest_loads_the_sigterm_plugin():
    """The child above loads the plugin with -p; pin that the suite does."""
    text = (E2E_DIR / "conftest.py").read_text()
    assert 'pytest_plugins = ["helpers.sigterm"]' in text
