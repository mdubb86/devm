"""Pin the upstream bug: `tart stop` crashes the guest instead of shutting it
down (https://github.com/cirruslabs/tart/issues/582,
https://github.com/cirruslabs/tart/issues/659).

No clean shutdown runs: systemd never stops services, so docker leaves its
`--restart` containers stuck "created" on the next boot. That is why devm
stops a VM with an in-guest `systemctl poweroff` (gracefulStopVM in
internal/host/vm.go) and never calls `tart stop`. When upstream fixes
this, test_tart_stop_crashes_guest fails, and devm's stop path can be
reconsidered.

Evidence comes from the guest's persistent journal (the cirruslabs image
keeps one under /var/log/journal). Each test reads the boot ID, forces the
journal to disk with `journalctl --sync` so that boot is on disk however
it ends, stops the VM, boots it again, and reads that boot's journal:

  - after `tart stop`, it ends without any shutdown line;
  - after an in-guest poweroff, it has systemd's shutdown sequence.

Without the sync, a short boot ended by `tart stop` is missing from the
journal entirely, and a longer one keeps only what writeback had already
flushed.
"""
from __future__ import annotations

import contextlib
import secrets
import subprocess
import tempfile
from pathlib import Path
from typing import Callable, Iterator

import pytest

from helpers import registry
from helpers.softnet import contract_softnet_env
from helpers.tart import read_run_log, start_softnet_run, stop_if_running, wait_exec_ready

TEMPLATE = "ghcr.io/cirruslabs/debian:latest"

# Lines systemd and journald log only during a clean shutdown, in order.
CLEAN_SHUTDOWN_LINES = (
    "Reached target shutdown.target - System Shutdown.",
    "Reached target poweroff.target - System Power Off.",
    "Shutting down.",
    "Journal stopped",
)


def _exec(name: str, *argv: str) -> str:
    r = subprocess.run(["tart", "exec", name, *argv], capture_output=True, timeout=30)
    assert r.returncode == 0, (
        f"tart exec {argv}: exit={r.returncode} "
        f"stderr={r.stderr.decode(errors='replace')!r}"
    )
    return r.stdout.decode(errors="replace")


def _tart_stop(name: str) -> None:
    r = subprocess.run(["tart", "stop", name], capture_output=True, timeout=60)
    assert r.returncode == 0, f"tart stop failed: {r.stderr.decode(errors='replace')!r}"


def _guest_poweroff(name: str) -> None:
    # Bounded at 10 s with the result unchecked, as gracefulStopVM does;
    # contract 17 pins what follows the poweroff.
    try:
        subprocess.run(
            ["tart", "exec", name, "sudo", "systemctl", "poweroff"],
            capture_output=True, timeout=10,
        )
    except subprocess.TimeoutExpired:
        pass


def _previous_boot_journal(stop: Callable[[str], None]) -> Iterator[str]:
    """Boot a fresh softnet VM, record its boot ID, sync the journal, end
    the boot with `stop`, boot again, and yield the journal messages of the
    ended boot (journalctl -o cat)."""
    name = f"contract18-{secrets.token_hex(2)}"
    registry.append("sandbox", name)
    try:
        subprocess.run(["tart", "pull", TEMPLATE], check=True, timeout=300)
        subprocess.run(["tart", "clone", TEMPLATE, name], check=True, timeout=60)
        # ExitStack unwinds in reverse, so the VM is stopped before softnet's
        # PATH dir and the log dir are removed.
        with contextlib.ExitStack() as stack:
            env = stack.enter_context(contract_softnet_env())
            tmp = stack.enter_context(tempfile.TemporaryDirectory(prefix="c18-"))
            log_path = Path(tmp) / "tart-run.log"
            proc = start_softnet_run(name, env=env, log_path=log_path)
            stack.callback(stop_if_running, name, proc)
            wait_exec_ready(name, proc=proc, timeout=120, log_path=log_path)

            boot_id = _exec(name, "cat", "/proc/sys/kernel/random/boot_id").strip().replace("-", "")
            _exec(name, "sudo", "journalctl", "--sync")

            stop(name)
            rc = proc.wait(timeout=60)
            assert rc == 0, f"tart run exited {rc}\n{read_run_log(log_path)}"

            proc = start_softnet_run(name, env=env, log_path=log_path)
            stack.callback(stop_if_running, name, proc)
            wait_exec_ready(name, proc=proc, timeout=120, log_path=log_path)

            boots = _exec(name, "sudo", "journalctl", "--list-boots", "--no-pager", "-q")
            assert boot_id in boots, (
                f"synced boot {boot_id} missing from the journal:\n{boots}"
            )
            yield _exec(
                name, "sudo", "journalctl", "-b", boot_id, "--no-pager", "-o", "cat",
            )
    finally:
        subprocess.run(["tart", "delete", name], capture_output=True, timeout=30)
        registry.remove("sandbox", name)


@pytest.fixture
def tart_stopped_boot_journal() -> Iterator[str]:
    yield from _previous_boot_journal(_tart_stop)


@pytest.fixture
def powered_off_boot_journal() -> Iterator[str]:
    yield from _previous_boot_journal(_guest_poweroff)


@pytest.mark.contract
@pytest.mark.timeout(400)
def test_tart_stop_crashes_guest(tart_stopped_boot_journal):
    journal = tart_stopped_boot_journal
    found = [line for line in CLEAN_SHUTDOWN_LINES if line in journal]
    assert found == [], (
        f"`tart stop` now lets the guest shut down cleanly (journal has {found}). "
        f"cirruslabs/tart#582 / #659 may be fixed; reconsider devm's in-guest "
        f"poweroff stop path.\n=== journal tail ===\n"
        + "\n".join(journal.splitlines()[-30:])
    )


@pytest.mark.contract
@pytest.mark.timeout(400)
def test_poweroff_is_clean(powered_off_boot_journal):
    journal = powered_off_boot_journal
    missing = [line for line in CLEAN_SHUTDOWN_LINES if line not in journal]
    assert missing == [], (
        f"in-guest poweroff boot is missing clean-shutdown lines {missing}\n"
        f"=== journal tail ===\n" + "\n".join(journal.splitlines()[-30:])
    )
