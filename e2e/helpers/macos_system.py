"""sudo and naming for the `contract_system` pins.

`just e2e-contract-system` primes the sudo timestamp and keeps it warm, so
these tests run every privileged step as `sudo -n`: a missing timestamp
fails the test at once instead of hanging on a prompt pytest has captured.

What a pin creates on the system is named with PREFIX, except the lo0
aliases, which come from LO0_TEST_ALIASES. e2e/scripts/sweep.sh
(purge_contract_system_leftovers) uses both to find and remove whatever a
killed run left behind, and neither can collide with devm's own
certificates, resolver files, launchd labels, temp dirs or lo0 pool.
"""
from __future__ import annotations

import secrets
import signal
import subprocess
import tempfile
from pathlib import Path

import pytest

PREFIX = "devmcontract"

# The lo0 aliases the loopback pins create; shared with sweep.sh.
LO0_TEST_ALIASES = tuple(
    line for line in
    (Path(__file__).resolve().parents[1] / "scripts" / "contract-lo0-aliases").read_text().splitlines()
    if line and not line.startswith("#")
)

# How long a stopped sudo gets to relay SIGTERM to its root command and exit.
_STOP_GRACE = 10


def unique_label() -> str:
    return f"{PREFIX}{secrets.token_hex(4)}"


def make_workdir() -> Path:
    """A fresh temp dir the sweep recognises. Short base: sun_path is 104
    bytes on macOS."""
    return Path(tempfile.mkdtemp(prefix=f"{PREFIX}-", dir="/tmp"))


def _descendants(pid: int) -> list[int]:
    """pid's descendants, deepest first."""
    out = subprocess.run(["pgrep", "-P", str(pid)], capture_output=True, text=True,
                         timeout=10, check=False).stdout
    found: list[int] = []
    for child in (int(p) for p in out.split()):
        found.extend(_descendants(child))
        found.append(child)
    return found


def stop_sudo(proc: subprocess.Popen) -> None:
    """Stop a `sudo` process and the root command under it.

    SIGTERM to sudo is relayed to its command; SIGKILL is not, and the user
    cannot signal the root command directly. So: SIGTERM, wait, and if sudo
    is still there, SIGKILL its root descendants through `sudo -n kill`
    before killing sudo itself."""
    if proc.poll() is not None:
        return
    proc.send_signal(signal.SIGTERM)
    try:
        proc.wait(timeout=_STOP_GRACE)
        return
    except subprocess.TimeoutExpired:
        pass
    stuck = _descendants(proc.pid)
    if stuck:
        killed = subprocess.run(["sudo", "-n", "kill", "-KILL", *map(str, stuck)],
                                capture_output=True, text=True, timeout=30, check=False)
        if killed.returncode != 0:
            raise RuntimeError(f"could not kill root processes {stuck} under sudo "
                               f"pid {proc.pid}: {killed.stderr.strip()}")
    proc.kill()
    proc.wait(timeout=_STOP_GRACE)


def sudo(*args: str, timeout: float = 30) -> subprocess.CompletedProcess:
    """`sudo -n args`; returncode is the caller's to check. A timeout or an
    interrupt never leaves the root command running."""
    proc = subprocess.Popen(
        ["sudo", "-n", *args], stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
    )
    try:
        out, err = proc.communicate(timeout=timeout)
    except BaseException:
        stop_sudo(proc)
        raise
    return subprocess.CompletedProcess(proc.args, proc.returncode, out, err)


def require_sudo() -> None:
    probe = sudo("true")
    if probe.returncode != 0:
        pytest.fail(
            "contract_system pins need a cached sudo timestamp; run them with "
            f"`just e2e-contract-system` (sudo -n said: {probe.stderr.strip()!r})"
        )
