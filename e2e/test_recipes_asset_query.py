"""Mac-side: devm recipes asset ls / asset get returns the claude recipe's assets.

The recipes cache is the daemon's, so the test seeds the e2e daemon's
cache from the source tree (see helpers/recipes_cache.py), fresh enough
that the daemon's lazy sync makes no GitHub round trip.
"""
import subprocess

import pytest

from helpers.devm import Devm
from helpers.recipes_cache import seeded_daemon_recipes_cache
from helpers.workspace import Workspace

pytestmark = pytest.mark.devm


def test_recipes_asset_ls_and_get(devm: Devm, workspace: Workspace) -> None:
    with seeded_daemon_recipes_cache():
        _assert_asset_ls_and_get(devm, workspace)


def _assert_asset_ls_and_get(devm: Devm, workspace: Workspace) -> None:
    # Sanity check: list returns something against the seeded DB.
    r = subprocess.run(
        [devm.path, "recipes", "list"],
        cwd=str(workspace.path), capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"recipes list failed: {r.stderr.decode()}"

    # ls the claude recipe's assets — two files shipped in
    # recipes/ai/claude-assets/.
    r = subprocess.run(
        [devm.path, "recipes", "asset", "ls", "tool/ai/claude"],
        cwd=str(workspace.path), capture_output=True, timeout=15,
    )
    assert r.returncode == 0, f"asset ls failed: {r.stderr.decode()}"
    listing = r.stdout.decode().strip().splitlines()
    assert len(listing) == 2, f"expected 2 assets, got: {listing!r}"
    paths = [line.rsplit("\t", 1)[-1] for line in listing]
    assert "devm-guest.md" in paths
    assert "claude-local-mac.md" in paths

    # get one asset — bytes must be non-empty and contain a known
    # marker from the source content.
    r = subprocess.run(
        [devm.path, "recipes", "asset", "get", "tool/ai/claude", "devm-guest.md"],
        cwd=str(workspace.path), capture_output=True, timeout=15,
    )
    assert r.returncode == 0, f"asset get failed: {r.stderr.decode()}"
    assert len(r.stdout) > 0
    assert b"devm propose" in r.stdout, "asset content missing expected marker"

    # invalid path → non-zero exit, actionable stderr.
    r = subprocess.run(
        [devm.path, "recipes", "asset", "get", "tool/ai/claude", "../etc/passwd"],
        cwd=str(workspace.path), capture_output=True, timeout=15,
    )
    assert r.returncode != 0
    assert b"invalid" in r.stderr.lower()

    # missing asset → non-zero exit, actionable stderr.
    r = subprocess.run(
        [devm.path, "recipes", "asset", "get", "tool/ai/claude", "skills/nonexistent.md"],
        cwd=str(workspace.path), capture_output=True, timeout=15,
    )
    assert r.returncode != 0
    assert b"asset" in r.stderr.lower() or b"not found" in r.stderr.lower()
