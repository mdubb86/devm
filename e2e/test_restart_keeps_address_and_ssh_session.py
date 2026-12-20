"""A daemon restart keeps a running project's address, and an ssh
session open across it stays alive.

On restart the operator hands the host the addresses its book holds,
and the host adopts each running project on its own address, so the
softnet listeners an open `devm shell` rides on are never moved.

  1. Start a project.
  2. Open `devm shell -- sh -c 'echo ready; exec sleep 120'` in the
     background and wait for its "ready" line: the session is connected.
  3. Record `<project>.<tld>`'s address from the daemon's DNS.
  4. Restart the e2e daemon (`devm service restart`, as
     test_100_daemon_restart_seam does).
  5. The address is unchanged, the background shell is still alive,
     and a new `devm shell -- true` succeeds.
"""
from __future__ import annotations

import selectors
import subprocess

import pytest

from helpers.direct import dig_a, dns_addr
from helpers.slot import TLD

# How long the background shell may take to connect and print its
# ready line.
READY_TIMEOUT = 60

pytestmark = pytest.mark.devm


def _wait_ready(session: subprocess.Popen) -> None:
    """Block until the session prints its ready line, failing after
    READY_TIMEOUT seconds or if it exits first."""
    sel = selectors.DefaultSelector()
    sel.register(session.stdout, selectors.EVENT_READ)
    try:
        if not sel.select(timeout=READY_TIMEOUT):
            raise AssertionError(f"the background shell printed nothing within {READY_TIMEOUT}s")
        line = session.stdout.readline()
    finally:
        sel.close()
    assert line.strip() == b"ready", (
        f"the background shell did not connect: printed {line!r}, rc={session.poll()} "
        f"stderr={session.stderr.read().decode() if session.poll() is not None else ''!r}"
    )


def _address(slug: str) -> str:
    ip = dig_a(f"{slug}.{TLD}", *dns_addr())
    assert ip.startswith("127.42.0."), f"{slug}.{TLD} answered {ip!r}"
    return ip


@pytest.mark.timeout(420)
def test_restart_keeps_address_and_ssh_session(devm, workspace, devm_path):
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    session = subprocess.Popen(
        [devm.path, "shell", "--", "sh", "-c", "echo ready; exec sleep 120"],
        cwd=str(workspace.path),
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
    )
    try:
        _wait_ready(session)
        ip_before = _address(workspace.slug)

        r = subprocess.run(
            [devm_path, "service", "restart"],
            capture_output=True, timeout=60,
        )
        assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"

        ip_after = _address(workspace.slug)
        assert ip_after == ip_before, (
            f"{workspace.slug}.{TLD} moved across the restart: {ip_before} -> {ip_after}"
        )
        assert session.poll() is None, (
            f"the background shell died across the restart: rc={session.returncode} "
            f"stderr={session.stderr.read().decode()!r}"
        )

        r = subprocess.run(
            [devm.path, "shell", "--", "true"],
            cwd=str(workspace.path), stdin=subprocess.DEVNULL,
            capture_output=True, timeout=60,
        )
        assert r.returncode == 0, f"a new shell after the restart failed:\n{r.stderr.decode()}"
    finally:
        session.kill()
        session.wait(timeout=10)
