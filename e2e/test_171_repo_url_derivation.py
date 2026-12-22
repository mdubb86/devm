"""171: an explicit `repos.<name>.url` wins over the cwd's git `origin`.

The cwd is a git repo whose `origin` points at a URL that can't be
cloned, while `repos.main.url` names the fixture's real repo. The start
must clone the explicit URL: if devm derived the URL from `origin`
instead, the clone, and so the start, would fail.

Deriving the URL when `url:` is omitted is test_211.
"""
from __future__ import annotations
import subprocess

import pytest

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_repo_url_explicit_overrides_origin(devm, workspace):
    subprocess.run(["git", "init", "-q", str(workspace.path)], check=True)
    subprocess.run(
        ["git", "-C", str(workspace.path), "remote", "add", "origin",
         "file:///no/such/decoy-repo.git"],
        check=True,
    )
    workspace.write_devmyaml(
        repos={"main": {"url": workspace.bare_repo_url(), "primary": True}},
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, (
        f"explicit repos.main.url cold-start failed (may indicate devm "
        f"derived from origin instead of using the explicit URL):\n"
        f"{r.stderr.decode()}"
    )

    repo = f"/home/devm/{workspace.bare_repo_label()}"
    r = subprocess.run(
        [devm.path, "exec", "git", "-C", repo, "remote", "get-url", "origin"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert r.stdout.decode().strip() == workspace.bare_repo_url()
    r = subprocess.run(
        [devm.path, "exec", "test", "-f", f"{repo}/README"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"{repo}/README missing in the guest:\n{r.stderr.decode()}"
