"""174: a plain scratch `volumes:` entry coexists with a `repos:`
secondary.

Each lives on its own volume image. This pins that both coexist
correctly in one project: the scratch volume is empty in the guest on
cold-start and keeps a guest-written sentinel across a teardown +
restart cycle, while the repo secondary is cloned in the guest and its
clone survives the same cycle.
"""
from __future__ import annotations
import subprocess

import pytest

pytestmark = pytest.mark.devm

# Public github secondary — distinct from the fixture's Hello-World
# so we can pin distinctive top-level files.
SECONDARY_URL = "https://github.com/octocat/Spoon-Knife.git"


@pytest.mark.timeout(400)
def test_scratch_and_repo_volumes_coexist(devm, workspace):
    secondary_label = "Spoon-Knife"

    workspace.write_devmyaml(
        repos={
            "main": {
                "url": workspace.bare_repo_url(),
                "primary": True,
            },
            "secondary": {
                "url": SECONDARY_URL,
            },
        },
        volumes={"scratch": "/var/lib/scratch"},
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"cold-start failed:\n{r.stderr.decode()}"

    # Scratch volume: empty on cold-start; the mount script removes an
    # empty lost+found.
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", "/var/lib/scratch"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert r.stdout.decode().strip() == "", (
        f"scratch volume should be empty, got: {r.stdout.decode()!r}"
    )

    # Repo secondary: hydrated in the guest.
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", f"/home/devm/{secondary_label}"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "index.html" in r.stdout.decode(), (
        f"secondary Spoon-Knife tree missing index.html; got:\n{r.stdout.decode()}"
    )

    # Write a sentinel into scratch, then teardown + restart.
    r = subprocess.run(
        [devm.path, "shell", "--", "sudo", "sh", "-c",
         "echo hi > /var/lib/scratch/sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()

    devm.teardown(yes=True, timeout=60)

    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"restart cold-start failed:\n{r.stderr.decode()}"

    # Scratch persisted the sentinel and nothing else appeared.
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", "/var/lib/scratch"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert r.stdout.decode().strip() == "sentinel"

    # Repo secondary's clone survived too.
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", f"/home/devm/{secondary_label}"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "index.html" in r.stdout.decode()
