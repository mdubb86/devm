"""27: a failing install: step makes devm start exit non-zero with structured error.

Pin for the boot-integrity-gate provisioning UX. The guest runs one
composed bash script (internal/render.RenderProvisionScript) instead
of a per-step provisioner; a failing install: command fails the whole
"install" STAGE, and the daemon's start reports the failure
(internal/provision.StepFailure) as its result, which `devm start`
prints on stderr: `provision stage "install": provisioning script
exited <N>`. Individual commands are not echoed.
"""
import subprocess

import pytest

from helpers import COLD_START_TEST_TIMEOUT

pytestmark = pytest.mark.devm


@pytest.mark.timeout(COLD_START_TEST_TIMEOUT)
def test_install_step_fails_loud(workspace, devm):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  false\n"
        "}\n"
    )

    # devm start should exit non-zero. We capture combined stderr.
    devm.approve()
    proc = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True, timeout=300,
    )
    assert proc.returncode != 0, (
        f"devm start should exit non-zero on install failure; got rc=0\n"
        f"stdout={proc.stdout.decode()!r}\nstderr={proc.stderr.decode()!r}"
    )
    err = proc.stderr.decode()
    # The composed script names the failing STAGE (not the individual
    # command — the old per-step provisioner's per-command echo is gone).
    assert 'provision stage "install"' in err, (
        f"expected 'provision stage \"install\"' in stderr; got:\n{err}"
    )
    # ...and surfaces the exit detail the composed script DOES report on a
    # stage failure: the script's own exit code (StepFailure's wrapped err).
    assert "provisioning script exited" in err, (
        f"expected 'provisioning script exited' detail in stderr; got:\n{err}"
    )
