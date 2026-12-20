"""Offline tests for how run.sh handles a signal (sweep.sh: e2e_stop_pytest).

They run a copy of the real run.sh next to a sweep.sh that sources the
real one and stubs out locking and sweeping, with a stub `uv` on PATH.
`uv sync` can block until SIGINT and then succeed, so only run.sh's own
trap can end the run; `uv run` is the pytest stand-in: it records each
SIGTERM it gets and keeps running, like a fixture teardown in progress,
until run.sh is gone.
"""
from __future__ import annotations

import os
import shutil
import signal
import subprocess
from pathlib import Path

import pytest

from helpers.selftest_stubs import warm_stub_dir
from helpers.wait import wait_until

pytestmark = pytest.mark.selftest

SWEEP = Path(__file__).resolve().parents[1] / "scripts" / "sweep.sh"

_UV = r'''#!/usr/bin/env bash
case "$1" in
    sync)
        # The trap is set before the marker, so the test's SIGINT always
        # finds it. The background sleep ignores SIGINT, so it is killed.
        if [ -n "${SYNC_BLOCKS:-}" ]; then
            trap 'kill "$!"; exit 0' INT
            sleep 60 &
            touch "$MARKS/sync"
            wait
        fi
        ;;
    run)
        trap 'echo term >> "$MARKS/count"' TERM
        touch "$MARKS/pytest"
        [ -n "${RUN_EXITS:-}" ] && exit 0
        while kill -0 "$PPID"; do sleep 0.1; done
        ;;
esac
'''

# A stub for a function sweep.sh no longer has would go unused and leave
# the real one (a live purge, the real lock) to run: fail loudly instead.
_SWEEP_STUB = r'''
source "$REAL_SWEEP"
for f in e2e_run_lock_acquire e2e_run_lock_release sweep_registry \
         purge_e2e_leftovers purge_contract_system_leftovers _e2e_leak \
         e2e_report_leaks; do
    declare -F "$f" >/dev/null || { echo "sweep stub: sweep.sh has no $f" >&2; exit 99; }
done
e2e_run_lock_acquire() { :; }
e2e_run_lock_release() { :; }
sweep_registry() { touch "$MARKS/swept"; }
# A leftover before pytest starts is a previous run's; one after is this
# run's.
purge_e2e_leftovers() {
    if [ -e "$MARKS/pytest" ]; then
        [ -z "${LEAK_AFTER:-}" ] || _e2e_leak tmp /after/leftover
    else
        [ -z "${LEAK_BEFORE:-}" ] || _e2e_leak tmp /before/leftover
    fi
}
purge_contract_system_leftovers() { :; }
'''


@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> Path:
    return warm_stub_dir(tmp_path_factory.mktemp("stubs"), {"uv": _UV})


@pytest.fixture
def run_sh(tmp_path: Path, stubs: Path):
    """Starts the run.sh copy in its own session; returns (start, marks)."""
    scripts, marks = tmp_path / "scripts", tmp_path / "marks"
    scripts.mkdir()
    marks.mkdir()
    shutil.copy(SWEEP.parent / "run.sh", scripts / "run.sh")
    (scripts / "sweep.sh").write_text(_SWEEP_STUB)
    env = {**os.environ, "PATH": f"{stubs}:{os.environ['PATH']}", "MARKS": str(marks),
           "REAL_SWEEP": str(SWEEP)}
    runs: list[subprocess.Popen] = []

    def start(**extra: str) -> subprocess.Popen:
        run = subprocess.Popen(["bash", str(scripts / "run.sh"), "-q"], env={**env, **extra},
                               stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True,
                               start_new_session=True)
        runs.append(run)
        return run

    yield start, marks
    for run in runs:
        if run.poll() is None:
            os.killpg(run.pid, signal.SIGKILL)
            run.wait()


@pytest.mark.parametrize("second", [signal.SIGTERM, signal.SIGINT, signal.SIGHUP])
def test_a_second_signal_during_grace_does_not_resignal_pytest(run_sh, second):
    """A second SIGTERM would kill the `devm teardown` a fixture started in
    response to the first."""
    start, marks = run_sh
    run = start()
    wait_until((marks / "pytest").exists, "pytest stand-in never started", proc=run)
    run.send_signal(signal.SIGTERM)
    wait_until((marks / "count").exists, "pytest stand-in never got the first SIGTERM", proc=run)
    run.send_signal(second)
    run.wait(timeout=30)
    assert (marks / "count").read_text().splitlines() == ["term"]


def test_a_signal_before_pytest_starts_ends_the_run(run_sh):
    """Ctrl-C during `uv sync` ends the run, sweeping on the way out, and
    never starts pytest."""
    start, marks = run_sh
    run = start(SYNC_BLOCKS="1")
    wait_until((marks / "sync").exists, "uv sync never started", proc=run)
    os.killpg(run.pid, signal.SIGINT)
    wait_until(lambda: run.poll() is not None or (marks / "pytest").exists(),
               "run.sh neither exited nor started pytest")
    assert not (marks / "pytest").exists(), "run.sh started pytest after the signal"
    assert run.wait(timeout=30) != 0
    assert (marks / "swept").exists()


def test_grace_is_bounded_by_the_clock_not_by_passes(tmp_path):
    """Each pass of the grace wait forks, and under load a pass takes far
    longer than its sleep. Here every group check takes 4 s: a 2 s grace
    must end after the first pass, not after the two a per-pass count would
    make. One more check comes before the SIGTERM, which is sent only to a
    group seen alive."""
    calls = tmp_path / "calls"
    script = (f'pgrep() {{ echo >> "{calls}"; /bin/sleep 4; }}; source "{SWEEP}"; '
              'e2e_stop_pytest 999999 2')
    done = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=60)
    assert done.returncode == 0, done
    assert len(calls.read_text().splitlines()) == 2


def test_a_leftover_after_the_run_fails_it(run_sh):
    start, _ = run_sh
    run = start(RUN_EXITS="1", LEAK_AFTER="1")
    _, err = run.communicate(timeout=30)
    assert run.returncode == 1, err
    assert "run leaked 1 leftover(s)" in err
    assert "/after/leftover" in err


def test_a_previous_runs_leftover_does_not_fail_the_run(run_sh):
    start, _ = run_sh
    run = start(RUN_EXITS="1", LEAK_BEFORE="1")
    _, err = run.communicate(timeout=30)
    assert run.returncode == 0, err
    assert "run leaked" not in err
