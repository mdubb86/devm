"""`devm propose --reason ...` run from the Mac side records
attribution with source "mac" -- exercises cmd/devm/propose.go's
runPropose POSTing to the daemon's Unix-socket /project/propose
route.

No VM needed: recordProposal (internal/host/propose.go) reads
the on-disk config files straight from the project's folder and writes
last-proposal.json; it never touches the sandbox.
"""
from __future__ import annotations

import json
import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.timeout(30)
def test_mac_side_propose_records_metadata(workspace, devm, sandbox_name):
    workspace.write_devmyaml(no_repo=True)

    result = subprocess.run(
        [devm.path, "propose", "--reason", "add x"],
        cwd=str(workspace.path), capture_output=True, text=True, timeout=15,
    )
    assert result.returncode == 0, result.stderr

    meta_path = (
        RUNTIME_DIR
        / sandbox_name / "last-proposal.json"
    )
    assert meta_path.exists(), f"no last-proposal.json at {meta_path}"
    meta = json.loads(meta_path.read_text())
    assert meta["source"] == "mac", meta
    assert meta["reason"] == "add x", meta
