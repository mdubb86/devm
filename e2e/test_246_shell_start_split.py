"""246: `devm shell` no longer starts the VM; the split between shell (warm-
attach only) and start (sole cold-start owner) is enforced.
"""
from __future__ import annotations
import subprocess
import pytest

pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_shell_errors_on_stopped_vm_and_names_devm_start(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    # Fresh project, no VM has started yet.
    r = subprocess.run(
        [devm.path, "shell", "--", "true"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode != 0, "shell on stopped VM must error"
    assert "not started — run `devm start`" in r.stderr.decode()

    # `devm start` succeeds and provisions.
    devm.approve()
    s = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert s.returncode == 0

    # Now `devm shell -- true` warm-attaches without provisioning.
    w = subprocess.run(
        [devm.path, "shell", "--", "true"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert w.returncode == 0, f"warm-attach failed: {w.stderr.decode()!r}"
