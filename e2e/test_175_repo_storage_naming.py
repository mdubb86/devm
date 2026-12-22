"""175: each repo and volume's image is named for its `repos:` or
`volumes:` key.

Images live at `<RuntimeDir>/<project>/volumes/<name>.img`
(internal/volimage). A repo's guest directory is its label (here the
bare-clone name `Hello-World`), but its image is named for the key
(`main`). A volume's image is named for its key too, not the leaf of
its guest path.
"""
from __future__ import annotations
import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_storage_naming_primary_and_secondary(devm, workspace):
    primary_label = workspace.bare_repo_label()
    workspace.write_devmyaml(
        volumes={"mydata": "/mnt/stuff"},
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    # Hello-World ships a `README` (no extension).
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", f"/home/devm/{primary_label}"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "README" in r.stdout.decode(), (
        f"primary tree missing README; got:\n{r.stdout.decode()}"
    )

    volumes_dir = RUNTIME_DIR / workspace.vm_name / "volumes"
    images = sorted(p.name for p in volumes_dir.glob("*.img"))
    assert images == ["main.img", "mydata.img"], (
        f"expected one image per key in {volumes_dir}; got {images}"
    )
