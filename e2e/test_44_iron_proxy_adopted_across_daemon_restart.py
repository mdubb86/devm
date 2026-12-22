"""44: iron-proxy survives `devm service restart` (adoption round-trip).

Iron-proxy is intentionally setsid'd on spawn so it outlives daemon
death — the running VM keeps egress enforcement even if the daemon
crashes. On daemon startup, DiscoverIronProxies + Supervisor.Adopt
re-attach to the still-running process so the daemon's VM stop and
/project/vm-status behave correctly post-restart instead of orphaning it.

What this pins:
  - Cold-start spawns one iron-proxy whose config path encodes the
    project_id (`<runtime_dir>/iron-proxy/<slug>.yaml`).
  - `devm service restart` does NOT kill iron-proxy (same PID before
    and after).
  - The guest-API listener (`:81`, serving /pop, /passthrough,
    /refresh-bundle, /recipes and /snapshot) is reachable from
    inside the running guest after the daemon restart — proves the
    adopt path re-binds it and re-pushes softnet's forward-targets so
    guest-initiated flows survive a restart. Without this, every devm
    command from the guest hits `connection refused` on the stale port
    the pre-restart daemon had bound.
  - `devm passthrough` succeeds end-to-end from inside the guest after
    the daemon restart — proves the adopt path rehydrates
    `cache.MacCwd` from the persisted StateSnapshot. Without this,
    every guest passthrough request returns 412 "project not
    started" because the precondition check reads a cache field that
    stays empty across the restart otherwise. Strictly stronger than
    the /dev/tcp probe above (which only proves listeners are
    reachable, not that request handlers can serve their preconditions).
  - A guest request made after the restart shows up in `devm logs
    --source iron-proxy`: the adopted iron-proxy's output still reaches
    its log store, which it writes through the setsid shim, not the
    daemon.
  - The post-restart daemon can `teardown` cleanly — the adopted
    process is stopped, not orphaned.

What it doesn't cover (tested elsewhere):
  - Egress enforcement itself -> test_43.
  - Adoption when the prior daemon crashed (vs. a clean restart):
    not pinned; same code path though, since `service restart` does
    a stop+start with no graceful handoff.
"""
from __future__ import annotations

import json
import subprocess
import time
from datetime import datetime, timezone

import pytest

from helpers.daemon_log import proxy_records
from helpers.wait import wait_until

pytestmark = pytest.mark.devm


def _iron_proxy_pid_for(project_id: str) -> int | None:
    """Return the PID of the iron-proxy process for this project, or None."""
    r = subprocess.run(
        ["ps", "-axo", "pid=,command="],
        capture_output=True, text=True, check=True,
    )
    needle = f"/iron-proxy/{project_id}.yaml"
    for line in r.stdout.splitlines():
        if needle in line:
            return int(line.strip().split(None, 1)[0])
    return None


@pytest.mark.timeout(420)
@pytest.mark.slow
def test_iron_proxy_survives_daemon_restart(devm, workspace, sandbox_name):
    workspace.write_devmyaml(
        no_repo=True,
        services={"sleep": {"exec": ["/bin/sleep", "infinity"], "restart": "always"}},
        network={"allow": ["httpbin.org"]},
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  true\n"
        "}\n"
    )

    # Cold-start: spawns iron-proxy as part of the start.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    pid_before = _iron_proxy_pid_for(workspace.slug)
    assert pid_before is not None, \
        f"iron-proxy should be running for project {workspace.slug!r} after cold-start"

    # Restart the daemon. `service restart` shells out to sudo
    # internally for the launchctl kickstart; the sudo_capable
    # fixture has already verified the env can prompt.
    r = subprocess.run(
        [devm.path, "service", "restart"],
        capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"service restart failed:\n{r.stderr.decode()}"
    restarted = datetime.now(timezone.utc)

    # `service restart` returns once the new daemon answers /health,
    # which it does only after its adoption pass.

    pid_after = _iron_proxy_pid_for(workspace.slug)
    assert pid_after == pid_before, (
        f"iron-proxy PID changed across daemon restart: "
        f"before={pid_before} after={pid_after} — adoption failed"
    )

    # Softnet-listener rebind on adopt. The softnet child process
    # survived the daemon restart and still holds its last
    # forward-target push from the OLD daemon — the port it forwards
    # :81 to is the OLD daemon's guest-API listener, now dead. The
    # adopt path (internal/host/host_adopt.go) must re-bind a fresh
    # listener AND re-push softnet's forward map, or every devm-initiated
    # call from the guest hits connection refused.
    probe = subprocess.run(
        [devm.path, "exec", "bash", "-c", "exec 3<>/dev/tcp/192.168.127.1/81"],
        cwd=str(workspace.path), capture_output=True, timeout=15,
    )
    assert probe.returncode == 0, (
        f"softnet :81 (guest API) unreachable from guest after daemon restart:\n"
        f"{probe.stderr.decode()}\n"
        "The adopt path in internal/host/host_adopt.go must re-bind "
        "the guest-API listener and re-push softnet's forward-target map."
    )

    # Cache-state rehydrate. `devm passthrough` hits /passthrough on the
    # softnet :81 forward, whose handler reads cache.ProjectRow.MacCwd
    # and rejects with 412 "project not started" if empty. MacCwd is
    # stamped once at the start and no watchdog check reconciles it,
    # so a fresh-daemon cache keeps it empty across a restart unless
    # rehydrateCacheFromStateSnapshots restores it from the persisted
    # StateSnapshot. This is a strict superset of the /dev/tcp probe:
    # the probe proves the port is reachable, this proves the handler
    # can serve real requests with correct state.
    passthrough = subprocess.run(
        [devm.path, "exec", "devm", "passthrough", "1m", "--reason", "post-restart adopt smoke"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert passthrough.returncode == 0, (
        f"devm passthrough failed after daemon restart (rc={passthrough.returncode}):\n"
        f"stdout: {passthrough.stdout.decode()!r}\n"
        f"stderr: {passthrough.stderr.decode()!r}\n"
        "The adopt path must rehydrate cache.MacCwd from the persisted "
        "StateSnapshot — otherwise every guest passthrough request "
        "returns 412 until the user runs `devm start` again."
    )

    # The adopted iron-proxy's audit lines keep reaching its log store.
    # The request's outcome is not what this pins, only that iron-proxy
    # saw it; the entry is written as the response completes, so it may
    # land just after curl returns.
    curl = subprocess.run(
        [devm.path, "exec", "--", "curl", "-s", "-o", "/dev/null", "--max-time", "15",
         "https://httpbin.org/get"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    entries: list[dict] = []

    def audited() -> bool:
        entries[:] = proxy_records(devm.path, workspace.vm_name, restarted)
        return any((e.get("audit") or {}).get("host") == "httpbin.org" for e in entries)

    try:
        wait_until(audited, "an iron-proxy audit entry for httpbin.org after the restart",
                   timeout=15, interval=0.5)
    except AssertionError as e:
        raise AssertionError(
            f"{e}\ncurl rc={curl.returncode} stderr={curl.stderr.decode()!r}\n"
            "iron-proxy entries since the restart:\n"
            + "\n".join(json.dumps(x) for x in entries[-30:])
        ) from e

    # Adopted process can be stopped via the regular teardown path.
    r = subprocess.run(
        [devm.path, "teardown", "--yes"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"teardown after restart failed:\n{r.stderr.decode()}"

    # And iron-proxy is actually gone (SIGTERM delivered, process exited).
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline:
        if _iron_proxy_pid_for(workspace.slug) is None:
            break
        time.sleep(0.2)
    assert _iron_proxy_pid_for(workspace.slug) is None, \
        "iron-proxy still running after teardown of adopted process"
