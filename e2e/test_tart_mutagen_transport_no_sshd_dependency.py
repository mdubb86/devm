"""Prove sync works even when guest sshd is dead. Confirms that mutagen's
transport doesn't touch sshd at all.

`devm shell` itself runs over ssh, so once sshd is stopped the guest is
reached only through sync: a guest job started beforehand waits for a
file the Mac writes and copies it back, and the copy arriving on the Mac
proves both directions.
"""
from __future__ import annotations
import subprocess
import time
import pytest
from helpers.mutagen_e2e import flush_all, mirror_path

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_sync_works_without_sshd(devm, workspace):
    workspace.write_devmyaml()
    devm.approve()
    r = subprocess.run([devm.path, "start"], cwd=str(workspace.path),
                       capture_output=True, timeout=180)
    assert r.returncode == 0, r.stderr.decode()
    label = workspace.bare_repo_label()
    guest_file = f"/home/devm/{label}/post-sshd-stop.txt"

    # A guest job, outside any ssh session, that copies the Mac's file
    # back once sync delivers it; then sshd is stopped.
    r = subprocess.run(
        [devm.path, "shell", "--", "sh", "-c",
         f"sudo systemd-run --quiet --uid=devm --unit=e2e-sshd-ack "
         f"sh -c 'until [ -f {guest_file} ]; do sleep 0.2; done; "
         f"cp {guest_file} {guest_file}.ack' && sudo systemctl stop ssh"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()

    r = subprocess.run([devm.path, "shell", "--", "true"],
                       cwd=str(workspace.path), capture_output=True, timeout=60)
    assert r.returncode != 0, "devm shell still reached the guest: sshd is not stopped"

    mirror = mirror_path(workspace.vm_name, label)
    (mirror / "post-sshd-stop.txt").write_text("hello")

    ack = mirror / "post-sshd-stop.txt.ack"
    deadline = time.monotonic() + 60
    while not ack.exists() and time.monotonic() < deadline:
        flush_all(workspace.vm_name)
    assert ack.exists(), "the guest's copy never synced back to the Mac"
    assert ack.read_text() == "hello"
