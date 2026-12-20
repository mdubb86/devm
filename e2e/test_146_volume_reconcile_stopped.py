"""146: adding a volume while the VM is stopped is picked up on the
next `devm start` without a manual reconcile step.

Cold-start, stop, add a volume to devm.yaml and approve it, then
`devm start` again. That start must create the new volume's mutagen
session, and the session must really back the declared guest path:
a file written there reaches the Mac mirror, survives teardown, and is
synced back into a fresh guest on the next cold-start. This is the
"reconcile-while-stopped is a dry-run; next start applies naturally"
contract from the spec.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.mutagen_e2e import entity_sessions, flush_all, mirror_path

pytestmark = pytest.mark.devm


@pytest.mark.timeout(600)
@pytest.mark.slow
def test_volume_added_while_stopped_picked_up_on_next_start(devm, workspace, sandbox_name):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  true\n"
        "}\n"
    )
    scratch_mirror = mirror_path(workspace.vm_name, "scratch")
    # Cold-start without a volume.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"first cold-start failed:\n{r.stderr.decode()}"
    sessions = entity_sessions(workspace.vm_name, "scratch")
    assert sessions == [], (
        f"a scratch session exists before the volume is declared: {sessions}"
    )

    # Stop, preserving disk.
    devm.stop(timeout=60)

    # Add the volume declaration while stopped.
    workspace.patch_devmyaml(
        volumes={"scratch": "/var/lib/scratch"},
    )
    devm.approve()

    start = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert start.returncode == 0, f"start after edit failed:\n{start.stderr.decode()}"
    sessions = entity_sessions(workspace.vm_name, "scratch")
    assert len(sessions) == 1, (
        f"start did not create exactly one session for the new volume: {sessions}"
    )

    # Prove the session really backs /var/lib/scratch: a guest write
    # reaches the Mac mirror, survives teardown, and comes back.
    r = subprocess.run(
        [devm.path, "exec", "--", "sudo", "sh", "-c",
         "echo persist > /var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"sentinel write failed:\n{r.stderr.decode()}"
    flush_all(workspace.vm_name)
    assert (scratch_mirror / "sentinel").read_text().strip() == "persist", (
        f"guest write to /var/lib/scratch did not reach {scratch_mirror}"
    )

    devm.teardown(yes=True, timeout=60)

    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start after teardown failed:\n{r.stderr.decode()}"
    flush_all(workspace.vm_name)
    r = subprocess.run(
        [devm.path, "exec", "--", "cat", "/var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"post-teardown read failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().strip() == "persist"
