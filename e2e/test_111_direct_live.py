"""111: `direct: true` live add + live withdraw via `devm reconcile` —
no shell, no teardown, no VM bounce.

Modeled on test_92_iron_proxy_reconcile.py (edit devm.yaml → `devm
reconcile` → assert new behavior live, on the SAME running VM,
tart-PID-unchanged bounce proof) crossed with a probe of the daemon's
`/routes` endpoint, and reuses test_91_docker.py's docker-in-VM scaffold.
The design doc's `KindServiceDirectChange` bucket is `BucketLive` with
a real `ApplyLive` path (NOT the "classified live but silently
deferred to next cold-start" trap `KindPortAdd` falls into) — this
test is the proof that flipping `direct` takes effect on the spot.

A real CONTAINER is required (not a host process): only a
container-published port traverses Docker's own forward-hook DNAT. A
tiny `busybox nc` listener (see test_110) is started ONCE, published
on the service's declared port, and left running for the whole test —
the thing that changes across reconciles is purely softnet's
route/DNS state around it, isolating the assertions to the live-apply
path itself.

Sequence:
  1. `devm start` with `docker: true` + a service that has a hostname
     but `direct: false` (proxied — the default). Baseline: DNS
     answers the project's pool IP (`127.42.0.N`).
  2. Start the `nc` listener container, published at the declared port.
  3. Flip `direct: true`, `devm reconcile` (no shell). Assert: the
     daemon's route is marked direct; Mac-side DNS still answers the
     pool IP; in-guest DNS answers loopback for the hostname (softnet's
     direct set, so guest traffic stays in-guest); the port's banner is
     readable from the Mac.
  4. Flip back to `direct: false`, `devm reconcile`. Assert: the route
     is no longer direct; Mac-side DNS still answers the pool IP;
     in-guest DNS is back to softnet's hairpin address (192.0.2.2).
     The port stays exposed on the pool IP either way:
     `computeExposeMap` exposes every service with a hostname and a
     port, so `direct:` changes routing and guest DNS, not Mac
     reachability.

Throughout, the VM's `tart run` PID is checked unchanged (mirrors
test_92's bounce-proof) — direct changes must never recreate the VM.

What this pins:
  - Live add: route flag + in-guest DNS change, all without
    `devm shell`/teardown; the service is reachable from the Mac.
  - Live withdraw: the same two signals revert — the guest resolver
    actually answers differently, not just the config.
  - No VM bounce for either direction.

What it doesn't cover (tested elsewhere):
  - Cold-start-time correctness (routes/nft/split-horizon
    freshly provisioned) — test_110.
  - Persistence across `devm stop`/reboot and the docker-vs-host-process
    firewall gate — test_112.
  - `direct: true` without hostname validation — test_113.
"""
from __future__ import annotations

import subprocess
import time

import pytest
import yaml

from helpers import pool_ip
from helpers.direct import (
    BANNER,
    dig_a as _dig_a,
    dns_addr as _dns_addr,
    get_routes as _get_routes,
    tcp_read_banner as _tcp_read_banner,
)
from helpers.exec_retry import devm_exec_with_retry

pytestmark = pytest.mark.devm

# Distinct from test_110's ports to avoid any port bleed if tests
# happen to run concurrently against distinct VMs.
DIRECT_PORT = 54422
CONTAINER_PORT = 9100

# softnet's in-guest .test answers (internal/softnet/contract.go):
# HostLoopIP for a direct hostname, InterceptedTestIP for every other.
GUEST_DIRECT_ANSWER = "127.0.0.1"
GUEST_HAIRPIN_ANSWER = "192.0.2.2"


def _tart_pid(vm_name: str) -> int | None:
    out = subprocess.run(
        ["pgrep", "-f", f"tart run.*{vm_name}"],
        capture_output=True, text=True,
    )
    if out.returncode != 0:
        return None
    pids = [line for line in out.stdout.strip().splitlines() if line]
    return int(pids[0]) if pids else None


def _route_for(project_id: str, hostname: str) -> dict:
    routes = _get_routes()
    entry = next(
        (e for e in routes.get(project_id, []) if e["hostname"] == hostname),
        None,
    )
    assert entry is not None, (
        f"no route for {hostname!r}: {routes.get(project_id)}"
    )
    return entry


def _guest_resolve(workspace, devm, hostname: str) -> str:
    """First address `getent hosts` returns inside the guest."""
    devm.approve()
    r = subprocess.run(
        [devm.path, "exec", "getent", "hosts", hostname],
        cwd=str(workspace.path), capture_output=True, text=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"in-guest getent hosts {hostname} failed (rc={r.returncode}):\n"
        f"stdout={r.stdout!r}\nstderr={r.stderr!r}"
    )
    return r.stdout.split()[0]


def _set_direct(workspace, devm, value: bool) -> None:
    cfg = yaml.safe_load(workspace.devm_yaml_path.read_text())
    cfg["services"]["nc"]["direct"] = value
    workspace.devm_yaml_path.write_text(yaml.safe_dump(cfg, sort_keys=False))
    devm.approve()


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_direct_live_add_and_withdraw(workspace, devm, sandbox_name):
    hostname = f"nc.{sandbox_name}.e2e.test"
    workspace.write_devmyaml(
        docker={"enabled": True},
        services={
            "nc": {"port": DIRECT_PORT, "hostname": hostname, "direct": False},
        },
    )

    devm.approve()
    start = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=480,
    )
    assert start.returncode == 0, (
        f"devm start failed:\nstderr={start.stderr.decode()!r}"
    )

    project_id = workspace.slug
    pool = pool_ip(project_id)
    pid_before = _tart_pid(workspace.vm_name)
    assert pid_before is not None, "expected a running tart process for the VM"

    dns_host, dns_port = _dns_addr()

    # ---- Baseline (direct: false): DNS answers the project's pool IP
    # ---- (same as direct — post-B3 there's no DNS-answer difference
    # ---- between the two modes). ----
    baseline = _dig_a(hostname, dns_host, dns_port)
    assert baseline == pool, (
        f"non-direct hostname {hostname!r} should resolve to the "
        f"project's pool IP {pool!r} before any direct flip; got "
        f"{baseline!r}"
    )

    # ---- Bring up the `nc` listener container ONCE, published at the
    # ---- declared port. Stays up for the rest of the test — only the
    # ---- firewall/DNS/route state around it changes. ----
    run = devm_exec_with_retry(
        devm.path,
        ["docker", "run", "-d", "--rm", "--name", "e2e-direct-live-nc",
         "-p", f"{DIRECT_PORT}:{CONTAINER_PORT}",
         "busybox", "sh", "-c",
         f"while true; do printf '%s' '{BANNER.decode()}' | "
         f"nc -l -p {CONTAINER_PORT}; done"],
        cwd=str(workspace.path), timeout=120,
    )
    assert run.returncode == 0, (
        f"docker run busybox nc failed: rc={run.returncode}\n"
        f"stderr={run.stderr.decode()!r}"
    )

    try:
        # ================= LIVE ADD =================
        _set_direct(workspace, devm, True)
        reconcile = devm.reconcile(yes=True, timeout=120)
        assert reconcile.returncode == 0, (
            f"devm reconcile (flip to direct) failed:\n"
            f"stdout={reconcile.stdout.decode()!r}\n"
            f"stderr={reconcile.stderr.decode()!r}"
        )

        entry = _route_for(project_id, hostname)
        assert entry.get("direct") is True, (
            f"route for {hostname!r} not marked direct after reconcile: "
            f"{entry}"
        )

        answer = _dig_a(hostname, dns_host, dns_port)
        assert answer == pool, (
            f"after live direct-add, DNS should answer the pool IP "
            f"{pool!r} for {hostname!r}; got {answer!r}"
        )

        guest_answer = _guest_resolve(workspace, devm, hostname)
        assert guest_answer == GUEST_DIRECT_ANSWER, (
            f"after live direct-add, in-guest DNS should answer "
            f"{GUEST_DIRECT_ANSWER} for {hostname!r}; got {guest_answer!r}"
        )

        deadline = time.time() + 30
        got = None
        while time.time() < deadline:
            got = _tcp_read_banner(pool, DIRECT_PORT, BANNER, timeout=3)
            if got == BANNER:
                break
            time.sleep(1)
        assert got == BANNER, (
            f"Mac could not read the expected banner from "
            f"{pool}:{DIRECT_PORT} after live direct-add (got {got!r}) "
            f"— expected reachable WITHOUT a shell/teardown"
        )

        assert _tart_pid(workspace.vm_name) == pid_before, (
            "VM was bounced by a live direct-add reconcile; it must "
            "apply live only"
        )

        # ================= LIVE WITHDRAW =================
        _set_direct(workspace, devm, False)
        reconcile = devm.reconcile(yes=True, timeout=120)
        assert reconcile.returncode == 0, (
            f"devm reconcile (flip back) failed:\n"
            f"stdout={reconcile.stdout.decode()!r}\n"
            f"stderr={reconcile.stderr.decode()!r}"
        )

        answer = _dig_a(hostname, dns_host, dns_port)
        assert answer == pool, (
            f"after live direct-withdraw, DNS should still answer the "
            f"pool IP {pool!r} for {hostname!r}; got {answer!r}"
        )

        entry = _route_for(project_id, hostname)
        assert not entry.get("direct"), (
            f"route for {hostname!r} still marked direct after "
            f"withdraw: {entry}"
        )

        guest_answer = _guest_resolve(workspace, devm, hostname)
        assert guest_answer == GUEST_HAIRPIN_ANSWER, (
            f"after live direct-withdraw, in-guest DNS should answer "
            f"softnet's hairpin {GUEST_HAIRPIN_ANSWER} for {hostname!r}; "
            f"got {guest_answer!r}"
        )

        assert _tart_pid(workspace.vm_name) == pid_before, (
            "VM was bounced by a live direct-withdraw reconcile; it "
            "must apply live only"
        )
    finally:
        subprocess.run(
            [devm.path, "exec", "docker", "rm", "-f", "e2e-direct-live-nc"],
            cwd=str(workspace.path), capture_output=True, timeout=30,
        )
