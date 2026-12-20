"""`devm start` is one call to the daemon, which runs the start; the CLI
only shows its progress.

Pins what that promises end to end:
  - a second start of a project while one runs is refused;
  - Ctrl-C cancels the start, the daemon cleans up, and status says so;
  - killing the CLI does not stop the start: the daemon finishes it;
  - `devm stop` cancels a running start and waits for it;
  - `devm exec` refuses a project that is not started;
  - a failed start's stage and error show in `devm status`.

Each test watches the start's own output for the `provisioning` step
(the plain transcript a piped `devm start` writes: "[devm] provisioning")
before acting, so "during provisioning" is observed, never timed.
"""
from __future__ import annotations

import json
import signal
import subprocess
import threading

import pytest

from helpers.tart import TartSandbox
from helpers.wait import wait_until

pytestmark = pytest.mark.devm

PROVISIONING_STEP = "[devm] provisioning"

# From cold start to the provisioning step: clone, boot, wait for the
# guest agent. Well under this on a loaded host; only a stuck start
# reaches it.
REACH_PROVISIONING_TIMEOUT = 300.0

# A cancelled start rolls back (restrict egress, flush sessions, tear the
# VM down) with each step bounded at 30 s in the daemon.
CANCEL_CLEANUP_TIMEOUT = 240.0

# An install() that outlasts every wait in these tests, so a start being
# cancelled cannot finish first.
LONG_INSTALL_SH = (
    "#!/usr/bin/env bash\n"
    "install() {\n"
    "  sleep 600\n"
    "}\n"
)


def second_start_text(project: str) -> str:
    return (f"a start is already running for {project}; "
            "`devm status` shows its progress, `devm stop` cancels it")


def first_ctrl_c_text(project: str) -> str:
    return (f"cancelling the start of {project}; "
            "cleaning up (Ctrl-C again to stop waiting)")


class BackgroundStart:
    """`devm start` running in the background, its combined output read
    line by line as it arrives."""

    def __init__(self, devm_path: str, cwd: str):
        self.devm_path, self.cwd = devm_path, cwd
        self.proc = subprocess.Popen(
            [devm_path, "start"], cwd=cwd,
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
        )
        self.lines: list[str] = []
        self._reader = threading.Thread(target=self._read, daemon=True)
        self._reader.start()

    def _read(self) -> None:
        assert self.proc.stdout is not None
        for line in self.proc.stdout:
            self.lines.append(line.rstrip("\n"))

    def output(self) -> str:
        return "\n".join(self.lines)

    def wait_for_provisioning(self) -> None:
        try:
            wait_until(lambda: PROVISIONING_STEP in self.lines,
                       "`devm start` reaching the provisioning step",
                       proc=self.proc, timeout=REACH_PROVISIONING_TIMEOUT)
        except AssertionError as e:
            raise AssertionError(f"{e}\noutput so far:\n{self.output()}") from e

    def wait(self, timeout: float) -> int:
        """Wait for the CLI to exit and for its output to be read in full."""
        rc = self.proc.wait(timeout=timeout)
        self._reader.join(timeout=10)
        assert not self._reader.is_alive(), "start output not closed after the CLI exited"
        return rc

    def kill_if_running(self) -> None:
        """Kill a CLI still running, which only a test that failed before
        its start ended leaves, then cancel that start with `devm stop`
        and wait out its cleanup. The workspace teardown's own bound does
        not cover a cancel's cleanup, and its timeout would hide the
        test's failure."""
        if self.proc.poll() is not None:
            return
        self.proc.kill()
        self.proc.wait(timeout=10)
        try:
            r = subprocess.run([self.devm_path, "stop"], cwd=self.cwd, capture_output=True,
                               text=True, timeout=CANCEL_CLEANUP_TIMEOUT + 60)
        except subprocess.TimeoutExpired as e:
            print(f"devm stop after the killed start timed out: {e}")
            return
        if r.returncode != 0:
            print(f"devm stop after the killed start exited {r.returncode}:\n{r.stderr}")


def last_start(devm_path: str, cwd: str, project: str) -> dict:
    """The project's `last_start` from `devm status --all --json`. Fails
    when the project has no row or the row has no last start."""
    r = subprocess.run([devm_path, "status", "--all", "--json"],
                       cwd=cwd, capture_output=True, text=True, timeout=30)
    assert r.returncode == 0, f"devm status --all --json exited {r.returncode}:\n{r.stderr}"
    rows = json.loads(r.stdout)
    row = next((x for x in rows if x["name"] == project), None)
    assert row is not None, f"no status row for {project}; rows={rows}"
    ls = row.get("last_start")
    assert ls is not None, f"no last start recorded for {project}; row={row}"
    return ls


@pytest.mark.timeout(900)
def test_second_start_refuses(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    # Holds the first start in provisioning long enough that the second
    # start always lands while it runs.
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "install() {\n"
        "  sleep 30\n"
        "}\n"
    )
    devm.approve()
    first = BackgroundStart(devm.path, str(workspace.path))
    try:
        first.wait_for_provisioning()

        second = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                                capture_output=True, text=True, timeout=60)
        assert second.returncode == 1, (
            f"second start exited {second.returncode}, want 1\n"
            f"stdout:\n{second.stdout}\nstderr:\n{second.stderr}"
        )
        assert second_start_text(sandbox_name) in second.stderr.splitlines(), (
            f"second start stderr lacks the refusal:\n{second.stderr}"
        )

        rc = first.wait(timeout=300)
        assert rc == 0, f"first start exited {rc} after the refused second:\n{first.output()}"
    finally:
        first.kill_if_running()
    assert last_start(devm.path, str(workspace.path), sandbox_name)["state"] == "succeeded"
    assert TartSandbox(name=sandbox_name).state() == "running"


@pytest.mark.timeout(720)
def test_ctrl_c_cancels_and_cleans_up(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    workspace.write_devm_sh(LONG_INSTALL_SH)
    devm.approve()
    start = BackgroundStart(devm.path, str(workspace.path))
    try:
        start.wait_for_provisioning()
        start.proc.send_signal(signal.SIGINT)
        rc = start.wait(timeout=CANCEL_CLEANUP_TIMEOUT)
    finally:
        start.kill_if_running()

    out = start.output()
    assert first_ctrl_c_text(sandbox_name) in start.lines, f"no first-Ctrl-C text in:\n{out}"
    assert rc == 130, f"cancelled start exited {rc}, want 130:\n{out}"
    # A fresh project's cancelled start tears down the VM it created.
    assert TartSandbox(name=sandbox_name).state() == "absent", (
        f"{sandbox_name} still in tart list after the cancelled start:\n{out}"
    )
    status = devm.status().stdout.decode()
    assert "last start: cancelled" in status.splitlines(), f"devm status:\n{status}"


@pytest.mark.timeout(1500)
def test_killed_cli_does_not_cancel(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    devm.approve()
    start = BackgroundStart(devm.path, str(workspace.path))
    try:
        start.wait_for_provisioning()
        start.proc.kill()
        start.wait(timeout=10)
    finally:
        start.kill_if_running()

    def succeeded() -> bool:
        ls = last_start(devm.path, str(workspace.path), sandbox_name)
        assert ls["state"] in ("running", "succeeded"), (
            f"start ended {ls} after its CLI was killed; output before the kill:\n{start.output()}"
        )
        return ls["state"] == "succeeded"

    # Each poll is a daemon call: polled slowly so it does not load the
    # start it waits on.
    wait_until(succeeded, f"the start of {sandbox_name} succeeding with its CLI killed",
               timeout=900, interval=2.0)

    assert TartSandbox(name=sandbox_name).state() == "running"
    # exec attaches only to a provisioned VM with devm.target active.
    r = subprocess.run([devm.path, "exec", "true"], cwd=str(workspace.path),
                       stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=60)
    assert r.returncode == 0, f"devm exec true exited {r.returncode}:\n{r.stderr}"


@pytest.mark.timeout(720)
def test_stop_cancels_running_start(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    workspace.write_devm_sh(LONG_INSTALL_SH)
    devm.approve()
    start = BackgroundStart(devm.path, str(workspace.path))
    try:
        start.wait_for_provisioning()
        stop = subprocess.run([devm.path, "stop"], cwd=str(workspace.path),
                              capture_output=True, text=True, timeout=CANCEL_CLEANUP_TIMEOUT)
        assert stop.returncode == 0, (
            f"devm stop exited {stop.returncode}:\nstdout:\n{stop.stdout}\nstderr:\n{stop.stderr}"
        )
        # devm stop waits for the cancelled start to end, so its CLI exits soon after.
        start_rc = start.wait(timeout=60)
    finally:
        start.kill_if_running()

    stop_lines = stop.stderr.splitlines()
    assert f"cancelling the start of {sandbox_name}; waiting for it to clean up" in stop_lines, stop.stderr
    # No on_stop snapshot is configured, so there is none to report missing.
    assert f"the start of {sandbox_name} was cancelled, so no on_stop snapshot was taken" not in stop_lines, stop.stderr
    # The cancelled first start deleted the VM it created.
    assert f"The cancelled start of {sandbox_name} left no VM." in stop_lines, stop.stderr
    assert start_rc == 130, f"cancelled start exited {start_rc}, want 130:\n{start.output()}"
    assert f"the start of {sandbox_name} was cancelled" in start.output().splitlines(), start.output()
    assert last_start(devm.path, str(workspace.path), sandbox_name)["state"] == "cancelled"
    # A fresh project's cancelled start tears down the VM it created.
    assert TartSandbox(name=sandbox_name).state() == "absent"


@pytest.mark.timeout(60)
def test_exec_refuses_when_not_started(workspace, devm):
    workspace.write_devmyaml(no_repo=True)
    r = subprocess.run([devm.path, "exec", "true"], cwd=str(workspace.path),
                       stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=30)
    assert r.returncode == 1, f"devm exec exited {r.returncode}, want 1:\n{r.stderr}"
    assert r.stderr == "not started — run `devm start`\n", r.stderr


@pytest.mark.timeout(600)
def test_failed_start_shown_in_status(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "install() {\n"
        "  exit 1\n"
        "}\n"
    )
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, text=True, timeout=420)
    assert r.returncode == 1, f"devm start exited {r.returncode}, want 1:\n{r.stderr}"
    assert "provisioning: provision: " in r.stderr, r.stderr

    status = devm.status().stdout.decode()
    assert "last start: failed at provisioning: provision: " in status, f"devm status:\n{status}"
    ls = last_start(devm.path, str(workspace.path), sandbox_name)
    assert ls["state"] == "failed" and ls["stage"] == "provisioning", ls
