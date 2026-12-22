"""161: a volume's files, with their owner and mode, survive a stop and
a teardown; its image directory is kept out of Time Machine.

The volume is a disk image on the Mac, attached at every start and
kept across teardown, so a file written in the guest is the same file
after either. The images live under <RuntimeDir>/<project>/volumes,
which devm excludes from Time Machine when it first creates it.

After the teardown the config gains a startup() that reads the file,
so the next start fails unless the volume is mounted before startup()
runs.

If this fails after the stop: the volume was not mounted again, or was
formatted again. After the teardown: teardown removed the image, the
start set it up again instead of mounting it, or startup() ran before
the volume was mounted.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers import stop_and_wait_stopped
from helpers.slot import RUNTIME_DIR

pytestmark = pytest.mark.devm

_FILE = "/home/devm/data/kept"


def _start(devm, workspace, what: str) -> None:
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"{what} failed:\n{r.stderr.decode()}"


def _file_state(devm, workspace) -> str:
    r = subprocess.run(
        [devm.path, "exec", "sudo", "bash", "-c", f"cat {_FILE} && stat -c '%u:%g %a' {_FILE}"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"read {_FILE} failed:\n{r.stderr.decode()}"
    return r.stdout.decode()


@pytest.mark.slow
@pytest.mark.timeout(1500)
def test_volume_survives_stop_and_teardown(devm, workspace, sandbox_name):
    workspace.write_devmyaml(no_repo=True, volumes={"data": "/home/devm/data"})
    devm.approve()
    _start(devm, workspace, "first start")

    r = subprocess.run(
        [devm.path, "exec", "sudo", "bash", "-c",
         f"echo kept > {_FILE} && chown 1000:1001 {_FILE} && chmod 0640 {_FILE}"],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"write {_FILE} failed:\n{r.stderr.decode()}"
    want = "kept\n1000:1001 640\n"
    assert _file_state(devm, workspace) == want

    volumes_dir = RUNTIME_DIR / workspace.vm_name / "volumes"
    r = subprocess.run(["tmutil", "isexcluded", str(volumes_dir)], capture_output=True, timeout=30)
    assert r.returncode == 0, r.stderr.decode()
    assert "[Excluded]" in r.stdout.decode(), (
        f"{volumes_dir} is not excluded from Time Machine:\n{r.stdout.decode()}"
    )

    stop_and_wait_stopped(devm, sandbox_name, timeout=60)
    _start(devm, workspace, "start after stop")
    assert _file_state(devm, workspace) == want, "the file changed across stop and start"

    devm.teardown(yes=True, timeout=120)
    workspace.write_devm_sh(f"startup() {{\n  test -f {_FILE}\n}}\n")
    devm.approve()
    _start(devm, workspace, "start after teardown")
    assert _file_state(devm, workspace) == want, "the file changed across teardown and start"
