"""145: `devm volume ls` shows each repo and volume with its size cap
and the space its image uses on the Mac.

Declare a 2G volume and a volume with no size, start, write 100 MB into
the first, and list. Each declared entry is a row with its kind, guest
path, cap (the image's length) and use (the image's allocated blocks),
attached; the 100 MB written shows in the use. Once the project is
stopped each is declared, no longer attached.

If USED is under 100M: the listing reports the image's length or the
wrong image, or the guest's writes did not reach the image. If SIZE is
not the cap: the listing does not read the image's length.
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.devm

_UNITS = {"B": 1, "K": 1 << 10, "M": 1 << 20, "G": 1 << 30, "T": 1 << 40}


def _bytes(human: str) -> int:
    """Bytes of a size `devm volume ls` prints (du units, e.g. 101.2M)."""
    return int(float(human[:-1]) * _UNITS[human[-1]]) if human[-1] != "B" else int(human[:-1])


def _rows(out: str) -> dict[str, list[str]]:
    lines = out.splitlines()
    assert lines and lines[0].split() == ["NAME", "KIND", "GUEST", "PATH", "SIZE", "USED", "STATE"], out
    return {line.split()[0]: line.split() for line in lines[1:]}


@pytest.mark.timeout(900)
@pytest.mark.slow
def test_volume_ls(devm, workspace, sandbox_name):
    workspace.write_devmyaml(
        no_repo=True,
        volumes={
            "data": {"path": "/home/devm/data", "size": "2G"},
            "cache": "/home/devm/cache",
        },
    )
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"

    r = subprocess.run(
        [devm.path, "exec", "bash", "-c",
         "dd if=/dev/urandom of=/home/devm/data/blob bs=1M count=100 status=none && sync"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"write 100 MB failed:\n{r.stderr.decode()}"

    r = subprocess.run(
        [devm.path, "volume", "ls"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"volume ls failed:\n{r.stderr.decode()}"
    out = r.stdout.decode()
    rows = _rows(out)
    assert list(rows) == ["cache", "data"], f"rows not the declared volumes by name:\n{out}"

    data = rows["data"]
    assert data[1:3] == ["volume", "/home/devm/data"], out
    assert data[3] == "2.0G", f"SIZE is not data's 2G cap:\n{out}"
    assert _bytes(data[4]) >= 100 * (1 << 20), f"USED is under the 100 MB written:\n{out}"
    assert data[5] == "attached", out

    cache = rows["cache"]
    assert cache[1:4] == ["volume", "/home/devm/cache", "10.0G"], f"cache is not the default 10G:\n{out}"
    assert _bytes(cache[4]) < 100 * (1 << 20), f"the empty volume uses as much as data:\n{out}"
    assert cache[5] == "attached", out

    # Stopped, the VM has no disks attached: each entry is declared.
    devm.stop(timeout=120)
    r = subprocess.run(
        [devm.path, "volume", "ls"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"volume ls failed:\n{r.stderr.decode()}"
    out = r.stdout.decode()
    rows = _rows(out)
    assert rows["data"][5] == "declared" and rows["cache"][5] == "declared", out
