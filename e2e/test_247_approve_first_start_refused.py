"""247: on a fresh project (no approved snapshot), `devm start` approves
nothing on its own: it refuses with "not been approved yet" and clones no
VM. After `devm approve` (which shows the whole devm.yaml), the start
works, and a reconcile with no edits does not refuse.
"""
from __future__ import annotations
import subprocess
import pytest

pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_first_start_refuses_until_approved(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    refuse = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert refuse.returncode != 0, "a never-approved project must not start"
    assert "have not been approved yet" in refuse.stderr.decode()
    assert "devm approve" in refuse.stderr.decode()
    vms = subprocess.run(["tart", "list", "--format", "json"], capture_output=True, text=True, timeout=30)
    assert sandbox_name not in vms.stdout, "a refused start must not clone the VM"

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"start after approve failed: {r.stderr.decode()!r}"

    # Reconcile without edits is a no-op that does not refuse.
    rec = subprocess.run(
        [devm.path, "reconcile", "--yes"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert rec.returncode == 0, f"reconcile after approve failed: {rec.stderr.decode()!r}"
    assert b"approve required" not in rec.stderr
