"""Pin: an in-guest `sudo systemctl poweroff` on a softnet VM brings the VM
fully down within devm's stop grace window, and tart reports it.

devm stops a VM this way, never with `tart stop` (see contract 18), and
`gracefulStopVM` (internal/host/vm.go) waits for the result by
polling `tart list` and, as a backstop, `tart exec <vm> true`. Within
shutdownGraceTimeout of the poweroff (both values below are read from
vm.go at import):

  - `tart run` exits on its own with code 0 (the supervisor's
    DisableRestart in the daemon's VM stop exists because of this exit);
  - `tart list --format json` reports the VM with State "stopped" and
    Running false (gracefulStopVM's List check returns on this);
  - `tart exec <vm> true` fails requiredConsecutiveFailures times in a
    row, each with exit 2 and "is not running".

Run with and without SOFTNET_CONTROL_SOCK: the daemon always sets it, and
softnet serves its control socket only when it is set.
"""
from __future__ import annotations

import contextlib
import json
import secrets
import subprocess
import tempfile
import time
from pathlib import Path

import pytest

from helpers import registry
from helpers import slot
from helpers.softnet import contract_softnet_env
from helpers.tart import read_run_log, start_softnet_run, stop_if_running, wait_exec_ready

TEMPLATE = "ghcr.io/cirruslabs/debian:latest"

# gracefulStopVM's own values, from tools/e2e-slot, so they cannot drift.
SHUTDOWN_GRACE_TIMEOUT_S = slot.VM_SHUTDOWN_GRACE_SECONDS
REQUIRED_CONSECUTIVE_FAILURES = slot.VM_SHUTDOWN_FAILED_PROBES


def _list_entry(name: str) -> dict:
    r = subprocess.run(
        ["tart", "list", "--format", "json"], capture_output=True, timeout=10,
    )
    assert r.returncode == 0, f"tart list failed: {r.stderr.decode()!r}"
    for entry in json.loads(r.stdout):
        if entry["Name"] == name:
            return entry
    raise AssertionError(f"{name} missing from tart list")


@pytest.mark.contract
@pytest.mark.timeout(400)
@pytest.mark.parametrize("control_sock", [False, True], ids=["no-control-sock", "control-sock"])
def test_guest_poweroff_drops_agent_within_grace(control_sock):
    name = f"contract17-{secrets.token_hex(2)}"
    registry.append("sandbox", name)
    try:
        subprocess.run(["tart", "pull", TEMPLATE], check=True, timeout=300)
        subprocess.run(["tart", "clone", TEMPLATE, name], check=True, timeout=60)
        # ExitStack unwinds in reverse, so the VM is stopped before softnet's
        # PATH dir and the log dir are removed.
        with contextlib.ExitStack() as stack:
            env = stack.enter_context(contract_softnet_env())
            tmp = stack.enter_context(tempfile.TemporaryDirectory(prefix="c17-"))
            log_path = Path(tmp) / "tart-run.log"
            sock = Path(tmp) / "softnet.sock"
            if control_sock:
                env["SOFTNET_CONTROL_SOCK"] = str(sock)
            proc = start_softnet_run(name, env=env, log_path=log_path)
            stack.callback(stop_if_running, name, proc)
            wait_exec_ready(name, proc=proc, timeout=120, log_path=log_path)
            assert sock.exists() == control_sock, (
                f"softnet control socket present={sock.exists()}, "
                f"want {control_sock}\n{read_run_log(log_path)}"
            )

            # Bounded at 10 s with the result unchecked, as gracefulStopVM
            # does; what follows the poweroff is the contract.
            try:
                poweroff = subprocess.run(
                    ["tart", "exec", name, "sudo", "systemctl", "poweroff"],
                    capture_output=True, timeout=10,
                )
                poweroff_result = (
                    f"exit={poweroff.returncode} "
                    f"stderr={poweroff.stderr.decode(errors='replace')!r}"
                )
            except subprocess.TimeoutExpired:
                poweroff_result = "timed out after 10s"

            deadline = time.monotonic() + SHUTDOWN_GRACE_TIMEOUT_S
            entry: dict = {}
            failures: list[subprocess.CompletedProcess] = []
            while time.monotonic() < deadline:
                entry = _list_entry(name)
                try:
                    r = subprocess.run(
                        ["tart", "exec", name, "true"], capture_output=True, timeout=3,
                    )
                    failures = failures + [r] if r.returncode != 0 else []
                except subprocess.TimeoutExpired:
                    # The probe that straddles the guest going down hangs
                    # until its timeout. Restart the count so the pinned
                    # failures are the fast "is not running" ones.
                    failures = []
                if (
                    proc.poll() is not None
                    and entry["State"] == "stopped"
                    and len(failures) >= REQUIRED_CONSECUTIVE_FAILURES
                ):
                    break
                time.sleep(0.5)

            context = (
                f"poweroff exec: {poweroff_result}\n"
                f"tart list entry: {entry}\n"
                f"=== tart run output ===\n{read_run_log(log_path)}"
            )
            assert proc.poll() == 0, (
                f"tart run did not exit 0 within {SHUTDOWN_GRACE_TIMEOUT_S}s "
                f"of poweroff (returncode={proc.poll()})\n{context}"
            )
            assert (entry["State"], entry["Running"]) == ("stopped", False), (
                f"tart list does not report the VM stopped\n{context}"
            )
            assert len(failures) >= REQUIRED_CONSECUTIVE_FAILURES, (
                f"`tart exec true` did not fail {REQUIRED_CONSECUTIVE_FAILURES} "
                f"times in a row within {SHUTDOWN_GRACE_TIMEOUT_S}s\n{context}"
            )
            for r in failures:
                stderr = r.stderr.decode(errors="replace")
                assert r.returncode == 2 and "is not running" in stderr, (
                    f"`tart exec true` after poweroff: exit={r.returncode} "
                    f"stderr={stderr!r}, want exit 2 'is not running'\n{context}"
                )
    finally:
        subprocess.run(["tart", "delete", name], capture_output=True, timeout=30)
        registry.remove("sandbox", name)
