"""164: a volume removed from devm.yaml is kept as an orphan, listed as
one, and deleted only by `devm volume rm` after a confirmation.

Start with two volumes, then drop one from devm.yaml and approve. While
the VM still runs with it attached, `ls` shows it orphaned but attached
until stop, and `rm` refuses, with or without --yes. After the
restart the image is kept and `devm volume ls` shows it orphaned. `rm`
of a name
still declared refuses; `rm` without --yes from a non-terminal refuses
and keeps the image; `rm --yes` deletes the image file.

If the orphan is missing from `ls` after the restart: the restart
deleted the image, or the listing reads only the config. If the image
is gone after the non-terminal `rm`: the confirmation was skipped.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


def _ls(devm, workspace) -> dict[str, list[str]]:
    r = subprocess.run(
        [devm.path, "volume", "ls"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"volume ls failed:\n{r.stderr.decode()}"
    return {line.split()[0]: line.split() for line in r.stdout.decode().splitlines()[1:]}


def _rm(devm, workspace, name: str, *, yes: bool) -> subprocess.CompletedProcess:
    args = [devm.path, "volume", "rm", name] + (["--yes"] if yes else [])
    return subprocess.run(
        args, cwd=str(workspace.path), stdin=subprocess.DEVNULL,
        capture_output=True, timeout=60,
    )


@pytest.mark.slow
@pytest.mark.timeout(1500)
def test_volume_rm_orphan(devm, workspace, sandbox_name):
    workspace.write_devmyaml(no_repo=True, volumes={"data": "/home/devm/data", "old": "/home/devm/old"})
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"
    image = RUNTIME_DIR / workspace.vm_name / "volumes" / "old.img"
    assert image.is_file(), f"no image at {image}"

    workspace.patch_devmyaml(volumes={"data": "/home/devm/data"})
    devm.approve()

    r = subprocess.run(
        [devm.path, "volume", "ls"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"volume ls failed:\n{r.stderr.decode()}"
    old_line = [line for line in r.stdout.decode().splitlines() if line.split()[0] == "old"]
    assert len(old_line) == 1 and old_line[0].endswith("orphaned (attached until stop)"), r.stdout.decode()

    for yes in (False, True):
        r = _rm(devm, workspace, "old", yes=yes)
        assert r.returncode != 0, f"rm (yes={yes}) deleted an image the running VM has attached"
        assert "volume old is attached to the project's VM" in r.stderr.decode(), r.stderr.decode()
        assert image.is_file()

    rec = devm.reconcile(yes=True, timeout=600)
    assert rec.returncode == 0, f"reconcile --yes failed:\n{rec.stderr.decode()}"
    assert image.is_file(), "the restart deleted the orphan's image"

    rows = _ls(devm, workspace)
    assert rows["old"][1:3] == ["-", "-"] and rows["old"][-1] == "orphaned", rows
    assert rows["data"][-1] == "attached", rows

    r = _rm(devm, workspace, "data", yes=True)
    assert r.returncode != 0, "rm deleted a declared volume"
    assert "volume data is still declared in devm.yaml; remove it there first" in r.stderr.decode(), r.stderr.decode()

    r = _rm(devm, workspace, "old", yes=False)
    assert r.returncode != 0, "rm without --yes from a non-terminal did not refuse"
    assert "stdin is not a terminal; pass --yes" in r.stderr.decode(), r.stderr.decode()
    assert image.is_file(), "rm without --yes deleted the image"

    r = _rm(devm, workspace, "old", yes=True)
    assert r.returncode == 0, f"rm --yes failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().startswith("deleted volume old ("), r.stdout.decode()
    assert not image.exists(), f"rm --yes left {image}"
    assert "old" not in _ls(devm, workspace)
