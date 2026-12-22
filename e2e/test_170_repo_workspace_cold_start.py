"""170: primary-only repo workspace hydrates on cold-start.

Pins:
1. Cold-start with `repos.main:` clones into the guest at
   `/home/devm/<label>/` (label defaults to the bare-clone name derived
   from the URL).
2. The guest sees the cloned content there, and install() already sees
   it.
3. A `commands.<name>.startup: true` command fires post-hydration and
   its output is visible in the guest.
4. The clone lives on the repo's own volume image, named for the
   `repos:` key, under the project's volumes directory.

There's no `.vm` symlink and no live bind mount at the Mac cwd: the
guest path and the Mac cwd are independent.
"""
from __future__ import annotations
import subprocess

import pytest
import yaml

from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm


@pytest.mark.timeout(300)
def test_repo_workspace_cold_start(devm, workspace, sandbox_name):
    label = workspace.bare_repo_label()
    workspace.write_devmyaml(
        repos={
            "main": {
                "url": workspace.bare_repo_url(),
                "primary": True,
                "commands": ["write-sentinel"],
            },
        },
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        # This install() step reads a file that only exists once the
        # repo is cloned into $WORKSPACE. If cold-start ran
        # install() before hydration finished, this fails and `devm
        # start` exits non-zero -- the return-code check below is the
        # ordering proof. README ships in the hello-world bare repo.
        "  test -f $WORKSPACE/README\n"
        "}\n"
        "write-sentinel() {\n"
        "  echo hi > $WORKSPACE/startup-sentinel\n"
        "}\n"
        "startup() {\n"
        f"  (cd /home/devm/{label} && write-sentinel)\n"
        "}\n"
    )

    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=180,
    )
    assert r.returncode == 0, r.stderr.decode()

    # Guest sees the cloned content at /home/devm/<label>.
    # Hello-World ships a `README` (no extension).
    r = subprocess.run(
        [devm.path, "shell", "--", "ls", f"/home/devm/{label}"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "README" in r.stdout.decode(), (
        f"expected README in guest tree; got:\n{r.stdout.decode()}"
    )

    # Startup command fired post-hydration.
    r = subprocess.run(
        [devm.path, "shell", "--", "cat", f"/home/devm/{label}/startup-sentinel"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, r.stderr.decode()
    assert "hi" in r.stdout.decode()

    # The startup: command needed no network access of its own — it
    # only touches the already-hydrated workspace. The devm.yaml's
    # `network.allow` list carries only what the repo clone needs
    # (github.com); nothing was added on the command's account.
    cfg = yaml.safe_load(workspace.devm_yaml_path.read_text())
    assert cfg.get("network", {}).get("allow") == ["github.com"], (
        f"expected no network.allow entries beyond the repo clone's "
        f"github.com; got: {cfg.get('network')!r}"
    )

    image = RUNTIME_DIR / workspace.vm_name / "volumes" / "main.img"
    assert image.is_file(), f"no volume image for repos.main at {image}"
