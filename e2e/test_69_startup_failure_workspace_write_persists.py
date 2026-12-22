"""69: startup failure: a file a failing service writes to the workspace
stays there, and the VM stays up.

Companion to test_67. A service with `restart: no` that exits non-zero
is marked failed by systemd, but the VM stays running (unlike install:
failure, which tears down the VM).

Setup:
  - install: pre-writes a helper script that writes to $WORKSPACE then
    exits 1. This avoids shell metacharacters in ExecStart=.
  - service "failsvc": exec's the helper script. restart: no (systemd
    won't retry).

The start fails naming the service, the VM is running, and the guest's
non-root user (tart exec's; `devm exec` refuses a project whose start
failed) can read and remove the file at $WORKSPACE/startup-wrote.txt.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.tart import TartSandbox
from helpers.wait import wait_until

pytestmark = pytest.mark.devm


@pytest.mark.timeout(240)
def test_startup_failure_workspace_write_persists(workspace, devm, sandbox_name):
    marker = f"/home/devm/{workspace.bare_repo_label()}/startup-wrote.txt"

    # Pre-write a helper script via install: to avoid shell metacharacters
    # in ExecStart= (exec: joins argv with spaces without quoting). The
    # script writes to $WORKSPACE and exits 1 so systemd marks failsvc as
    # "failed".
    install_script = (
        "printf '#!/bin/sh\\necho STARTUP_FAILED > \"$WORKSPACE/startup-wrote.txt\"\\nexit 1\\n'"
        " > /tmp/run-failsvc.sh && chmod +x /tmp/run-failsvc.sh"
    )

    workspace.write_devmyaml(
        services={
            "failsvc": {
                "exec": ["/tmp/run-failsvc.sh"],
                "restart": "no",
            },
        },
    )
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        f"  {install_script}\n"
        "}\n"
    )

    sandbox = TartSandbox(name=sandbox_name)

    # failsvc exits 1 -> systemd marks it "failed" -> the start reports
    # the failure; the VM stays running.
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        capture_output=True, cwd=str(workspace.path), timeout=180,
    )
    assert r.returncode != 0, "devm start should report the failed service"
    assert "service failsvc failed" in r.stderr.decode(), r.stderr.decode()[-2000:]

    current = sandbox.state()
    assert current == "running", (
        f"expected VM running despite startup failure; got {current!r}"
    )

    # devm treats a project whose start failed as not started, so the
    # guest is read with tart exec below.
    r = subprocess.run(
        [devm.path, "exec", "true"],
        cwd=str(workspace.path), capture_output=True, timeout=60,
    )
    assert r.returncode != 0, "devm exec ran in a project whose start failed"
    assert "not started — run `devm start`" in r.stderr.decode(), r.stderr.decode()

    wait_until(lambda: sandbox.exec("test", "-f", marker).ok,
               f"failsvc to write {marker}", interval=1.0)
    r = sandbox.exec("cat", marker)
    assert r.stdout.rstrip() == "STARTUP_FAILED", f"content mismatch: got {r.stdout!r}"

    r = sandbox.exec("rm", marker)
    assert r.ok, f"the guest user cannot remove failsvc's file: {r.stderr!r}"
