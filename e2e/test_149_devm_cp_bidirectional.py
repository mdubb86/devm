"""149: devm cp copies between the Mac and the sandbox over ssh, byte-exact.

Against one running project:

  A. A file uploads and downloads back unchanged.
  B. stdin uploads and stdout downloads, as raw bytes.
  C. A directory uploads with a 0755 and a 0664 file inside, which keep
     their modes in the guest (whatever its umask) and on the way back.
  D. A root-owned destination (/opt) is written with sudo, and a file
     only root can read downloads with sudo.
  E. A symlink named as the source downloads as its target, and a hard
     link in a directory arrives as a regular file.
  F. A root-owned file in a directory devm can write is replaced as
     root.

cp prints nothing on success. No sudo on the Mac, so it runs under the
`devm` marker.
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.devm

# Every byte value, so a text-mode or newline-translating path shows.
PAYLOAD = bytes(range(256)) * 64


def _cold_start(devm, workspace) -> None:
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, (
        f"cold-start failed:\n"
        f"stdout={r.stdout.decode()!r}\n"
        f"stderr={r.stderr.decode()!r}"
    )


def _cp(devm, workspace, *args: str, stdin: bytes | None = None) -> bytes:
    r = subprocess.run(
        [devm.path, "cp", *args],
        cwd=str(workspace.path), input=stdin, capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"devm cp {' '.join(args)} failed: rc={r.returncode} "
        f"stderr={r.stderr.decode()!r}"
    )
    assert r.stderr == b"", f"devm cp printed on success: {r.stderr.decode()!r}"
    return r.stdout


def _guest(devm, workspace, *argv: str) -> bytes:
    r = subprocess.run(
        [devm.path, "exec", *argv],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, (
        f"devm exec {' '.join(argv)} failed: rc={r.returncode} "
        f"stderr={r.stderr.decode()!r}"
    )
    return r.stdout


@pytest.mark.slow
@pytest.mark.timeout(600)
def test_devm_cp_round_trips(devm, workspace, sandbox_name, tmp_path):
    workspace.write_devmyaml()
    _cold_start(devm, workspace)

    try:
        # A. A file, up and back.
        src = tmp_path / "payload.bin"
        src.write_bytes(PAYLOAD)
        _cp(devm, workspace, str(src), ":/home/devm/payload.bin")
        assert _guest(devm, workspace, "cat", "/home/devm/payload.bin") == PAYLOAD
        back = tmp_path / "payload-back.bin"
        _cp(devm, workspace, ":/home/devm/payload.bin", str(back))
        assert back.read_bytes() == PAYLOAD

        # B. stdin up, stdout down.
        _cp(devm, workspace, "-", ":/home/devm/stdin.bin", stdin=PAYLOAD)
        assert _cp(devm, workspace, ":/home/devm/stdin.bin", "-") == PAYLOAD

        # C. A directory with a 0755 file inside.
        tree = tmp_path / "tree"
        (tree / "sub").mkdir(parents=True)
        run_sh = tree / "run.sh"
        run_sh.write_bytes(b"#!/bin/sh\necho hi\n")
        run_sh.chmod(0o755)
        (tree / "sub" / "data.bin").write_bytes(PAYLOAD)
        # Group-writable: survives the guest's umask only with tar -p.
        shared = tree / "sub" / "shared"
        shared.write_bytes(b"shared\n")
        shared.chmod(0o664)
        _cp(devm, workspace, str(tree), ":/home/devm/tree")
        assert _guest(devm, workspace, "stat", "-c", "%a", "/home/devm/tree/run.sh") == b"755\n"
        assert _guest(devm, workspace, "/home/devm/tree/run.sh") == b"hi\n"
        assert _guest(devm, workspace, "cat", "/home/devm/tree/sub/data.bin") == PAYLOAD
        assert _guest(devm, workspace, "stat", "-c", "%a", "/home/devm/tree/sub/shared") == b"664\n"
        tree_back = tmp_path / "tree-back"
        _cp(devm, workspace, ":/home/devm/tree", str(tree_back))
        assert (tree_back / "run.sh").read_bytes() == b"#!/bin/sh\necho hi\n"
        assert (tree_back / "run.sh").stat().st_mode & 0o777 == 0o755
        assert (tree_back / "sub" / "data.bin").read_bytes() == PAYLOAD

        # E. A symlink named as the source downloads as its target; a
        #    hard link in a directory arrives as a regular file.
        _guest(devm, workspace, "ln", "-s", "payload.bin", "/home/devm/payload-link")
        link_back = tmp_path / "link-back.bin"
        _cp(devm, workspace, ":/home/devm/payload-link", str(link_back))
        assert not link_back.is_symlink()
        assert link_back.read_bytes() == PAYLOAD
        _guest(devm, workspace, "ln", "/home/devm/tree/sub/data.bin", "/home/devm/tree/sub/hard.bin")
        hard_back = tmp_path / "hard-back"
        _cp(devm, workspace, ":/home/devm/tree", str(hard_back))
        assert (hard_back / "sub" / "hard.bin").read_bytes() == PAYLOAD
        assert (hard_back / "sub" / "data.bin").read_bytes() == PAYLOAD

        # D. A root-owned destination, then a file only root can read.
        _guest(devm, workspace, "sudo", "mkdir", "-p", "/opt/devm-cp-probe")
        _cp(devm, workspace, str(src), ":/opt/devm-cp-probe/payload.bin")
        assert _guest(devm, workspace, "sudo", "cat", "/opt/devm-cp-probe/payload.bin") == PAYLOAD
        assert _guest(devm, workspace, "stat", "-c", "%U", "/opt/devm-cp-probe/payload.bin") == b"root\n"
        _guest(devm, workspace, "sudo", "chmod", "600", "/opt/devm-cp-probe/payload.bin")
        root_back = tmp_path / "root-back.bin"
        _cp(devm, workspace, ":/opt/devm-cp-probe/payload.bin", str(root_back))
        assert root_back.read_bytes() == PAYLOAD

        # F. A root-owned file in a directory devm can write is replaced
        #    as root, not by a devm-owned file.
        _guest(devm, workspace, "sudo", "install", "-o", "root", "-m", "644", "/dev/null", "/home/devm/root-owned")
        _cp(devm, workspace, str(src), ":/home/devm/root-owned")
        assert _guest(devm, workspace, "cat", "/home/devm/root-owned") == PAYLOAD
        assert _guest(devm, workspace, "stat", "-c", "%U", "/home/devm/root-owned") == b"root\n"
    finally:
        subprocess.run(
            [devm.path, "exec", "sudo", "rm", "-rf", "/opt/devm-cp-probe", "/home/devm/root-owned"],
            cwd=str(workspace.path), capture_output=True, timeout=10,
        )
