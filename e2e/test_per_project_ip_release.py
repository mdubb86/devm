"""Start project A → note its allocated ProjectIP. Stop A. Start B.
Verify B was allocated A's now-freed IP — proves the operator's address
book releases A's address once the host reports it unbound after the
daemon's VM stop, rather than leaking it, and that the book's "lowest
free" allocation picks it back up.

Adapted from the task-7 brief's sketch (see
.superpowers/sdd/task-7-report.md for the full rationale):
  - `devm status --all --json` carries no `project_ip` field
    (`wire.ProjectStatus` in internal/wire/status.go has none — no
    per-project IP surface exists on the CLI/HTTP layer today). This
    reads the operator's address book (helpers.pool.book_address)
    instead, the one place an address
    persists.
  - `Devm()`/`Workspace()` take positional constructor args per
    helpers/devm.py and helpers/workspace.py — this test needs TWO
    sequential projects, so it builds Workspace/Devm pairs by hand
    (mirroring conftest.py's fixtures) rather than the singular
    `workspace`/`devm` fixtures (scoped to one project per test).

No sudo: the operator's address book (internal/operator/addresses.go)
allocates an address on every start and releases it once the host
reports it unbound (internal/operator/view.go).
"""
from __future__ import annotations

import secrets
import shutil
import subprocess
import tempfile
from pathlib import Path

import pytest

from helpers import Devm, Workspace, registry
from helpers.pool import book_address
from helpers.project_teardown import (
    ProjectTeardownError,
    register_project,
    teardown_project,
)
from helpers.wait import wait_until

pytestmark = pytest.mark.devm


def _mk_project(devm_path: str, label: str) -> tuple[Workspace, Devm]:
    name = f"e2e-iprelease-{label}-{secrets.token_hex(3)}"
    path = Path(tempfile.mkdtemp(prefix=f"devm-e2e-{name}-")).resolve()
    registry.append("workspace", str(path))
    register_project(name)
    ws = Workspace(path, slug=name, vm_name=name)
    ws.write_devmyaml(no_repo=True)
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


@pytest.mark.timeout(600)
def test_release_then_realloc(devm_path):
    a, devm_a = _mk_project(devm_path, "a")
    b = None
    devm_b = None
    try:
        devm_a.approve()
        r = subprocess.run(
            [devm_a.path, "start"],
            cwd=str(a.path), capture_output=True, timeout=300,
        )
        assert r.returncode == 0, f"cold-start A failed:\n{r.stderr.decode()!r}"

        ip_a = book_address(a.slug)
        assert ip_a and ip_a.startswith("127.42.0."), f"unexpected ProjectIP for A: {ip_a!r}"

        r = subprocess.run(
            [devm_a.path, "stop"],
            cwd=str(a.path), capture_output=True, timeout=60,
        )
        assert r.returncode == 0, f"stop A failed:\n{r.stderr.decode()!r}"

        # Confirm the slot is actually released before B starts. The
        # operator releases A's address once its view of the host reports
        # it unbound, which can land just after the stop returns.
        wait_until(lambda: book_address(a.slug) is None,
                   f"the address book released A's address {ip_a!r} after stop", timeout=10)

        b, devm_b = _mk_project(devm_path, "b")
        devm_b.approve()
        r = subprocess.run(
            [devm_b.path, "start"],
            cwd=str(b.path), capture_output=True, timeout=300,
        )
        assert r.returncode == 0, f"cold-start B failed:\n{r.stderr.decode()!r}"

        ip_b = book_address(b.slug)
        assert ip_b == ip_a, (
            f"expected B to reuse A's released IP {ip_a!r}; got {ip_b!r} — "
            f"the address book's release or its lowest-free allocator is broken "
            f"(note: flaky if another project concurrently claims this "
            f"slot on a shared, non-isolated daemon)"
        )
    finally:
        errors = []
        if b is not None and devm_b is not None:
            errors.append(_teardown_project(b, devm_b))
        errors.append(_teardown_project(a, devm_a))
        errors = [e for e in errors if e is not None]
        if errors:
            pytest.fail("\n\n".join(errors))
