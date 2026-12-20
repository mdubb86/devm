"""220: the in-sync guard (internal/syncguard).

Before creating a fresh mutagen session over existing content, devm
checks whether the session would overwrite anything in the guest: a
path present on both sides that differs in content, type, executable
bit, or symlink target, after skipping the session's ignored paths.
Paths on one side only are copied by the first sync and never block it
(pinned in test_mutagen_contract_14).

The volume scenarios drive the guard through a live `devm reconcile`
that adds a brand-new `volumes:` entry (apply_live's path), having
pre-populated the Mac mirror and/or guest target directly beforehand.
The cold-start scenario drives it through `devm start` (SetupVolumesPhase)
for a primary repo whose session was lost while the VM was stopped.
"""
# NOTE: mutagen setup runs before devm.sh's install() and startup(), over the tart exec transport
from __future__ import annotations
import subprocess

import pytest

from helpers.mutagen_e2e import (
    entity_sessions, mirror_path, sync_terminate,
)

pytestmark = pytest.mark.devm


def _start(devm, workspace):
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"


def _write_guest_dir(devm, workspace, guest_path: str, files: dict[str, str]) -> None:
    """Create guest_path (as root) and populate it with files (relative
    name -> content), owned by devm."""
    script = f"mkdir -p {guest_path}\n"
    for name, content in files.items():
        script += f"mkdir -p \"$(dirname {guest_path}/{name})\"\n"
        script += f"printf '%s' {content!r} > {guest_path}/{name}\n"
    script += f"chown -R devm:devm {guest_path}\n"
    r = subprocess.run(
        [devm.path, "shell", "--", "sudo", "sh", "-c", script],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"guest pre-population failed:\n{r.stderr.decode()}"


def _write_mac_mirror(vm_name: str, label: str, files: dict[str, str]) -> None:
    d = mirror_path(vm_name, label)
    d.mkdir(parents=True, exist_ok=True)
    for name, content in files.items():
        (d / name).parent.mkdir(parents=True, exist_ok=True)
        (d / name).write_text(content)


def _add_volume_and_reconcile(devm, workspace, label: str, guest_path: str):
    workspace.patch_devmyaml(volumes={label: guest_path})
    devm.approve()
    return devm.reconcile(yes=True, timeout=60, check=False)


@pytest.mark.timeout(240)
def test_guard_both_empty_ok(devm, workspace):
    _start(devm, workspace)
    r = _add_volume_and_reconcile(devm, workspace, "emptyboth", "/mnt/emptyboth")
    assert r.returncode == 0, f"reconcile failed:\n{r.stderr.decode()}"
    assert len(entity_sessions(workspace.vm_name, "emptyboth")) == 1


@pytest.mark.timeout(240)
def test_guard_mac_populated_guest_empty_ok(devm, workspace):
    _start(devm, workspace)
    _write_mac_mirror(workspace.vm_name, "macfirst", {"f.txt": "hello"})

    r = _add_volume_and_reconcile(devm, workspace, "macfirst", "/mnt/macfirst")
    assert r.returncode == 0, f"reconcile failed:\n{r.stderr.decode()}"
    assert len(entity_sessions(workspace.vm_name, "macfirst")) == 1


@pytest.mark.timeout(240)
def test_guard_guest_extras_and_ignored_content_ok(devm, workspace):
    """Both sides share an identical file (hashed on both sides); the
    guest also holds ignored content and non-ignored files the Mac
    lacks. Nothing would be overwritten, so the guard passes."""
    _start(devm, workspace)
    _write_guest_dir(devm, workspace, "/mnt/extras", {
        "shared.txt": "same",
        "node_modules/pkg/index.js": "ignored",
        ".ruff_cache/0.1/abc": "guest-only cache",
    })
    _write_mac_mirror(workspace.vm_name, "extras", {"shared.txt": "same"})

    r = _add_volume_and_reconcile(devm, workspace, "extras", "/mnt/extras")
    assert r.returncode == 0, (
        f"reconcile should accept guest-only and ignored content:\n{r.stderr.decode()}"
    )
    assert len(entity_sessions(workspace.vm_name, "extras")) == 1


@pytest.mark.timeout(240)
def test_guard_conflicting_content_rejected(devm, workspace):
    """Same path, same size, different content: only the guest's hash
    can tell them apart, and the Mac copy would overwrite the guest's."""
    _start(devm, workspace)
    _write_guest_dir(devm, workspace, "/mnt/divergent", {"a.txt": "bbb", "guest-only.txt": "g"})
    _write_mac_mirror(workspace.vm_name, "divergent", {"a.txt": "aaa", "mac-only.txt": "m"})

    r = _add_volume_and_reconcile(devm, workspace, "divergent", "/mnt/divergent")
    assert r.returncode != 0, (
        f"reconcile should reject conflicting content; got exit 0:\n{r.stdout.decode()!r}"
    )
    err = r.stderr.decode()
    assert (
        "in-sync guard failed for divergent: 1 path would be overwritten "
        "in the guest by the Mac copy: a.txt (content differs)"
    ) in err, f"expected the rejection to name exactly a.txt; got:\n{err}"
    assert entity_sessions(workspace.vm_name, "divergent") == [], (
        "no session should have been created for the rejected label"
    )


@pytest.mark.timeout(420)
def test_guard_cold_start_after_lost_session_ok(devm, workspace):
    """The guest repo gains installed dependencies and tool caches; the
    session is then lost while the VM is stopped, so the next start
    creates a fresh session over two populated sides. The guest holds
    thousands of entries the Mac mirror lacks, none of them conflicting,
    so the start succeeds."""
    workspace.write_devmyaml()  # default repos.main only
    label = workspace.bare_repo_label()
    guest_repo = f"/home/devm/{label}"
    _start(devm, workspace)

    script = (
        f"cd {guest_repo} && "
        "for i in $(seq 1 300); do mkdir -p node_modules/p$i && echo x > node_modules/p$i/index.js; done && "
        "mkdir -p .venv/lib .ruff_cache/0.1 && echo y > .venv/lib/site.py && echo z > .ruff_cache/0.1/abc"
    )
    r = subprocess.run(
        [devm.path, "shell", "--", "sh", "-c", script],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"guest setup failed:\n{r.stderr.decode()}"

    devm.stop(timeout=60)
    sessions = entity_sessions(workspace.vm_name, label)
    assert len(sessions) == 1, f"expected the repo session after stop, got {sessions}"
    t = sync_terminate(sessions[0]["identifier"])
    assert t.returncode == 0, f"terminate failed: {t.stderr}"

    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, (
        f"devm start over a populated guest with no conflicts must succeed:\n{r.stderr.decode()}"
    )
    assert len(entity_sessions(workspace.vm_name, label)) == 1, "a fresh repo session must exist"
