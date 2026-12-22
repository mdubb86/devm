"""146: a volume added while the VM is stopped is recorded by
`devm reconcile` and mounted by the next `devm start`.

Start without a volume, stop, add one to devm.yaml and approve it. A
reconcile of the stopped project applies nothing and reports the volume
as pending a start. The next start attaches the volume's disk image and
mounts it at the declared path, writable by devm.

If the reconcile fails: a volume change was not routed to the restart
bucket, or a stopped reconcile tried to apply it. If the path is not a
mount after the start: the start did not attach or mount the new image.
"""
from __future__ import annotations

import json
import subprocess

import pytest

from helpers import stop_and_wait_stopped

pytestmark = pytest.mark.devm

_PATH = "/home/devm/scratch"


def _start(devm, workspace, what: str) -> None:
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"{what} failed:\n{r.stderr.decode()}"


@pytest.mark.slow
@pytest.mark.timeout(1200)
def test_volume_added_while_stopped_mounted_on_next_start(devm, workspace, sandbox_name):
    workspace.write_devmyaml(no_repo=True)
    devm.approve()
    _start(devm, workspace, "first start")
    stop_and_wait_stopped(devm, sandbox_name, timeout=60)

    workspace.patch_devmyaml(volumes={"scratch": _PATH})
    devm.approve()

    rec = devm.reconcile(json_out=True, timeout=120)
    body = json.loads(rec.stdout.decode())
    assert body["sandbox_state"] == "stopped", body
    assert body["next_action"] == "start_required", body
    assert not body.get("applied"), body
    pending = [(c["kind"], c.get("key")) for c in body.get("pending") or []]
    assert pending == [("volume_change", "scratch")], body

    _start(devm, workspace, "start after adding the volume")

    r = subprocess.run(
        [devm.path, "exec", "bash", "-c",
         f"findmnt -n -o TARGET --target {_PATH} && whoami && touch {_PATH}/written && echo ok"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"probe of {_PATH} failed:\n{r.stderr.decode()}"
    assert r.stdout.decode().split() == [_PATH, "devm", "ok"], (
        f"{_PATH} is not its own mount writable by devm:\n{r.stdout.decode()}"
    )
