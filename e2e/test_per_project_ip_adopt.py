"""Start project A, note its allocated ProjectIP; kick the daemon
(`devm service restart`) and verify A keeps the SAME IP afterwards —
proves the operator hands the host the addresses its book holds on
daemon restart, and the host adopts A on its address instead of A
being given a new one (see docs/superpowers/specs/
2026-07-19-per-project-bind-isolation-design.md's "Daemon restart" bullet).

  - `devm service restart` (the same mechanism test_44 already pins for
    iron-proxy adoption) needs cached sudo credentials (Touch ID) to
    kick launchd — prime with `sudo -v` first if running this test
    standalone.
  - `devm status --all --json` carries no `project_ip` field
    (`wire.ProjectStatus` in internal/wire/status.go has none). Reads the operator's address book
    (helpers.pool.book_address) instead, the one place an address
    persists.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.pool import book_address

pytestmark = pytest.mark.devm


def _restart_daemon(devm_path: str) -> None:
    r = subprocess.run(
        [devm_path, "service", "restart"],
        capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()!r}"


@pytest.mark.timeout(420)
def test_project_ip_survives_daemon_restart(devm, workspace, devm_path):
    workspace.write_devmyaml()

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()!r}"

    ip_before = book_address(workspace.slug)
    assert ip_before and ip_before.startswith("127.42.0."), (
        f"unexpected ProjectIP before restart: {ip_before!r}"
    )

    _restart_daemon(devm_path)

    ip_after = book_address(workspace.slug)
    assert ip_after == ip_before, (
        f"ProjectIP changed across daemon restart: {ip_before!r} -> "
        f"{ip_after!r} — the host did not adopt the project on the "
        f"address the operator's book holds"
    )
