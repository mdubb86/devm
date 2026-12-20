"""51: a failing install step surfaces loud — non-zero exit, no zombie VM.

When any install step exits non-zero, `devm shell` MUST exit non-zero
and leave no half-created sandbox behind. A silently-broken sandbox
would defeat devm's loud-failure UX.

What this pins:
  - `devm shell` exits non-zero when install returns non-zero.
  - No VM is left behind after the failure (state == "absent").

What it doesn't cover (tested elsewhere):
  - Successful cold-start -> test_50.
  - Stop/teardown paths -> test_52, test_53.

install: failure = teardown, same as today. Mutagen-setup failure is a
NEW failure class handled parallel to this — see
test_mutagen_setup_failure_fails_loud (added in Task 11).
"""
from __future__ import annotations

import subprocess

import pytest

from helpers import COLD_START_TEST_TIMEOUT
from helpers.tart import TartSandbox

pytestmark = pytest.mark.devm


@pytest.mark.timeout(COLD_START_TEST_TIMEOUT)
def test_install_failure_surfaces_loud(devm, workspace):
    # Override the workspace config to use a failing install step.
    # `false` always exits 1.
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  false\n"
        "}\n"
    )

    # Run devm shell -- true; expect non-zero (install failure).
    devm.approve()
    p = subprocess.run(
        [devm.path, "start"],
        capture_output=True, cwd=str(workspace.path), timeout=300,
    )
    assert p.returncode != 0, (
        f"devm start should exit non-zero when install returns non-zero; "
        f"got rc={p.returncode}\nstderr={p.stderr.decode()}"
    )
    # No zombie VM should remain.
    vm = TartSandbox(name=workspace.vm_name)
    current = vm.state()
    assert current == "absent", (
        f"failed install must not leave a VM behind; "
        f"VM is still in state {current!r}"
    )
