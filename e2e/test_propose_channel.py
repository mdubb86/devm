"""Guest `devm propose` refuses: config is edited on the Mac, and the
guest holds only the approved copy under /opt/devm, so there is
nothing to propose from inside the VM.

Pins the exact refusal text on stderr and exit 1, and that the call
records no proposal on the Mac side.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm

REFUSAL = (
    "devm propose: edit devm.yaml on the Mac and run devm reconcile there; "
    "the guest has no copy to propose from\n"
)


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_propose_channel(workspace, devm, sandbox_name):
    workspace.write_devmyaml()
    devm.approve()
    cold = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert cold.returncode == 0, f"start failed: {cold.stderr.decode()!r}"

    propose = subprocess.run(
        [devm.path, "exec", "devm", "propose", "--reason", "add env var"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert propose.returncode == 1, (
        f"propose rc={propose.returncode}:\n"
        f"stdout: {propose.stdout.decode()!r}\n"
        f"stderr: {propose.stderr.decode()!r}"
    )
    # The host CLI writes its own status lines to stderr first; the
    # guest's refusal is the last line, byte for byte.
    stderr = propose.stderr.decode()
    assert stderr.endswith("\n" + REFUSAL) or stderr == REFUSAL, stderr
    assert propose.stdout.decode() == ""

    meta_path = RUNTIME_DIR / sandbox_name / "last-proposal.json"
    assert not meta_path.exists(), f"a refused guest propose recorded {meta_path}"
