"""Tart-backed sandbox fixture and helpers.

Replaces the deleted helpers/sbx.py from the sbx era. Provides:
  - TartSandbox: thin wrapper with exec/ip/state primitives
  - Used by the tart_sandbox fixture in conftest.py
"""
from __future__ import annotations

import json
import subprocess
import time
from dataclasses import dataclass
from pathlib import Path


@dataclass
class TartSandbox:
    """Handle for a Tart VM brought up by `devm shell`."""
    name: str

    def exec(self, *argv: str, timeout: float = 60.0) -> "ExecResult":
        """Run a command inside the VM via `tart exec`.

        Retries ONCE on tart-guest-agent's specific gRPC transport
        flakes ("Transport became inactive" / "SendHeader called
        multiple times" — both HTTP/2 issues on the agent's RPC
        channel). Any other non-zero exit is returned as-is; a
        legitimate command failure must reach the caller.
        """
        r = subprocess.run(
            ["tart", "exec", self.name, *argv],
            capture_output=True, timeout=timeout,
        )
        result = ExecResult(
            stdout=r.stdout.decode(errors="replace"),
            stderr=r.stderr.decode(errors="replace"),
            exit_code=r.returncode,
        )
        if _is_transport_flake(result):
            time.sleep(2)
            r = subprocess.run(
                ["tart", "exec", self.name, *argv],
                capture_output=True, timeout=timeout,
            )
            result = ExecResult(
                stdout=r.stdout.decode(errors="replace"),
                stderr=r.stderr.decode(errors="replace"),
                exit_code=r.returncode,
            )
        return result

    def exec_shell(self, script: str, timeout: float = 60.0) -> "ExecResult":
        """Run a shell script inside the VM via `tart exec bash -c '...'`."""
        return self.exec("bash", "-c", script, timeout=timeout)

    def ip(self) -> str:
        """Return the VM's current IP, asked of tart-guest-agent
        (`--resolver=agent`, as devm's Tart.IP does: the default resolver
        cannot see a softnet guest). Empty string when `tart ip` exits
        non-zero; subprocess.TimeoutExpired propagates if it runs past 10 s."""
        r = subprocess.run(
            ["tart", "ip", self.name, "--resolver=agent"],
            capture_output=True, timeout=10,
        )
        if r.returncode != 0:
            return ""
        return r.stdout.decode().strip()

    def state(self) -> str:
        """Return 'absent' / 'stopped' / 'running'. Raises when tart list
        fails or prints something unreadable: a broken check never reads
        as 'absent'."""
        r = subprocess.run(
            ["tart", "list", "--format=json"],
            capture_output=True, text=True, timeout=10,
        )
        if r.returncode != 0:
            raise RuntimeError(f"tart list failed (rc={r.returncode}): {r.stderr.strip()}")
        try:
            entries = json.loads(r.stdout)
        except ValueError as e:
            raise RuntimeError(f"tart list printed unreadable JSON ({e}): {r.stdout[:200]!r}") from e
        for e in entries:
            if e["Name"] == self.name:
                return "running" if e["State"].lower() == "running" else "stopped"
        return "absent"

    def wait_running(self, timeout: float = 60.0) -> bool:
        """Poll until state == 'running' or timeout."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if self.state() == "running":
                return True
            time.sleep(1.0)
        return False

    def wait_state(self, expected: str, timeout: float = 30.0) -> str:
        """Poll `state()` until it matches `expected` or timeout expires.
        Returns the final observed state (whether or not it matched).

        Use in place of two-step "wait then assert" patterns that call
        `state()` twice (once for the check, once for the error message)
        — those double-calls race the VM transitioning between the two
        polls and can produce "expected 'X' == 'X'" style failures where
        the state changed between the assertion and the error format.
        """
        deadline = time.monotonic() + timeout
        current = self.state()
        while time.monotonic() < deadline:
            current = self.state()
            if current == expected:
                return current
            time.sleep(0.5)
        return current


def start_softnet_run(
    name: str, *, env: dict, log_path: Path, extra_args: tuple[str, ...] = (),
) -> subprocess.Popen:
    """Start `tart run --no-graphics --net-softnet <extra_args> <name>` in
    the background under `env` (from helpers.softnet.contract_softnet_env).

    tart run's stdout and stderr are appended to log_path, so one log
    holds every boot of the VM; put its contents in failure messages
    (read_run_log) -- it is where tart and softnet say why a boot died.
    """
    with open(log_path, "ab") as log:
        return subprocess.Popen(
            ["tart", "run", "--no-graphics", "--net-softnet", *extra_args, name],
            stdout=log, stderr=subprocess.STDOUT, env=env,
        )


class TartRunDidNotExit(AssertionError):
    """A VM's tart run outlived `tart stop` and had to be killed."""


def stop_if_running(name: str, proc: subprocess.Popen) -> None:
    """Cleanup for a test's own VM: `tart stop` it if its tart run is still
    alive, and reap the process. Not a clean shutdown (see contract 18).

    If tart run is still alive 30 s after `tart stop`, kill it and raise
    TartRunDidNotExit: the VM is gone either way, but the hang is reported.
    """
    if proc.poll() is None:
        subprocess.run(["tart", "stop", name], capture_output=True, timeout=30)
    try:
        proc.wait(timeout=30)
    except subprocess.TimeoutExpired:
        proc.kill()
        proc.wait()
        raise TartRunDidNotExit(
            f"tart run for {name} was still alive 30s after `tart stop`; killed it"
        )


def read_run_log(log_path: Path) -> str:
    return log_path.read_text(errors="replace") or "(tart run wrote nothing)"


def wait_exec_ready(
    name: str, *, proc: subprocess.Popen, timeout: float, log_path: Path,
) -> None:
    """Poll `tart exec <name> true` until it succeeds; fail with the tart
    run log if it does not within `timeout`, or as soon as `proc` (the
    VM's tart run) exits. Each attempt is bounded at 3 s, as devm's
    waitVMExecReady does, so a hung agent call is a failed attempt rather
    than a stalled poll."""
    deadline = time.monotonic() + timeout
    last = ""
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            raise AssertionError(
                f"tart run for {name} exited {proc.returncode} before the VM "
                f"accepted `tart exec`\n"
                f"=== tart run output ===\n{read_run_log(log_path)}"
            )
        try:
            r = subprocess.run(
                ["tart", "exec", name, "true"], capture_output=True, timeout=3,
            )
            if r.returncode == 0:
                return
            last = f"exit={r.returncode} stderr={r.stderr.decode(errors='replace').strip()!r}"
        except subprocess.TimeoutExpired:
            last = "attempt timed out after 3s"
        time.sleep(1)
    raise AssertionError(
        f"{name} never accepted `tart exec` within {timeout}s (last: {last})\n"
        f"=== tart run output ===\n{read_run_log(log_path)}"
    )


@dataclass
class ExecResult:
    stdout: str
    stderr: str
    exit_code: int

    @property
    def ok(self) -> bool:
        return self.exit_code == 0


_TRANSPORT_FLAKE_MARKERS = (
    "Transport became inactive",
    "unavailable (14)",
    "SendHeader called multiple times",
    "internal error (13)",
)


def _is_transport_flake(r: "ExecResult") -> bool:
    """Detect tart-guest-agent's gRPC transport flakes — HTTP/2
    connection drops or header-send races on the guest-side RPC
    channel. Mirrors `tart.IsTransportInactive` in the Go layer.
    """
    if r.exit_code == 0:
        return False
    return any(m in r.stderr for m in _TRANSPORT_FLAKE_MARKERS)
