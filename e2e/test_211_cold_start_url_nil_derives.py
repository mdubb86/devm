"""211: a URL-omitted primary repo derives its clone URL from
`git remote get-url origin` in the Mac cwd, and its label (its guest
directory under /home/devm) defaults to the Mac cwd's basename.

`repos.main` declares no `url:`. schema.RepoConfig.ResolveLabel falls
back to the Mac cwd's basename for exactly this shape -- the URL-nil
primary. An explicit `url:` winning over `origin` is test_171.
"""
from __future__ import annotations
import subprocess

import pytest

pytestmark = pytest.mark.devm


def _git_init_with_origin(path, origin_url: str) -> None:
    subprocess.run(["git", "init", "-q", str(path)], check=True)
    subprocess.run(["git", "-C", str(path), "remote", "add", "origin", origin_url], check=True)


@pytest.mark.timeout(300)
def test_cold_start_url_nil_derives(devm, workspace):
    origin_url = workspace.bare_repo_url()
    _git_init_with_origin(workspace.path, origin_url)

    # No `url:` -> devm must derive it from `origin`, and the label
    # falls back to the basename of the Mac cwd (workspace.path).
    # Hello-World is public; no secret needed.
    workspace.write_devmyaml(repos={"main": {}})

    label = workspace.path.name
    guest_dir = f"/home/devm/{label}"

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"derived-URL cold-start failed:\n{r.stderr.decode()}"

    r = subprocess.run(
        [devm.path, "shell", "--", "test", "-d", f"{guest_dir}/.git"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"{guest_dir}/.git missing -- label should default to the Mac cwd's "
        f"basename ({label!r}) for a URL-nil primary:\n{r.stderr.decode()}"
    )

    # Hello-World ships a `README` (no extension).
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", guest_dir],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "README" in r.stdout.decode(), (
        f"expected README in cloned tree; got:\n{r.stdout.decode()}"
    )
