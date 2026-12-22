"""Parse provisioning stage markers on stderr and assert the volumes
stage runs before the bundle, and it and the repo-clone stage run
before devm.sh's install().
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
    # Volumes are mounted, then repos are cloned into them; both finish
    # before install.
    install_pos = stderr.find("::devm:stage:install::")
    assert install_pos >= 0, f"install stage marker missing from:\n{stderr}"
    positions = []
    for stage in ("volumes", "repo-clone"):
        pos = stderr.find(f"::devm:stage:{stage}::")
        assert pos >= 0, f"{stage} stage marker missing from:\n{stderr}"
        assert pos < install_pos, \
            f"{stage} (pos {pos}) must precede install (pos {install_pos})"
        positions.append(pos)
    assert positions[0] < positions[1], f"volumes must precede repo-clone:\n{stderr}"
    # The volumes are mounted before the bundle writes into the guest
    # (its ssh files and git config land in the home directory).
    bundle_pos = stderr.find("::devm:stage:bundle::")
    assert bundle_pos >= 0, f"bundle stage marker missing from:\n{stderr}"
    assert positions[0] < bundle_pos, f"volumes must precede bundle:\n{stderr}"
