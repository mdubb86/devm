"""Parse provisioning stage markers on stderr and assert the sync
stages run before devm.sh's install().
"""
from __future__ import annotations
import subprocess
import pytest

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_stage_marker_order(devm, workspace):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  echo install-ran\n"
        "}\n"
    )
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, r.stderr.decode()

    stderr = r.stderr.decode()
    # Sync runs as two stages, volume-sync then repo-clone; both must
    # finish before install.
    install_pos = stderr.find("::devm:stage:install::")
    assert install_pos >= 0, f"install stage marker missing from:\n{stderr}"
    for stage in ("volume-sync", "repo-clone"):
        pos = stderr.find(f"::devm:stage:{stage}::")
        assert pos >= 0, f"{stage} stage marker missing from:\n{stderr}"
        assert pos < install_pos, \
            f"{stage} (pos {pos}) must precede install (pos {install_pos})"
