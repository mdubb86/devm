"""162: a volume's `size:` sets its filesystem's size; raising it grows
the volume at the next start, and lowering it is refused before the VM
is stopped.

The image is grown on the Mac before the VM boots, and the mount
script grows the filesystem to the disk. An image never shrinks:
reconcile refuses a smaller size before it stops the VM, so the
project keeps running.

If the 2G check fails: the image was not grown (volimage.Ensure), or
the filesystem was not grown to the disk (the mount script's resize).
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.devm

_PATH = "/srv/data"


def _size_mib(devm, workspace) -> int:
    r = subprocess.run(
        [devm.path, "exec", "df", "--output=size", "-BM", _PATH],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"df {_PATH} failed:\n{r.stderr.decode()}"
    return int(r.stdout.decode().splitlines()[-1].strip().rstrip("M"))


def _volumes(size: str) -> dict:
    return {"data": {"path": _PATH, "size": size}}


@pytest.mark.slow
@pytest.mark.timeout(1500)
def test_volume_size_grows(devm, workspace):
    workspace.write_devmyaml(no_repo=True, volumes=_volumes("1G"))
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"
    size = _size_mib(devm, workspace)
    assert 850 <= size <= 1024, f"a 1G volume's filesystem is {size} MiB"

    workspace.patch_devmyaml(volumes=_volumes("2G"))
    devm.approve()
    devm.reconcile(yes=True, timeout=600)
    size = _size_mib(devm, workspace)
    assert 1850 <= size <= 2048, f"after growing to 2G the filesystem is {size} MiB"

    workspace.patch_devmyaml(volumes=_volumes("1G"))
    devm.approve()
    r = devm.reconcile(yes=True, timeout=600, check=False)
    assert r.returncode != 0, "shrinking a volume must be refused"
    out = (r.stdout + r.stderr).decode()
    assert "can't shrink" in out, f"the failure does not say the volume can't shrink:\n{out}"
    # Refused by reconcile itself, before it stops the VM: the project
    # keeps running on its 2G volume.
    size = _size_mib(devm, workspace)
    assert 1850 <= size <= 2048, f"after the refused shrink the VM is not running on its 2G volume ({size} MiB)"
