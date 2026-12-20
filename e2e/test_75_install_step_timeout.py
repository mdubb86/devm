"""75: an install step that runs longer than DEVM_INSTALL_STEP_TIMEOUT_S
makes `devm start` exit non-zero, and the failure surfaces as the
composed script's "install" provision stage.

The step timeout is DEVM_INSTALL_STEP_TIMEOUT_S (default 600s), enforced
by the composed provisioning script's `timeout %d` wrapper
(render.RenderProvisionUserScript).
"""
import os
import subprocess

import pytest

from helpers import COLD_START_TEST_TIMEOUT

pytestmark = pytest.mark.devm


@pytest.mark.timeout(COLD_START_TEST_TIMEOUT)
def test_install_step_exceeds_timeout(workspace, devm):
    # 1-second timeout, 5-second sleep. `timeout 1` inside the composed
    # script kills the install: command with exit 124; `set -eo pipefail`
    # aborts the script right there, so the failure is classified at the
    # "install" stage. If DEVM_INSTALL_STEP_TIMEOUT_S were ignored (the
    # regression this test pins), `sleep 5` would finish under the 600s
    # default and `devm start` would exit 0, failing the returncode
    # assertion below.
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  sleep 5\n"
        "}\n"
    )
    env = os.environ.copy()
    env["DEVM_INSTALL_STEP_TIMEOUT_S"] = "1"
    devm.approve()
    proc = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True, timeout=300,
        env=env,
    )
    assert proc.returncode != 0, (
        f"devm start should exit non-zero on install timeout; got rc=0\n"
        f"stderr={proc.stderr.decode()!r}"
    )
    err = proc.stderr.decode()
    # Failure is classified at the "install" provision stage
    # (provision.StepFailure's stage name).
    assert 'provision stage "install"' in err, (
        f"expected 'provision stage \"install\"' in stderr; got:\n{err}"
    )
    # `timeout 1` kills the step with exit 124, and the script propagates
    # that exit code — proves the 1s override actually fired, not some
    # unrelated install failure. The phrase is provision.execScript's.
    assert "provisioning script exited 124" in err, (
        f"expected the timeout-killed exit code 124 in stderr; got:\n{err}"
    )
