"""144: `devm purge --yes` deletes a project dir with no VM + no state.

The opposite of test_143. Cold-start, write to a volume, teardown the
VM (its volume image is kept), then also delete the state file so the
project is fully absent from devm's world. Run purge and verify the
project's directory, volume images included, is gone, and that the
prompt listed the image it deletes.
"""
from __future__ import annotations

import os
import re
import subprocess

import pytest

from helpers.pool import state_file_path
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.timeout(600)
@pytest.mark.slow
def test_purge_removes_orphaned_volumes(devm, workspace, sandbox_name):
    workspace.write_devmyaml(
        no_repo=True,
        volumes={"scratch": "/var/lib/scratch"},
    )
    project_dir = RUNTIME_DIR / workspace.vm_name
    image = project_dir / "volumes" / "scratch.img"

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    r = subprocess.run(
        [devm.path, "shell", "--", "sudo", "sh", "-c",
         "echo orphan > /var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"sentinel write failed:\n{r.stderr.decode()}"
    assert image.is_file(), f"no image at {image} after cold-start"

    # Teardown deletes the VM; the volume image remains.
    devm.teardown(yes=True, timeout=60)
    assert image.is_file(), "the volume image must survive teardown"

    # Also delete the state file to simulate "project fully gone."
    state_path = state_file_path(workspace.slug)
    if os.path.exists(state_path):
        os.remove(state_path)

    r = subprocess.run(
        [devm.path, "purge", "--yes"],
        cwd=os.path.expanduser("~"), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, r.stderr.decode()
    out = r.stdout.decode()
    assert f"deleted '{workspace.slug}'" in out, (
        f"purge output missing delete confirmation:\n{out}"
    )
    assert re.search(
        rf"^candidate '{re.escape(workspace.slug)}' \(.*\)\n  image scratch \(\S+ used\)$",
        out, re.MULTILINE,
    ), f"purge did not list the image it deletes under its project:\n{out}"
    assert not project_dir.exists(), f"{project_dir} still exists after purge"
