"""225: a `repos:` map with a URL-omitted primary and a URL-set
secondary with an explicit `label:` hydrates both, each into its own
guest directory.

schema.PrimaryRepoName (internal/schema/schema.go) resolves
the sole URL-nil entry as primary when no entry is explicitly marked
`primary: true`.
"""
from __future__ import annotations
import subprocess

import pytest

pytestmark = pytest.mark.devm

# Second public github repo used as the secondary. Small, stable, and
# has a distinctive filename (`index.html`) we can pin against. Any
# other tiny public repo would do.
SECONDARY_URL = "https://github.com/octocat/Spoon-Knife.git"


@pytest.mark.timeout(300)
def test_repos_map_and_primary(devm, workspace):
    # Primary: workspace becomes a git repo whose `origin` points at
    # the fixture's public URL. `repos.main` omits `url:` so devm must
    # derive it from `git remote get-url origin`, and the label falls
    # back to the basename of the Mac cwd (the workspace dir).
    subprocess.run(["git", "init", "-q", str(workspace.path)], check=True)
    subprocess.run(
        ["git", "-C", str(workspace.path), "remote", "add", "origin", workspace.bare_repo_url()],
        check=True,
    )

    primary_label = workspace.path.name
    secondary_label = "spoon-knife"

    workspace.write_devmyaml(
        repos={
            "main": {},  # url derived from `origin`
            "secondary": {
                "url": SECONDARY_URL,
                "label": secondary_label,
            },
        },
        # Extend network.allow beyond the default (github.com only) —
        # SECONDARY_URL also points at github.com, so the fixture
        # default covers it, but be explicit.
        network={"allow": ["github.com"]},
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"

    # Both repos land in the guest at /home/devm/<label>.
    r = subprocess.run(
        [devm.path, "shell", "--", "test", "-d", f"/home/devm/{primary_label}/.git"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"primary label {primary_label!r} missing in guest:\n{r.stderr.decode()}"
    )
    r = subprocess.run(
        [devm.path, "shell", "--", "test", "-d", f"/home/devm/{secondary_label}/.git"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"secondary label {secondary_label!r} missing in guest:\n{r.stderr.decode()}"
    )

    # Each has its own content: Hello-World's `README`, Spoon-Knife's
    # `index.html`.
    for path in (f"/home/devm/{primary_label}/README",
                 f"/home/devm/{secondary_label}/index.html"):
        r = subprocess.run(
            [devm.path, "exec", "test", "-f", path],
            cwd=str(workspace.path), capture_output=True, timeout=60,
        )
        assert r.returncode == 0, f"{path} missing in the guest:\n{r.stderr.decode()}"
