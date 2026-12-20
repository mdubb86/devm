"""Devm CLI wrapper for non-interactive subcommands.

Interactive `devm shell` goes through helpers.shell.Shell (pexpect).
Everything else (reconcile, stop, teardown, status, ...) is plain
subprocess with explicit timeouts. Non-zero exit raises DevmError
with the full stdout/stderr so debugging is straightforward.
"""
from __future__ import annotations
import json
import re
import subprocess

import pexpect

from . import slot


class DevmError(RuntimeError):
    def __init__(self, args: list[str], returncode: int, stdout: str, stderr: str):
        self.args = args
        self.returncode = returncode
        self.stdout = stdout
        self.stderr = stderr
        super().__init__(
            f"{' '.join(args)} -> exit {returncode}\nstdout: {stdout}\nstderr: {stderr}"
        )


def _exit_status(child: pexpect.spawn, timeout: float) -> int:
    """Read child to the end and wait for it to exit, returning its exit
    status, or -1 if a signal ended it. Closing a child that is still
    running kills it, and devm can still be exiting after its last line,
    so this waits for the exit before closing."""
    child.expect(pexpect.EOF, timeout=timeout)
    child.wait()
    child.close()
    return child.exitstatus if child.exitstatus is not None else -1


class Devm:
    def __init__(self, path: str, cwd: str | None = None):
        self.path = path
        self.cwd = cwd

    @classmethod
    def from_env(cls, cwd: str | None = None) -> "Devm":
        """Devm bound to the bootstrapped e2e binary (see `just e2e-bootstrap`)."""
        return cls(str(slot.DEVM_E2E_BIN), cwd=cwd)

    def _run(self, args: list[str], timeout: float, check: bool = True) -> subprocess.CompletedProcess:
        full = [self.path, *args]
        p = subprocess.run(full, capture_output=True, timeout=timeout, cwd=self.cwd, check=False)
        if check and p.returncode != 0:
            raise DevmError(full, p.returncode, p.stdout.decode(), p.stderr.decode())
        return p

    # --- subcommands ---

    def reconcile(
        self,
        *,
        yes: bool = False,
        json_out: bool = False,
        timeout: float = 90.0,
        check: bool = True,
    ) -> subprocess.CompletedProcess:
        args = ["reconcile"]
        if yes:
            args.append("--yes")
        if json_out:
            args.append("--json")
        return self._run(args, timeout=timeout, check=check)

    def stop(
        self,
        *,
        skip_snapshot: bool = False,
        timeout: float = 30.0,
        check: bool = True,
    ) -> subprocess.CompletedProcess:
        args = ["stop"]
        if skip_snapshot:
            args.append("--skip-snapshot")
        return self._run(args, timeout=timeout, check=check)

    def teardown(
        self,
        *,
        yes: bool = False,
        skip_snapshot: bool = False,
        timeout: float = 30.0,
        check: bool = True,
    ) -> subprocess.CompletedProcess:
        args = ["teardown"]
        if yes:
            args.append("--yes")
        if skip_snapshot:
            args.append("--skip-snapshot")
        return self._run(args, timeout=timeout, check=check)

    def secret_delete(self, name: str, *, timeout: float = 15.0) -> None:
        """Run `devm secret delete <name>`. A secret that was never set
        (rc 1, stderr exactly "secret not found") is accepted, so a test
        that fails before setting its secret still cleans up quietly;
        any other non-zero exit raises DevmError."""
        full = [self.path, "secret", "delete", name]
        p = subprocess.run(full, capture_output=True, text=True, timeout=timeout, cwd=self.cwd)
        if p.returncode == 0:
            return
        if p.returncode == 1 and p.stderr.strip() == "secret not found":
            return
        raise DevmError(full, p.returncode, p.stdout, p.stderr)

    def snapshot(
        self,
        verb: str,
        name: str | None = None,
        *extra: str,
        timeout: float = 120.0,
        check: bool = True,
    ) -> subprocess.CompletedProcess:
        """Dispatch `devm snapshot <verb>` with optional name and extra args.

        verb is one of 'create', 'restore', 'list', 'prune', 'show'.
        Returns the CompletedProcess; raises DevmError on non-zero exit
        when check is True (consistent with other Devm methods).
        """
        args = ["snapshot", verb]
        if name is not None:
            args.append(name)
        args.extend(extra)
        return self._run(args, timeout=timeout, check=check)

    def approve(self, *, timeout: float = 30.0) -> subprocess.CompletedProcess:
        """Run `devm approve` under a real pty so the TTY-gate accepts
        the "y" answer. `devm approve` refuses piped stdin by design
        (scripts cannot self-approve), so we drive it with pexpect.
        Raises DevmError on non-zero exit.
        """
        full = [self.path, "approve"]
        child = pexpect.spawn(
            self.path, ["approve"], cwd=self.cwd,
            encoding="utf-8", timeout=timeout, dimensions=(40, 200),
        )
        try:
            idx = child.expect([
                re.compile(r"Approve these changes\?\s*\[y/N\]\s*"),
                r"devm\.yaml is already approved",
                pexpect.EOF,
            ], timeout=timeout)
            out = (child.before or "") + (child.after if idx != 2 else "")
            if idx == 0:
                child.sendline("y")
            rc = _exit_status(child, timeout)
            out += child.before or ""
        finally:
            if child.isalive():
                child.close(force=True)
        if rc != 0:
            raise DevmError(full, rc, out, "")
        return subprocess.CompletedProcess(args=full, returncode=0, stdout=out.encode(), stderr=b"")

    def project_adopted(self) -> bool:
        """The daemon is up, matches this CLI, and reports this project's
        VM running with its iron-proxy ok: what a reinstalled or restarted
        daemon shows once it has adopted a running project."""
        r = subprocess.run([self.path, "status", "--json"], cwd=self.cwd,
                           capture_output=True, text=True, timeout=30)
        if r.returncode != 0:
            return False
        body = json.loads(r.stdout)
        project = body.get("project") or {}
        return (body["daemon"]["running"] and body["daemon"]["fingerprint_matches_cli"]
                and project.get("state") == "running"
                and (project.get("iron_proxy") or {}).get("status") == "ok")

    def passthrough_approve(self, *, answer: str = "y", timeout: float = 30.0) -> subprocess.CompletedProcess:
        """Run `devm passthrough approve` under a real pty and answer its
        prompt. Like `devm approve`, it refuses piped stdin. Returns the
        CompletedProcess with the combined output; never raises, so a
        caller can assert a refusal (no pending request) too.
        """
        full = [self.path, "passthrough", "approve"]
        child = pexpect.spawn(
            self.path, ["passthrough", "approve"], cwd=self.cwd,
            encoding="utf-8", timeout=timeout, dimensions=(40, 200),
        )
        out = ""
        try:
            idx = child.expect([
                re.compile(r"Open egress passthrough for \S+\? \[y/N\]\s*"),
                pexpect.EOF,
            ], timeout=timeout)
            out = (child.before or "") + (child.after if idx == 0 else "")
            if idx == 0:
                child.sendline(answer)
            rc = _exit_status(child, timeout)
            out += child.before or ""
        finally:
            if child.isalive():
                child.close(force=True)
        return subprocess.CompletedProcess(args=full, returncode=rc, stdout=out.encode(), stderr=b"")

    def status(
        self,
        *,
        json_out: bool = False,
        live: bool = False,
        timeout: float = 20.0,
    ) -> subprocess.CompletedProcess:
        args = ["status"]
        if json_out:
            args.append("--json")
        if live:
            args.append("--live")
        return self._run(args, timeout=timeout)
