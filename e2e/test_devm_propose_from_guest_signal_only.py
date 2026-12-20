"""The guest-side `devm propose` binary sends attribution only -- no
config bytes. cmd/gdevm/propose.go's doPost posts {cwd, branch,
reason, kind, source: "guest"} to softnet 192.168.127.1:81; the config
bytes it might have touched reach the Mac side (if at all) only
through the separate config-sync mutagen session, never through the
propose call itself.

Proves this by editing devm.yaml on the Mac side, capturing its bytes,
running the guest propose binary, and asserting those bytes are
untouched afterward -- if propose shipped a body, it would have
clobbered the edit.

Same scenario also folds in gate-off coverage on the same VM (no
extra cold-start cost): approving and reconciling `guest.propose: false`
makes the daemon refuse subsequent guest-source signals with
non-zero exit and "guest.propose is disabled" on stderr.
"""
from __future__ import annotations

import json
import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.slow
@pytest.mark.timeout(300)
def test_guest_propose_records_no_bytes(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    devm.approve()
    cold = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=180,
    )
    assert cold.returncode == 0, f"start failed: {cold.stderr.decode()!r}"

    workspace.patch_devmyaml(env={"GUEST_PROPOSE_E2E": "1"})
    before = workspace.devm_yaml_path.read_text()

    guest = subprocess.run(
        [devm.path, "exec", "devm", "propose", "--reason", "add y"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert guest.returncode == 0, (
        f"guest propose failed (rc={guest.returncode}):\n"
        f"stdout: {guest.stdout.decode()!r}\n"
        f"stderr: {guest.stderr.decode()!r}"
    )

    meta_path = (
        RUNTIME_DIR
        / sandbox_name / "last-proposal.json"
    )
    assert meta_path.exists(), f"no last-proposal.json at {meta_path}"
    meta = json.loads(meta_path.read_text())
    assert meta["source"] == "guest", meta
    assert meta["reason"] == "add y", meta

    # propose sent no config bytes -- the Mac-side file the human
    # edited is exactly what it was before the guest call.
    assert workspace.devm_yaml_path.read_text() == before

    # ---- Gate off: guest.propose:false, once approved and applied,
    # ---- makes subsequent guest-source signals hard-fail with
    # ---- the daemon's own refusal on stderr.
    workspace.patch_devmyaml(guest={"propose": False})
    devm.approve()
    devm.reconcile()
    gated = subprocess.run(
        [devm.path, "exec", "devm", "propose", "--reason", "x"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert gated.returncode != 0, (
        f"gated propose must fail; got rc={gated.returncode}\n"
        f"stdout: {gated.stdout.decode()!r}\n"
        f"stderr: {gated.stderr.decode()!r}"
    )
    assert "guest.propose is disabled" in gated.stderr.decode(), (
        f"gated propose stderr must name the disabled gate; got:\n"
        f"{gated.stderr.decode()!r}"
    )
