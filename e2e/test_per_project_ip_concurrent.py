"""Two projects declaring a `direct: true` service on the SAME port
(:5432) run concurrently, each reachable only at its own allocated
per-project loopback IP (127.42.0.N) — the "impossible before, works
after" case for per-project bind isolation (B3). Before this feature,
two projects claiming the same host-facing port collided fail-loud
(portclaims.go); after it, each project owns a distinct 127.42.0.N and
ports never collide. See
docs/superpowers/specs/2026-07-19-per-project-bind-isolation-design.md.

Adapted from the task-7 brief's sketch (do NOT invent APIs that don't
exist — see .superpowers/sdd/task-7-report.md for the full list):
  - `helpers.workspace.Workspace` has no `write_devmyaml_dict`; this
    uses the real `write_devmyaml(**sections)` signature instead.
  - `Devm()`/`Workspace()` take positional constructor args per
    helpers/devm.py and helpers/workspace.py (path/cwd, path/slug/
    vm_name) — not zero-arg constructors. This test needs TWO
    independent projects, so it builds two Workspace/Devm pairs by
    hand (mirroring conftest.py's `workspace`/`devm` fixtures) rather
    than requesting the singular fixtures, which are scoped to one
    project per test.
  - `devm status --all --json` carries no `project_ip` field
    (`wire.ProjectStatus` in internal/wire/status.go has none) — this
    reads the operator's address book (helpers.pool.book_address)
    instead, the one place an address
    persists.
  - Reachability is asserted by dialing each project's ProjectIP
    directly rather than resolving the `.test` hostname first, so the
    core assertion doesn't depend on DNS at all. A DNS check is still
    included as a bonus assertion, matching test_110's pattern.
  - Reachability itself needs the 127.42.0.0/24 lo0 aliases actually
    provisioned (`devm install`'s helper LaunchDaemon) — this
    self-skips if 127.42.0.21 isn't bindable, same EADDRNOTAVAIL(49)
    signal test_loopback_contract.py pins.

Uses the proven `docker run busybox nc -l` scaffold from
test_110_direct_cold_start.py: a tiny detached container per project,
looping a project-specific marker on the declared port. The banner
read is wrapped in the same 30s retry loop test_110 uses (:184-196),
since a bare `wait_reachable` only proves softnet's Mac-side listener
exists — not that the guest's `nc -l` has bound the port yet.
"""
from __future__ import annotations

import secrets
import shutil
import socket
import subprocess
import tempfile
import time
from pathlib import Path

import pytest

from helpers import Devm, Workspace, registry
from helpers.direct import dig_a, dns_addr, tcp_read_banner, wait_reachable
from helpers.exec_retry import devm_exec_with_retry
from helpers.pool import book_address
from helpers.project_teardown import (
    ProjectTeardownError,
    register_project,
    teardown_project,
)
from helpers.slot import POOL_IPS

pytestmark = pytest.mark.devm

DIRECT_PORT = 5432


def _pool_alias_available() -> bool:
    """True iff the e2e pool's first address is bindable —
    i.e. the devm-e2e-helper's lo0-alias provisioning (`just
    e2e-bootstrap`) has run since the last reboot. EADDRNOTAVAIL(49)
    means the alias is absent."""
    try:
        with socket.socket() as s:
            s.bind((POOL_IPS[0], 0))
        return True
    except OSError as e:
        if e.errno == 49:
            return False
        raise


def _mk_project(devm_path: str, label: str) -> tuple[Workspace, Devm]:
    name = f"e2e-ipconc-{label}-{secrets.token_hex(3)}"
    path = Path(tempfile.mkdtemp(prefix=f"devm-e2e-{name}-")).resolve()
    registry.append("workspace", str(path))
    register_project(name)
    ws = Workspace(path, slug=name, vm_name=name)
    hostname = f"echo.{name}.e2e.test"
    ws.write_devmyaml(
        no_repo=True,
        docker={"enabled": True},
        services={
            "echo": {"port": DIRECT_PORT, "hostname": hostname, "direct": True},
        },
    )
    d = Devm(devm_path, cwd=str(path))
    return ws, d


def _teardown_project(ws: Workspace, d: Devm) -> str | None:
    """Tear down a project no fixture owns. Returns a failure message
    instead of raising, so the caller can tear down every project
    before failing."""
    try:
        r = teardown_project(d.path, ws.path, ws.slug, timeout=60)
    except subprocess.TimeoutExpired:
        return f"teardown of {ws.slug} timed out after 60s"
    except ProjectTeardownError as e:
        return str(e)
    finally:
        shutil.rmtree(ws.path, ignore_errors=True)
        registry.remove("workspace", str(ws.path))
    if r.returncode != 0:
        return (
            f"teardown of {ws.slug} exited {r.returncode}:\n"
            f"stdout:\n{r.stdout}\nstderr:\n{r.stderr}"
        )
    return None


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_per_project_ip_concurrent_isolation(devm_path):
    if not _pool_alias_available():
        pytest.skip(
            "127.42.0.0/24 lo0 aliases not provisioned; run `devm install` "
            "first (see docs/superpowers/specs/"
            "2026-07-19-per-project-bind-isolation-design.md)"
        )

    a, devm_a = _mk_project(devm_path, "a")
    b, devm_b = _mk_project(devm_path, "b")
    try:
        for ws, d in ((a, devm_a), (b, devm_b)):
            # `devm shell` is warm-attach-only; cold-start via `devm start`.
            d.approve()
            r = subprocess.run(
                [d.path, "start"],
                cwd=str(ws.path), capture_output=True, timeout=480,
            )
            assert r.returncode == 0, (
                f"cold-start for {ws.slug} failed:\nstderr={r.stderr.decode()!r}"
            )

        ip_a = book_address(a.slug)
        ip_b = book_address(b.slug)
        assert ip_a and ip_a.startswith("127.42.0."), f"bad ProjectIP for A: {ip_a!r}"
        assert ip_b and ip_b.startswith("127.42.0."), f"bad ProjectIP for B: {ip_b!r}"
        assert ip_a != ip_b, (
            f"A and B were allocated the SAME ProjectIP {ip_a!r} — pool "
            f"allocator broken"
        )

        for ws, d in ((a, devm_a), (b, devm_b)):
            marker = f"{ws.slug}-marker".encode()
            run = devm_exec_with_retry(
                d.path,
                ["docker", "run", "-d", "--name", "echo",
                 "-p", f"{DIRECT_PORT}:{DIRECT_PORT}", "busybox",
                 "sh", "-c",
                 f"while true; do printf '%s' '{marker.decode()}' | "
                 f"nc -l -p {DIRECT_PORT}; done"],
                cwd=str(ws.path), timeout=120,
            )
            assert run.returncode == 0, (
                f"docker run busybox nc failed for {ws.slug}: "
                f"{run.stderr.decode()!r}"
            )

        # ---- Core assertion: each project is reachable ONLY at its own
        # ---- allocated IP, on the SAME declared port — the "impossible
        # ---- before, works after" case this test exists to pin. ----
        for ws, ip in ((a, ip_a), (b, ip_b)):
            marker = f"{ws.slug}-marker".encode()
            assert wait_reachable(ip, DIRECT_PORT, timeout=60), (
                f"{ip}:{DIRECT_PORT} (project {ws.slug}) never became reachable"
            )
            deadline = time.time() + 30
            got = None
            while time.time() < deadline:
                got = tcp_read_banner(ip, DIRECT_PORT, marker, timeout=3)
                if got == marker:
                    break
                time.sleep(1)
            assert got == marker, (
                f"expected {marker!r} from {ip}:{DIRECT_PORT} ({ws.slug}), "
                f"got {got!r} — bind isolation broken (cross-project bleed "
                f"or stale listener)"
            )

        # ---- Bonus check: DNS answers each hostname with THAT project's
        # ---- own IP, never the other's. Not this test's core subject
        # ---- (that's dns_test.go + test_110). ----
        dns_host, dns_port = dns_addr()
        for ws, ip in ((a, ip_a), (b, ip_b)):
            hostname = f"echo.{ws.slug}.e2e.test"
            answer = dig_a(hostname, dns_host, dns_port)
            assert answer == ip, (
                f"DNS for {hostname!r} should answer {ip!r}; got {answer!r}"
            )
    finally:
        errors = [
            e for e in (_teardown_project(a, devm_a), _teardown_project(b, devm_b))
            if e is not None
        ]
        if errors:
            pytest.fail("\n\n".join(errors))
