"""321: `devm reconcile` on a stopped VM (internal/skills/lifecycle.md,
"devm reconcile").

1. An egress change (a rotated secret) is pending for the next start:
   reconcile spawns no iron-proxy, takes no project IP and leaves the
   VM stopped; the next start applies the rotated secret.
2. A teardown change (docker.enabled) keeps the recreate prompt: with
   no terminal and no --yes it refuses and leaves the VM's disk alone;
   with --yes it recreates the VM and docker works.
3. A restart change (memory) is pending for the next start: no prompt,
   the VM stays stopped, and the start applies it.
4. A VM that never finished provisioning (its first start failed in
   the services stage) is recreated by the next start, so a disk
   change applies; reconcile says so and exits 0.
"""
from __future__ import annotations

import hashlib
import json
import subprocess

import pytest

from helpers.pool import book_address, state_file_path
from helpers.proxy import project_proxy_running
from helpers.tart import TartSandbox
from helpers.wait import wait_until

pytestmark = pytest.mark.devm

STOPPED_LINE = "Sandbox stopped; config changes will apply on next `devm start`."
MARKER = "/var/tmp/devm-e2e-recreate-marker"


def _start(devm, workspace, *, timeout: float = 300) -> subprocess.CompletedProcess:
    return subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=timeout,
    )


def _reconcile(devm, workspace, *args: str, timeout: float = 120) -> subprocess.CompletedProcess:
    # stdin is not a terminal: no --yes means a prompt is refused.
    return subprocess.run(
        [devm.path, "reconcile", *args], cwd=str(workspace.path),
        capture_output=True, timeout=timeout, stdin=subprocess.DEVNULL,
    )


def _baseline(project_id: str) -> dict:
    return json.loads(state_file_path(project_id).read_text())


def _tart_get(name: str) -> dict:
    r = subprocess.run(["tart", "get", name, "--format", "json"], capture_output=True, timeout=10)
    assert r.returncode == 0, r.stderr.decode()
    return json.loads(r.stdout.decode())


def _set_secret(devm, workspace, name: str, value: str) -> None:
    r = subprocess.run(
        [devm.path, "secret", "set", name], input=value.encode() + b"\n",
        capture_output=True, timeout=15, cwd=str(workspace.path),
    )
    assert r.returncode == 0, f"secret set failed:\n{r.stderr.decode()}"


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_reconcile_stopped_egress_change_is_pending(devm, workspace, sandbox_name):
    vm = TartSandbox(name=sandbox_name)
    secret_name = f"e2e_rot_{sandbox_name.replace('-', '_')}"
    _set_secret(devm, workspace, secret_name, "first-value")
    try:
        workspace.write_devmyaml(
            no_repo=True,
            network={"allow": [{"host": "api.github.com", "secrets": [secret_name]}]},
        )
        with workspace.devm_yaml_path.open("a") as f:
            f.write(f"env:\n  TOK: !secret {secret_name}\n")
        devm.approve()
        r = _start(devm, workspace)
        assert r.returncode == 0, f"first start failed:\n{r.stderr.decode()}"

        devm.stop(timeout=60)
        assert vm.wait_state("stopped", timeout=60) == "stopped"
        assert not project_proxy_running(workspace.slug), "stop leaves no iron-proxy"

        _set_secret(devm, workspace, secret_name, "rotated-value")
        r = _reconcile(devm, workspace, "--json")
        out = r.stdout.decode()
        assert r.returncode == 0, f"rc={r.returncode} stdout={out!r} stderr={r.stderr.decode()!r}"
        body = json.loads(out)
        assert body["next_action"] == "start_required", body
        assert any(c["kind"].startswith("secret_") for c in body.get("pending", [])), body
        assert "applied_iron_proxy" not in body, body

        r = _reconcile(devm, workspace)
        text = r.stdout.decode()
        assert r.returncode == 0, text
        assert STOPPED_LINE in text, text
        assert "Recorded" not in text and "respawned" not in text, text

        assert not project_proxy_running(workspace.slug), "reconcile spawned an iron-proxy for a stopped VM"
        # The operator releases the address once its view of the host
        # reaches the reconcile's settle revision, which can land just
        # after the reconcile returns.
        wait_until(lambda: book_address(workspace.slug) is None,
                   "the address book released the stopped VM's address after reconcile", timeout=10)
        assert vm.state() == "stopped"

        r = _start(devm, workspace)
        assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"
        want = hashlib.sha256(b"rotated-value").hexdigest()
        assert _baseline(workspace.slug)["secret_hashes"][secret_name] == want, (
            "the start gave iron-proxy the rotated secret"
        )
        r = devm.reconcile(json_out=True, timeout=120)
        assert json.loads(r.stdout.decode())["next_action"] == "nothing_to_do"
    finally:
        devm.secret_delete(secret_name)


@pytest.mark.slow
@pytest.mark.timeout(1200)
def test_reconcile_stopped_teardown_change_prompts(devm, workspace, sandbox_name):
    vm = TartSandbox(name=sandbox_name)
    workspace.write_devmyaml(no_repo=True)
    devm.approve()
    r = _start(devm, workspace)
    assert r.returncode == 0, f"first start failed:\n{r.stderr.decode()}"
    assert vm.exec("sudo", "touch", MARKER).ok

    devm.stop(timeout=60)
    assert vm.wait_state("stopped", timeout=60) == "stopped"
    workspace.patch_devmyaml(docker={"enabled": True})
    devm.approve()

    r = _reconcile(devm, workspace)
    out, err = r.stdout.decode(), r.stderr.decode()
    assert r.returncode == 1, f"rc={r.returncode} stdout={out!r} stderr={err!r}"
    assert "pass --yes" in err, err
    assert "Sandbox stopped." in out and "require recreate" in out and "~ docker" in out, out
    assert vm.state() == "stopped", "a refused prompt leaves the VM as it was"

    r = _reconcile(devm, workspace, "--yes", timeout=900)
    assert r.returncode == 0, f"stdout={r.stdout.decode()!r} stderr={r.stderr.decode()!r}"
    assert vm.state() == "running"
    assert not vm.exec("test", "-e", MARKER).ok, "the VM was recreated: the marker on its old disk is gone"
    assert vm.exec("docker", "version").ok, "docker is installed on the recreated VM"
    r = devm.reconcile(json_out=True, timeout=120)
    assert json.loads(r.stdout.decode())["next_action"] == "nothing_to_do"


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_reconcile_stopped_restart_change_is_pending(devm, workspace, sandbox_name):
    vm = TartSandbox(name=sandbox_name)
    workspace.write_devmyaml(no_repo=True, memory="6G")
    devm.approve()
    r = _start(devm, workspace)
    assert r.returncode == 0, f"first start failed:\n{r.stderr.decode()}"

    devm.stop(timeout=60)
    assert vm.wait_state("stopped", timeout=60) == "stopped"
    workspace.patch_devmyaml(memory="8G")
    devm.approve()

    r = _reconcile(devm, workspace)
    out = r.stdout.decode()
    assert r.returncode == 0, f"rc={r.returncode} stdout={out!r} stderr={r.stderr.decode()!r}"
    assert STOPPED_LINE in out, out
    assert "will apply on next `devm start`" in out and "memory" in out, out
    assert "Restart sandbox?" not in out and "recreate" not in out, out
    assert vm.state() == "stopped"

    r = _start(devm, workspace)
    assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"
    assert _tart_get(sandbox_name)["Memory"] == 8192


@pytest.mark.slow
@pytest.mark.timeout(1200)
def test_unprovisioned_stopped_vm_is_recreated_by_start(devm, workspace, sandbox_name):
    vm = TartSandbox(name=sandbox_name)
    workspace.write_devmyaml(no_repo=True)
    workspace.add_systemd_service(
        name="broken", exec=["/bin/sh", "-c", "exit 1"], restart="no",
    )
    devm.approve()
    r = _start(devm, workspace, timeout=300)
    assert r.returncode != 0, "the services stage fails, keeping the VM unprovisioned"
    assert vm.state() == "running"
    assert not state_file_path(workspace.slug).exists(), "no baseline: provisioning never finished"
    # The guest claims it was provisioned: the daemon's baseline decides.
    # Provisioning makes /var/lib/devm only when it writes the marker.
    assert vm.exec("sudo", "mkdir", "-p", "/var/lib/devm").ok
    assert vm.exec("sudo", "touch", "/var/lib/devm/provisioned", MARKER).ok
    disk_before = _tart_get(sandbox_name)["Disk"]

    devm.stop(timeout=60)
    assert vm.wait_state("stopped", timeout=60) == "stopped"
    workspace.write_devmyaml(no_repo=True, disk=f"{disk_before + 8}G")
    devm.approve()

    r = _reconcile(devm, workspace, "--json")
    assert r.returncode == 0, f"stdout={r.stdout.decode()!r} stderr={r.stderr.decode()!r}"
    assert json.loads(r.stdout.decode())["next_action"] == "nothing_to_do"
    r = _reconcile(devm, workspace)
    assert r.returncode == 0 and STOPPED_LINE in r.stdout.decode(), r.stdout.decode()

    r = _start(devm, workspace)
    assert r.returncode == 0, f"start failed:\n{r.stderr.decode()}"
    assert _tart_get(sandbox_name)["Disk"] == disk_before + 8, "the start recreated the VM with the new disk"
    assert not vm.exec("test", "-e", MARKER).ok, "the old disk is gone"
    r = devm.reconcile(json_out=True, timeout=120)
    assert json.loads(r.stdout.decode())["next_action"] == "nothing_to_do"
