"""163: a volume added to a running project's devm.yaml is applied by a
restart.

Start without a volume, then add one and approve it. `devm reconcile`
applies nothing live and reports the volume as needing a restart;
`devm reconcile --yes` restarts the VM, whose start attaches the
volume's disk image and mounts it at the declared path, writable by
devm.

If the first reconcile applies the volume or reports no restart: the
volume change is not in the restart bucket. If the path is not a mount
after the restart: the start did not attach or mount the new image.
"""
from __future__ import annotations

import json
import subprocess

import pytest

pytestmark = pytest.mark.devm

_PATH = "/home/devm/data"


@pytest.mark.slow
@pytest.mark.timeout(1200)
def test_volume_added_while_running_applied_by_restart(devm, workspace, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"first start failed:\n{r.stderr.decode()}"

    workspace.patch_devmyaml(volumes={"data": _PATH})
    devm.approve()

    # Not a terminal, so the reconcile asks instead of restarting.
    rec = subprocess.run(
        [devm.path, "reconcile", "--json"], cwd=str(workspace.path),
        stdin=subprocess.DEVNULL, capture_output=True, timeout=120,
    )
    body = json.loads(rec.stdout.decode())
    assert body["next_action"] == "needs_approval", body
    assert not body.get("applied"), body
    restart = [(c["kind"], c.get("key")) for c in (body.get("restart_required") or {}).get("changes", [])]
    assert restart == [("volume_change", "data")], body
    assert not body.get("recreate_required"), body

    rec = devm.reconcile(yes=True, timeout=600)
    assert rec.returncode == 0, f"reconcile --yes failed:\n{rec.stderr.decode()}"

    r = subprocess.run(
        [devm.path, "exec", "bash", "-c",
         f"findmnt -n -o TARGET --target {_PATH} && whoami && touch {_PATH}/written && echo ok"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"probe of {_PATH} failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().split() == [_PATH, "devm", "ok"], (
        f"{_PATH} is not its own mount writable by devm:\n{r.stdout.decode()}"
    )
