"""End-to-end for the guest's `devm passthrough` and the Mac's `devm passthrough approve` / `deny`.

Single VM, sequence:
  1. devm passthrough 30s --reason "R1"       -> pending recorded
  2. devm passthrough deny                     -> pending cleared
  3. devm passthrough 5m --reason "R2"        -> pending recorded
  4. devm passthrough approve (pty, "y")       -> request shown; window opens; reason
                                                  echoed in output
  5. devm passthrough approve                  -> 400 no pending
  6. patch devm.yaml: guest.passthrough: false; approve; reconcile
  7. devm passthrough 30s --reason "R3"       -> 403 (gate closed)
"""
import json
import subprocess
from pathlib import Path

import pytest

from helpers.workspace import Workspace
from helpers.devm import Devm
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm

# Its steps' timeouts summed plus 60 s, so a slow step fails with its own message first.
PASSTHROUGH_FLOW_TEST_TIMEOUT = 30 + 180 + 30 + 10 + 30 + 30 + 10 + 30 + 90 + 30 + 60


def _pending_path(runtime_dir: Path, project: str) -> Path:
    return runtime_dir / project / "pending-passthrough.json"


@pytest.mark.timeout(PASSTHROUGH_FLOW_TEST_TIMEOUT)
def test_guest_devm_passthrough_full_flow(workspace: Workspace, devm: Devm) -> None:
    workspace.write_devmyaml()
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    project = workspace.vm_name
    pending = _pending_path(RUNTIME_DIR, project)

    # 1. Guest submits.
    r = subprocess.run(
        [devm.path, "exec", "devm", "passthrough", "30s", "--reason", "R1"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"submit R1 failed: {r.stderr.decode()}"
    assert pending.exists()
    body = json.loads(pending.read_text())
    assert body["reason"] == "R1"

    # 2. Mac denies.
    r = subprocess.run(
        [devm.path, "passthrough", "deny"],
        cwd=str(workspace.path), capture_output=True, timeout=10,
    )
    assert r.returncode == 0, f"deny failed: {r.stderr.decode()}"
    assert not pending.exists(), "deny must clear pending file"

    # 3. Guest submits again with a duration.
    r = subprocess.run(
        [devm.path, "exec", "devm", "passthrough", "5m", "--reason", "R2"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0

    # 4. Mac reviews the request (reason and duration) and approves;
    # the window opens.
    r = devm.passthrough_approve()
    combined = r.stdout.decode()
    assert r.returncode == 0, f"approve failed:\n{combined}"
    assert "reason:    R2" in combined, f"approve must show the guest reason first:\n{combined}"
    assert "Open egress passthrough for 5m0s?" in combined, combined
    assert "PASSTHROUGH" in combined
    assert not pending.exists(), "approve must clear pending file"

    # 5. Second approve with no pending -> 400.
    r = subprocess.run(
        [devm.path, "passthrough", "approve"],
        cwd=str(workspace.path), capture_output=True, timeout=10,
    )
    assert r.returncode != 0
    assert b"no pending" in (r.stdout + r.stderr).lower(), \
        f"expected no-pending error, got:\n{(r.stdout+r.stderr).decode()}"

    # 6. Close the gate: the daemon checks the applied config, so the
    # edit takes effect only after approve and reconcile.
    workspace.write_devmyaml(guest={"passthrough": False})
    devm.approve()
    devm.reconcile()

    # 7. Guest submits under closed gate -> 403.
    r = subprocess.run(
        [devm.path, "exec", "devm", "passthrough", "30s", "--reason", "R3"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 3, (
        f"gate-closed submit expected exit 3, got {r.returncode}\n"
        f"stderr: {r.stderr.decode()}"
    )
    assert b"guest.passthrough is disabled" in r.stderr
