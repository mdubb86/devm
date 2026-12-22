"""160: each repo is cloned into its own volume once, and its work
survives teardown.

A start clones every repo into its volume only while the volume is
empty. Teardown deletes the VM but keeps the volume images, so the
next start finds both repos as the guest left them: an uncommitted file
is still there, and a marker written inside `.git` proves the checkout
is the same one, not a fresh clone.

If this fails on the second start: repoClone cloned into a non-empty
volume (git refuses that), or the images were not attached in the same
order, or teardown removed them.

The guest has no copy of the config files in /home/devm; `devm run`,
install() and a function-form service all source the approved devm.sh
the provisioning bundle writes to /opt/devm.
"""
from __future__ import annotations

import subprocess

import pytest

from helpers.wait import wait_until

pytestmark = pytest.mark.devm


def _guest(devm, workspace, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        [devm.path, "exec", "bash", "-c", script],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )


def _start(devm, workspace, what: str) -> None:
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    assert r.returncode == 0, f"{what} failed:\n{r.stderr.decode()}"


@pytest.mark.slow
@pytest.mark.timeout(1500)
def test_repo_volume_cloned_once(devm, workspace):
    primary = f"/home/devm/{workspace.bare_repo_label()}"
    secondary = "/home/devm/lib"
    install_marker = "/home/devm/.devm-e2e-install-ran"
    service_marker = "/home/devm/.devm-e2e-service-ran"
    workspace.write_devmyaml(
        repos={
            "main": {"url": workspace.bare_repo_url(), "primary": True,
                     "commands": ["hello-from-approved"]},
            "lib": {"url": workspace.bare_repo_url(), "label": "lib"},
        },
        services={"marker": {"exec": "write-service-marker"}},
    )
    workspace.write_devm_sh(
        "install() {\n"
        f"  touch {install_marker}\n"
        "}\n"
        "write-service-marker() {\n"
        f"  touch {service_marker}\n"
        "  exec sleep infinity\n"
        "}\n"
        "hello-from-approved() {\n"
        '  echo "approved devm.sh ran"\n'
        "}\n"
    )
    devm.approve()
    _start(devm, workspace, "first start")

    r = _guest(devm, workspace, "test ! -e /home/devm/devm.yaml")
    assert r.returncode == 0, "the guest has a /home/devm/devm.yaml; config is not synced into the guest"
    r = _guest(devm, workspace, f"test -e {install_marker}")
    assert r.returncode == 0, "install() from the approved devm.sh did not run"
    wait_until(lambda: _guest(devm, workspace, f"test -e {service_marker}").returncode == 0,
               "the function-form service from the approved devm.sh to write its marker",
               interval=1.0)

    r = _guest(devm, workspace, f"cd {primary} && devm run hello-from-approved")
    assert r.returncode == 0, (
        f"devm run of a function in the approved devm.sh failed:\n"
        f"stdout={r.stdout.decode()!r} stderr={r.stderr.decode()!r}"
    )
    assert "approved devm.sh ran" in r.stdout.decode()

    for repo in (primary, secondary):
        r = _guest(devm, workspace, f"git -C {repo} rev-parse --verify 'HEAD^{{commit}}'")
        assert r.returncode == 0, f"{repo} is not a work tree with a HEAD:\n{r.stderr.decode()}"
        r = _guest(devm, workspace,
                   f"echo work > {repo}/uncommitted.txt && echo marker > {repo}/.git/devm-e2e-marker")
        assert r.returncode == 0, f"write into {repo} failed:\n{r.stderr.decode()}"

    devm.teardown(yes=True, timeout=120)
    _start(devm, workspace, "start after teardown")

    for repo in (primary, secondary):
        r = _guest(devm, workspace, f"cat {repo}/uncommitted.txt {repo}/.git/devm-e2e-marker")
        assert r.returncode == 0, (
            f"{repo} lost its work across teardown, or was cloned again:\n{r.stderr.decode()}"
        )
        assert r.stdout.decode().split() == ["work", "marker"]
        r = _guest(devm, workspace, f"git -C {repo} status --porcelain")
        assert r.returncode == 0, r.stderr.decode()
        assert "?? uncommitted.txt" in r.stdout.decode()
