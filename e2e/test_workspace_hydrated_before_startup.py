"""Prove workspace is hydrated by the time top-level startup: runs.

startup: reads a file from the cloned repo. Runs on every boot —
cold-start AND `devm stop; devm start` cycle both succeed, so the
repo's volume is mounted before startup: on both.
"""
from __future__ import annotations
import subprocess
import pytest

pytestmark = pytest.mark.devm


@pytest.mark.timeout(400)
def test_startup_sees_hydrated_workspace(devm, workspace):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "startup() {\n"
        "  test -f $WORKSPACE/README\n"
        "}\n"
    )
    # Cold-start
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    # Stop then start again (warm cycle).
    subprocess.run([devm.path, "stop"], cwd=str(workspace.path), timeout=60)
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, f"warm-start failed:\n{r.stderr.decode()}"
