"""Pin: `tart run --disk <img>:caching=cached` attaches extra disks to a
Linux guest in the order given, and `tune2fs -U` gives a cloned image its
own filesystem UUID.

devm attaches every repo and volume as its own sparse raw image and finds
each one in the guest by its position on the command line:

  - `--disk A --disk B --disk C` appear as /dev/vdb, /dev/vdc, /dev/vdd
    (the boot disk is /dev/vda), each at the image's size;
  - an APFS clone (`cp -c`) of an ext4 image carries the original's UUID;
    `e2fsck -f` then `tune2fs -U <new>` on the unmounted clone changes the
    clone's UUID and leaves the original's alone.

Boots its own VM rather than sharing `inspector_vm`: the disks are fixed
at `tart run`, and the test powers the guest off between boots.
"""
from __future__ import annotations

import contextlib
import secrets
import subprocess
import tempfile
import uuid
from pathlib import Path

import pytest

from helpers import registry
from helpers.softnet import contract_softnet_env
from helpers.tart import read_run_log, start_softnet_run, stop_if_running, wait_exec_ready

TEMPLATE = "ghcr.io/cirruslabs/debian:latest"
GIB = 1024 ** 3


def _guest(name: str, *argv: str) -> str:
    r = subprocess.run(
        ["tart", "exec", name, "sudo", *argv], capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"guest `{' '.join(argv)}` exit={r.returncode} "
        f"stdout={r.stdout.decode(errors='replace')!r} "
        f"stderr={r.stderr.decode(errors='replace')!r}"
    )
    return r.stdout.decode()


def _disk_args(*images: Path) -> tuple[str, ...]:
    args: list[str] = []
    for img in images:
        args += ["--disk", f"{img}:caching=cached"]
    return tuple(args)


@contextlib.contextmanager
def _booted(name: str, env: dict, log_path: Path, *images: Path):
    proc = start_softnet_run(name, env=env, log_path=log_path, extra_args=_disk_args(*images))
    try:
        wait_exec_ready(name, proc=proc, timeout=120, log_path=log_path)
        yield proc
    finally:
        stop_if_running(name, proc)


def _poweroff(name: str, proc: subprocess.Popen, log_path: Path) -> None:
    """Power the guest off from inside, as devm does (never `tart stop`,
    see contract 18), and wait for tart run to exit."""
    try:
        subprocess.run(
            ["tart", "exec", name, "sudo", "systemctl", "poweroff"],
            capture_output=True, timeout=10,
        )
    except subprocess.TimeoutExpired:
        pass  # the exec can hang as the agent goes down; tart run's exit is the signal
    try:
        rc = proc.wait(timeout=60)
    except subprocess.TimeoutExpired:
        raise AssertionError(
            f"tart run did not exit within 60s of poweroff\n{read_run_log(log_path)}"
        )
    assert rc == 0, f"tart run exited {rc} after poweroff\n{read_run_log(log_path)}"


def _uuid(name: str, dev: str) -> str:
    return _guest(name, "blkid", "-s", "UUID", "-o", "value", dev).strip()


@pytest.mark.contract
@pytest.mark.timeout(600)
def test_disk_attach_order_and_uuid_rewrite(tmp_path):
    name = f"contract20-{secrets.token_hex(2)}"
    registry.append("sandbox", name)
    a, b, c, d = (tmp_path / f"{n}.img" for n in "abcd")
    for img, size in ((a, "1G"), (b, "2G"), (c, "3G")):
        subprocess.run(["truncate", "-s", size, str(img)], check=True)
    u1, u2 = str(uuid.uuid4()), str(uuid.uuid4())
    try:
        subprocess.run(["tart", "pull", TEMPLATE], check=True, timeout=300)
        subprocess.run(["tart", "clone", TEMPLATE, name], check=True, timeout=60)
        with contract_softnet_env() as env, \
                tempfile.TemporaryDirectory(prefix="c20-") as log_dir:
            log_path = Path(log_dir) / "tart-run.log"

            with _booted(name, env, log_path, a, b, c) as proc:
                disks = {
                    dev: int(size)
                    for dev, size in (
                        line.split() for line in _guest(name, "lsblk", "-bdno", "NAME,SIZE").splitlines()
                    )
                    if dev != "vda"
                }
                assert disks == {"vdb": 1 * GIB, "vdc": 2 * GIB, "vdd": 3 * GIB}, (
                    f"extra disks not attached in order: {disks}"
                )
                _guest(name, "mkfs.ext4", "-q", "-U", u1, "/dev/vdb")
                _poweroff(name, proc, log_path)

            subprocess.run(["cp", "-c", str(a), str(d)], check=True)

            with _booted(name, env, log_path, a, d) as proc:
                assert _uuid(name, "/dev/vdc") == u1, "the clone does not carry the original's UUID"
                _guest(name, "e2fsck", "-fy", "/dev/vdc")
                _guest(name, "tune2fs", "-U", u2, "/dev/vdc")
                assert _uuid(name, "/dev/vdc") == u2, "tune2fs -U did not change the clone's UUID"
                assert _uuid(name, "/dev/vdb") == u1, "tune2fs -U on the clone changed the original"
                _poweroff(name, proc, log_path)
    finally:
        subprocess.run(["tart", "delete", name], capture_output=True, timeout=30)
        registry.remove("sandbox", name)
