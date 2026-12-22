"""Pin: the guest volume mount script (render.VolumeMountScript) formats,
mounts, re-identifies and grows devm's volume disks in a real Debian
guest.

devm runs the script as root on every start, so in a guest with disks
attached by position (contract 20):

  - a disk devm has not finished setting up is formatted ext4 with the
    recorded UUID and mounted at its path, outer paths first, so a volume
    nested in another lands on the outer one's filesystem;
  - a disk devm set up before that has no filesystem is refused, never
    formatted; a disk not ready that holds a filesystem with another
    UUID, or a signature with none such as a bare partition table, is
    refused, never wiped; a path through a symlink is refused;
  - a disk not ready that carries the recorded UUID (a half-done setup)
    is set up again from scratch;
  - content already at the path is copied into the new volume with its
    owners and modes, and the volume's root takes the path's owner and
    mode; a path that did not exist gets a devm-owned root, and the
    directories above it belong to root except below /home/devm;
  - no lost+found is left behind, even after e2fsck recreates one;
  - a second run against mounted disks changes nothing;
  - an APFS clone booted in its original's place gets the recorded UUID
    and keeps its data;
  - an image grown on the Mac is grown to fill the disk.

Boots its own VM rather than sharing `inspector_vm`: the disks are fixed
at `tart run`, and the test powers the guest off between boots.
"""
from __future__ import annotations

import contextlib
import json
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
REPO_ROOT = Path(__file__).resolve().parent.parent
MIB = 1024 ** 2

# name -> (device, guest path). Devices follow attach order a, b, c, d.
VOLUMES = {
    "a": ("/dev/vdb", "/srv/a"),
    "b": ("/dev/vdc", "/srv/a/inner"),
    "c": ("/dev/vdd", "/var/lib/rootowned"),
    "d": ("/dev/vde", "/home/devm/.cache/d"),
}
# The order the script mounts them: by path depth, then path.
MOUNT_ORDER = ["a", "b", "c", "d"]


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


def _render_mounts(mounts: list[dict]) -> bytes:
    r = subprocess.run(
        ["go", "run", "./e2e/tools/render-volumes"],
        cwd=REPO_ROOT, input=json.dumps(mounts).encode(), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"render-volumes failed: {r.stderr.decode(errors='replace')}"
    return r.stdout


def _render(uuids: dict[str, str], ready: bool) -> bytes:
    # Inner paths first, so the script's own ordering is what's tested.
    return _render_mounts([
        {"Name": n, "Device": VOLUMES[n][0], "GuestPath": VOLUMES[n][1], "UUID": uuids[n], "Ready": ready}
        for n in ("d", "b", "c", "a")
    ])


def _exec_script(name: str, script: bytes) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["tart", "exec", "-i", name, "sudo", "bash", "-s"],
        input=script, capture_output=True, timeout=180,
    )


def _run_script(name: str, script: bytes) -> list[str]:
    r = _exec_script(name, script)
    assert r.returncode == 0, (
        f"mount script exit={r.returncode} stdout={r.stdout.decode(errors='replace')!r} "
        f"stderr={r.stderr.decode(errors='replace')!r}"
    )
    return r.stdout.decode().splitlines()


def _refused(name: str, script: bytes) -> str:
    """Run a script that must refuse; return its stderr."""
    r = _exec_script(name, script)
    assert r.returncode == 1 and r.stdout == b"", (
        f"mount script was expected to refuse: exit={r.returncode} "
        f"stdout={r.stdout.decode(errors='replace')!r} stderr={r.stderr.decode(errors='replace')!r}"
    )
    return r.stderr.decode()


def _blank(name: str, dev: str) -> bool:
    """Whether dev holds no filesystem signature (blkid -p exits 2)."""
    r = subprocess.run(
        ["tart", "exec", name, "sudo", "blkid", "-p", dev], capture_output=True, timeout=60,
    )
    assert r.returncode in (0, 2), f"blkid -p {dev} exit={r.returncode} {r.stderr.decode(errors='replace')!r}"
    return r.returncode == 2


def _assert_no_lost_found(name: str) -> None:
    for n, (_, path) in VOLUMES.items():
        r = subprocess.run(
            ["tart", "exec", name, "sudo", "test", "-e", f"{path}/lost+found"],
            capture_output=True, timeout=60,
        )
        assert r.returncode == 1, f"volume {n}: {path}/lost+found exists (test exit {r.returncode})"


def _source(name: str, path: str) -> str:
    return _guest(name, "findmnt", "-no", "SOURCE", "-T", path).strip()


def _owner_mode(name: str, path: str) -> str:
    return _guest(name, "stat", "-c", "%U:%G %a", path).strip()


def _uuid(name: str, dev: str) -> str:
    return _guest(name, "blkid", "-s", "UUID", "-o", "value", dev).strip()


def _size(name: str, path: str) -> int:
    return int(_guest(name, "df", "-B1", "--output=size", path).splitlines()[1])


def _assert_mounted(name: str, uuids: dict[str, str]) -> None:
    for n, (dev, path) in VOLUMES.items():
        assert _source(name, path) == dev, f"volume {n}: {path} is not mounted from {dev}"
        # The mount table also lists a mount hidden under a later one, so
        # check the filesystem actually reached at the path.
        visible = _guest(name, "stat", "-c", "%Hd:%Ld", path).strip()
        assert visible == _guest(name, "lsblk", "-dno", "MAJ:MIN", dev).strip(), \
            f"volume {n}: {path} does not reach {dev}; it is hidden under another mount"
        assert _uuid(name, dev) == uuids[n], f"volume {n}: {dev} does not carry its UUID"


@pytest.mark.contract
@pytest.mark.timeout(900)
def test_volume_mount_script_lifecycle(tmp_path):
    name = f"contract21-{secrets.token_hex(2)}"
    registry.append("sandbox", name)
    images = {n: tmp_path / f"{n}.img" for n in VOLUMES}
    for img in images.values():
        subprocess.run(["truncate", "-s", "1G", str(img)], check=True)
    clone = tmp_path / "a-clone.img"
    blank = tmp_path / "e.img"
    spare = tmp_path / "g.img"
    uuids = {n: str(uuid.uuid4()) for n in VOLUMES}
    try:
        subprocess.run(["tart", "pull", TEMPLATE], check=True, timeout=300)
        subprocess.run(["tart", "clone", TEMPLATE, name], check=True, timeout=60)
        with contract_softnet_env() as env, \
                tempfile.TemporaryDirectory(prefix="c21-") as log_dir:
            log_path = Path(log_dir) / "tart-run.log"

            with _booted(name, env, log_path, *images.values()) as proc:
                _guest(name, "useradd", "--create-home", "--user-group", "devm")
                _guest(name, "install", "-d", "-m", "0750", "/var/lib/rootowned")
                _guest(name, "sh", "-c", "echo secret > /var/lib/rootowned/f")
                _guest(name, "chmod", "0600", "/var/lib/rootowned/f")

                lines = _run_script(name, _render(uuids, ready=False))
                assert lines == [f"volume {n}: formatted" for n in MOUNT_ORDER]
                _assert_mounted(name, uuids)

                assert _owner_mode(name, "/var/lib/rootowned/f") == "root:root 600"
                assert _source(name, "/var/lib/rootowned/f") == "/dev/vdd", \
                    "existing content was not copied into the new volume"
                assert _guest(name, "cat", "/var/lib/rootowned/f") == "secret\n"
                assert _owner_mode(name, "/var/lib/rootowned") == "root:root 750"
                assert _owner_mode(name, "/srv") == "root:root 755"
                assert _owner_mode(name, "/srv/a") == "devm:devm 755"
                assert _owner_mode(name, "/home/devm/.cache") == "devm:devm 755"
                assert _owner_mode(name, "/home/devm/.cache/d") == "devm:devm 755"
                _assert_no_lost_found(name)

                _guest(name, "sh", "-c", "echo kept > /srv/a/data")
                c_size = _size(name, "/var/lib/rootowned")

                lines = _run_script(name, _render(uuids, ready=True))
                assert lines == [f"volume {n}: already mounted" for n in MOUNT_ORDER]
                _assert_mounted(name, uuids)
                _poweroff(name, proc, log_path)

            subprocess.run(["cp", "-c", str(images["a"]), str(clone)], check=True)
            subprocess.run(["truncate", "-s", "2G", str(images["c"])], check=True)
            subprocess.run(["truncate", "-s", "1G", str(blank)], check=True)
            subprocess.run(["truncate", "-s", "1G", str(spare)], check=True)
            uuids["a"] = str(uuid.uuid4())

            with _booted(name, env, log_path, clone, images["b"], images["c"], images["d"], blank, spare) as proc:
                lines = _run_script(name, _render(uuids, ready=True))
                assert lines == [f"volume {n}: mounted" for n in MOUNT_ORDER]
                _assert_mounted(name, uuids)
                # e2fsck -fy on the clone recreates lost+found.
                _assert_no_lost_found(name)
                assert _guest(name, "cat", "/srv/a/data") == "kept\n"

                # A disk devm set up before that now has no filesystem is
                # refused, never formatted.
                ready_blank = {"Name": "e", "Device": "/dev/vdf", "GuestPath": "/srv/e",
                               "UUID": str(uuid.uuid4()), "Ready": True}
                err = _refused(name, _render_mounts([ready_blank]))
                assert "volume e: disk /dev/vdf has no filesystem but devm set it up before; " \
                    "refusing to format it" in err, err
                assert _blank(name, "/dev/vdf"), "the refused disk was formatted"
                _guest(name, "test", "!", "-e", "/srv/e")

                # A symlink anywhere in the path is refused before anything
                # follows it: as the last component, and above it.
                _guest(name, "ln", "-s", "/var/lib/rootowned", "/srv/link")
                for path in ("/srv/link", "/srv/link/sub"):
                    linked = {**ready_blank, "GuestPath": path, "Ready": False}
                    err = _refused(name, _render_mounts([linked]))
                    real = path.replace("/srv/link", "/var/lib/rootowned")
                    assert f"volume e: {path} resolves to {real}; refusing to mount through a symlink" in err, err
                    assert _blank(name, "/dev/vdf"), f"the disk behind refused {path} was formatted"
                _guest(name, "test", "!", "-e", "/var/lib/rootowned/sub")

                # A disk not ready for this volume that holds a filesystem
                # with another UUID is not devm's to wipe.
                foreign = str(uuid.uuid4())
                _guest(name, "mkfs.ext4", "-q", "-U", foreign, "/dev/vdf")
                _guest(name, "sh", "-c", "mount /dev/vdf /mnt && echo theirs > /mnt/x && umount /mnt")
                unready = {**ready_blank, "Ready": False}
                err = _refused(name, _render_mounts([unready]))
                assert f"volume e: disk /dev/vdf holds a filesystem devm did not create for this volume " \
                    f"(UUID {foreign}); refusing to wipe it" in err, err
                assert _uuid(name, "/dev/vdf") == foreign, "the refused disk was reformatted"
                _guest(name, "test", "!", "-e", "/srv/e")

                # The same disk carrying the recorded UUID is a half-done
                # setup of this volume: it is redone from scratch.
                lines = _run_script(name, _render_mounts([{**unready, "UUID": foreign}]))
                assert lines == ["volume e: formatted"]
                assert _source(name, "/srv/e") == "/dev/vdf"
                _guest(name, "test", "!", "-e", "/srv/e/x")

                # A signature with no UUID, here a bare partition table, is
                # refused by name and left in place.
                _guest(name, "sh", "-c", "echo 'label: gpt' | sfdisk -q /dev/vdg")
                gpt = {"Name": "g", "Device": "/dev/vdg", "GuestPath": "/srv/g",
                       "UUID": str(uuid.uuid4()), "Ready": False}
                err = _refused(name, _render_mounts([gpt]))
                assert "volume g: disk /dev/vdg holds a gpt signature devm did not create for this volume; " \
                    "refusing to wipe it" in err, err
                assert _guest(name, "blkid", "-p", "-s", "PTTYPE", "-o", "value", "/dev/vdg").strip() == "gpt", \
                    "the refused disk's partition table was wiped"
                _guest(name, "test", "!", "-e", "/srv/g")
                assert _guest(name, "cat", "/var/lib/rootowned/f") == "secret\n"
                grown = _size(name, "/var/lib/rootowned")
                assert grown > c_size + 900 * MIB, \
                    f"filesystem not grown to the larger disk: {c_size} -> {grown}"
                _poweroff(name, proc, log_path)
    finally:
        subprocess.run(["tart", "delete", name], capture_output=True, timeout=30)
        registry.remove("sandbox", name)
