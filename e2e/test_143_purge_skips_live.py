"""143: `devm purge --yes` skips a project whose VM is still alive.

The safety property of purge: it must never touch a live project's
volume data. Cold-start a project, run `devm purge --yes` from
outside the project dir (purge is top-level, not cwd-sensitive),
verify the project's volume image is intact, the guest still reads the
volume's file, and purge's output names the skip.
"""
from __future__ import annotations

import os
import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.timeout(600)
@pytest.mark.slow
def test_purge_skips_live_projects(devm, workspace, sandbox_name):
    workspace.write_devmyaml(
        no_repo=True,
        volumes={"scratch": "/var/lib/scratch"},
    )
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"
    image = RUNTIME_DIR / workspace.vm_name / "volumes" / "scratch.img"
    assert image.is_file(), f"no image at {image}"

    r = subprocess.run(
        [devm.path, "shell", "--", "sudo", "sh", "-c",
         "echo alive > /var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"sentinel write failed:\n{r.stderr.decode()}"

    # Run purge from OUTSIDE the project dir.
    r = subprocess.run(
        [devm.path, "purge", "--yes"],
        cwd=os.path.expanduser("~"), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, r.stderr.decode()
    out = r.stdout.decode()
    assert f"skipped '{workspace.slug}'" in out, (
        f"purge should have skipped live project. Output:\n{out}"
    )

    assert image.is_file(), "purge deleted a live project's volume image"
    r = subprocess.run(
        [devm.path, "shell", "--", "cat", "/var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"sentinel read failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().strip() == "alive"
