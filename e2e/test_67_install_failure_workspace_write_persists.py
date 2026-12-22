"""67: install failure — $WORKSPACE writes survive the teardown that
follows it.

$WORKSPACE is the primary repo's guest directory, which lives on the
repo's volume image. A failing install: tears the VM down (loud failure
per test_51), but teardown keeps the image, so what install() wrote to
$WORKSPACE before failing is still there on the next start.

The probe:
  - install step 1: write a marker to $WORKSPACE/install-wrote.txt
  - install step 2: overwrite it with known content ("HELLO")
  - install step 3: exit 1 (deliberate failure)

What this pins:
  - `devm start` exits non-zero on a failing install:.
  - Failed install: leaves no VM behind, and keeps the repo's image.
  - After install() is fixed, the next start finds the file with its
    content in $WORKSPACE (the repo was not cloned again over it), and
    the guest's devm user can remove it.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.slot import RUNTIME_DIR
from helpers.tart import TartSandbox

pytestmark = pytest.mark.devm


@pytest.mark.timeout(420)
def test_install_failure_workspace_write_persists_and_is_removable(workspace, devm):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        '  touch "$WORKSPACE/install-wrote.txt"\n'
        """  sh -c 'echo HELLO > "$WORKSPACE/install-wrote.txt"'\n"""
        "  false\n"  # deliberate failure
        "}\n"
    )

    devm.approve()
    p = subprocess.run(
        [devm.path, "start"],
        capture_output=True, cwd=str(workspace.path), timeout=180,
    )
    assert p.returncode != 0, (
        f"devm start should exit non-zero on failing install; got rc=0\n"
        f"stderr={p.stderr.decode()}"
    )

    vm = TartSandbox(name=workspace.vm_name)
    current = vm.state()
    assert current == "absent", (
        f"failed install must not leave a VM behind; "
        f"VM is still in state {current!r}"
    )
    image = RUNTIME_DIR / workspace.vm_name / "volumes" / "main.img"
    assert image.is_file(), f"the failed start's teardown removed the repo image {image}"

    workspace.write_devm_sh("install() {\n  true\n}\n")
    devm.approve()
    p = subprocess.run(
        [devm.path, "start"],
        capture_output=True, cwd=str(workspace.path), timeout=180,
    )
    assert p.returncode == 0, f"start after fixing install failed:\n{p.stderr.decode()}"

    marker = f"/home/devm/{workspace.bare_repo_label()}/install-wrote.txt"
    r = subprocess.run(
        [devm.path, "exec", "cat", marker],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, (
        f"install()'s write to $WORKSPACE did not survive the failed start's "
        f"teardown:\n{r.stderr.decode()}"
    )
    assert r.stdout.decode().rstrip() == "HELLO", f"content mismatch: got {r.stdout.decode()!r}"

    r = subprocess.run(
        [devm.path, "exec", "rm", marker],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode == 0, f"the devm user cannot remove install()'s file:\n{r.stderr.decode()}"
