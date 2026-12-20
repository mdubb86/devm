"""14: an `install()` edit re-runs only after teardown + start.

An approved devm.sh edit is a live script change: reconcile copies the
approved file to /opt/devm and nothing more
(internal/skills/lifecycle.md, "devm.sh and devm.me.sh edits"), and
`install()` is gated by the first-boot marker. A project's first
install creates `marker-a` (under /var/tmp, which survives a reboot;
/tmp is tmpfs); the user then edits `install` to create
`marker-b` instead and approves it.

What this pins:
  - First cold-start runs the declared install (marker-a present).
  - After the approved edit, `devm reconcile --yes` applies exactly
    the script change, live: the open user shell survives, the guest's
    /opt/devm/devm.sh is the edited file, marker-a is still there and
    marker-b is not (install() did not re-run).
  - `devm stop` + `devm start` reuses the disk and does not re-run
    install (marker-a present, marker-b absent).
  - `devm teardown` + `devm start` runs the NEW install on a fresh
    disk (marker-b present, marker-a absent).

What it doesn't cover (tested elsewhere):
  - The approve gate refusing an unapproved devm.sh edit ->
    test_devm_sh_approve_gate.
  - Reconcile prompt+yes UX for a recreate-bucket devm.yaml change ->
    test_09.
  - LIVE-bucket changes that don't recreate -> test_08, test_11,
    test_12, test_13.
"""
import json
import subprocess

import pytest

from helpers import COLD_START_TEST_TIMEOUT, Shell, stop_and_wait_stopped
from helpers.tart import TartSandbox

pytestmark = pytest.mark.devm


def _start(devm, workspace) -> None:
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path), capture_output=True, timeout=300,
    )
    assert r.returncode == 0, f"devm start failed:\n{r.stderr.decode()}"


def _markers(sandbox: TartSandbox) -> dict[str, bool]:
    out = {}
    for name in ("marker-a", "marker-b"):
        r = sandbox.exec_shell(f"test -e /var/tmp/{name} && echo yes || echo no")
        assert r.stdout.strip() in ("yes", "no"), f"probe {name} failed: {r.stdout!r} {r.stderr!r}"
        out[name] = r.stdout.strip() == "yes"
    return out


# Three cold starts: the first boot, the stop+start restart, and the
# post-teardown boot.
@pytest.mark.timeout(3 * COLD_START_TEST_TIMEOUT)
def test_install_change_reruns_only_after_teardown(workspace, devm, sandbox_name, phase):
    workspace.write_devmyaml()
    workspace.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  touch /var/tmp/marker-a\n"
        "}\n"
    )
    phase("setup")
    sandbox = TartSandbox(name=sandbox_name)

    # Cold start 1: install runs at create -> marker-a present.
    _start(devm, workspace)
    assert _markers(sandbox) == {"marker-a": True, "marker-b": False}
    phase("cold-start-1")

    with Shell(devm, cwd=str(workspace.path)) as sh:
        sh.expect_prompt(timeout=30)

        workspace.write_devm_sh(
            "#!/usr/bin/env bash\n"
            "set -eo pipefail\n"
            "install() {\n"
            "  touch /var/tmp/marker-b\n"
            "}\n"
        )
        devm.approve()

        r = devm.reconcile(yes=True, json_out=True, timeout=120)
        body = json.loads(r.stdout)
        assert body.get("next_action") == "applied", (
            f"an install() edit is a live script change; got {body}"
        )
        applied = [{"kind": c["kind"], "key": c.get("key")} for c in body.get("applied") or []]
        assert applied == [{"kind": "script_change", "key": "devm.sh"}], body
        assert not body.get("restart_required") and not body.get("recreate_required"), body

        # No recreate: the shell is alive, the guest has the edited
        # file, and the old install's state is all that's there.
        sh.run_check("echo still-here", expect_zero=True, timeout=15)
        sh.exit(timeout=30)
    r = sandbox.exec_shell("sudo cat /opt/devm/devm.sh")
    assert "marker-b" in r.stdout and "marker-a" not in r.stdout, (
        f"/opt/devm/devm.sh must be the approved edit: {r.stdout!r} {r.stderr!r}"
    )
    assert _markers(sandbox) == {"marker-a": True, "marker-b": False}
    phase("reconcile-live-script-change")

    # Restart reuses the disk; the first-boot marker skips install().
    stop_and_wait_stopped(devm, sandbox_name)
    _start(devm, workspace)
    assert _markers(sandbox) == {"marker-a": True, "marker-b": False}
    phase("restart")

    # Teardown wipes the disk; the next start is a first boot and runs
    # the edited install().
    devm.teardown(yes=True, timeout=120)
    _start(devm, workspace)
    assert _markers(sandbox) == {"marker-a": False, "marker-b": True}
    phase("teardown-start")

    # Anchor-alive: explicitly stop after verifying.
    stop_and_wait_stopped(devm, sandbox_name)
    phase("stop")
