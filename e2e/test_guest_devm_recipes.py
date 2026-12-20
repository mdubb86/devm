"""Guest-side: devm recipes list/get/asset ls/asset get succeed against
the daemon's cached DB via the softnet route.

The fixture seeds the e2e daemon's recipes cache from source (see
helpers/recipes_cache.py), so the assertions run against exactly the
current source tree, and restores it after.
"""
import subprocess
from typing import Iterator

import pytest

from helpers.devm import Devm
from helpers.recipes_cache import seeded_daemon_recipes_cache
from helpers.workspace import Workspace

pytestmark = pytest.mark.devm

# Its steps' timeouts summed plus 60 s, so a slow step fails with its own message first.
RECIPES_TEST_TIMEOUT = 120 + 30 + 180 + 6 * 30 + 60


@pytest.fixture
def seed_daemon_recipes_db() -> Iterator[None]:
    with seeded_daemon_recipes_cache():
        yield


@pytest.mark.timeout(RECIPES_TEST_TIMEOUT)
def test_guest_devm_recipes(
    workspace: Workspace, devm: Devm, seed_daemon_recipes_db: None,
) -> None:
    workspace.write_devmyaml()
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed: {r.stderr.decode()}"

    # recipes list — expect JSON.
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "list"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"devm recipes list failed: {r.stderr.decode()}"
    assert r.stdout.strip().startswith(b"["), (
        f"expected JSON array, got {r.stdout[:100]!r}"
    )

    # recipes get — markdown body.
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "get", "tool/ai/claude"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"devm recipes get failed: {r.stderr.decode()}"
    assert b"Claude Code" in r.stdout, "recipe body missing expected marker"

    # recipes asset ls.
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "asset", "ls", "tool/ai/claude"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"devm recipes asset ls failed: {r.stderr.decode()}"
    assert b"devm-guest.md" in r.stdout, f"missing expected asset: {r.stdout!r}"

    # recipes asset get — raw bytes.
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "asset", "get",
         "tool/ai/claude", "devm-guest.md"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"devm recipes asset get failed: {r.stderr.decode()}"
    assert b"devm propose" in r.stdout, "asset content missing expected marker"

    # invalid path → exit 2 (daemon 400 → runner maps to 2).
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "asset", "get",
         "tool/ai/claude", "../etc/passwd"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 2, (
        f"expected exit 2 for invalid path, got {r.returncode}: {r.stderr.decode()}"
    )

    # missing asset → exit 3 (daemon 404 → runner maps to 3).
    r = subprocess.run(
        [devm.path, "exec", "devm", "recipes", "asset", "get",
         "tool/ai/claude", "skills/nope.md"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 3, (
        f"expected exit 3 for missing asset, got {r.returncode}: {r.stderr.decode()}"
    )
