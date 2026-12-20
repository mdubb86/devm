"""Bridge resilience: when the daemon's cached SSH_AUTH_SOCK is
empty, guest ssh fails cleanly, the daemon dedupe-logger emits
exactly one line, and the daemon itself keeps running.

Pins the "logs once per hour, no hot loop" guarantee from the
design's Review Focus — a hot log loop here would pass a crash-only
assertion.

The dedupe log is an INFO record in the daemon log (log.Print via
internal/host/hairpin_sni.go's hostDedupLogger), read with `devm logs`.
Exact message is defined in internal/host/sshagentbridge.go:
    "agent-bridge: SSH_AUTH_SOCK unresolvable project=<projectID>"

Why we clear the daemon cache rather than unset Mac's env: the
system-domain daemon never reads Mac's launchd env (it can't —
`launchctl asuser` needs root). The CLI publishes SSH_AUTH_SOCK on
every `devm start`; clearing the cache via /env/ssh-auth-sock is
the direct way to reproduce the "resolver returned empty" state
tested here.
"""
from __future__ import annotations

import time
from datetime import datetime, timezone

import pytest

from helpers import (
    clear_daemon_ssh_auth_sock,
    e2e_project,
    local_sshd_target,
)
from helpers.daemon_log import daemon_log_msgs
from helpers.slot import DEVM_E2E_BIN

pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_mac_agent_missing():
    with e2e_project("ssh-no-agent") as p, local_sshd_target() as alias:
        p.set_devm_yaml({"ssh": [alias]})
        p.start()

        needle = f"agent-bridge: SSH_AUTH_SOCK unresolvable project={p.vm_name}"
        t0 = datetime.now(timezone.utc)

        clear_daemon_ssh_auth_sock()
        res = p.run_in_guest(
            ["ssh", "-o", "ConnectTimeout=5", alias, "true"],
            check=False,
        )
        assert res.returncode != 0, "ssh must fail when agent unreachable"

        # Poll briefly for the line to land.
        deadline = time.time() + 5.0
        count, delta = 0, ""
        while time.time() < deadline:
            msgs = daemon_log_msgs(str(DEVM_E2E_BIN), t0)
            count, delta = sum(needle in m for m in msgs), "\n".join(msgs)
            if count >= 1:
                break
            time.sleep(0.25)
        assert count == 1, (
            f"dedupe-logger must emit exactly 1 line for a single "
            f"guest ssh (hot-loop guard). got {count} occurrences of "
            f"{needle!r} in the daemon log. delta=\n{delta}"
        )

        # Daemon still responsive — a benign status call succeeds.
        res = p.mac_cmd([str(DEVM_E2E_BIN), "status"])
        assert res.returncode == 0, (
            f"daemon must not crash on SSH_AUTH_SOCK='': "
            f"stdout={res.stdout!r} stderr={res.stderr!r}"
        )
