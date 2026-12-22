"""Offline tests for the e2e-slot VM sweep (e2e/scripts/sweep.sh): it
deletes e2e VMs only, and fails when tart cannot list or delete them.

`tart` is a stub over a state dir; HOME is tmp_path, so the e2e slot is
under it.
"""
from __future__ import annotations

import json
import os
import subprocess
from pathlib import Path

import pytest

from helpers.selftest_stubs import sandbox_home_env, warm_stub_dir

pytestmark = pytest.mark.selftest

SWEEP = Path(__file__).resolve().parents[1] / "scripts" / "sweep.sh"

# vms.json: [name]. `tart list` prints the table purge_e2e_leftovers reads.
# A fail-tart-list file makes the list fail; a stuck-<name> file makes
# that VM's delete fail and leave it.
_TART = r'''#!/usr/bin/env python3
import json, os, sys
state = os.environ["STUB_STATE"]
f = os.path.join(state, "vms.json")
vms = json.load(open(f))
with open(os.path.join(state, "calls.log"), "a") as log:
    log.write("tart " + " ".join(sys.argv[1:]) + "\n")
if sys.argv[1] == "list":
    if os.path.exists(os.path.join(state, "fail-tart-list")):
        print("Error: tart is broken", file=sys.stderr)
        sys.exit(1)
    print("Source Name Disk Size Accessed State")
    for v in vms:
        print(f"local {v} 50 20 now stopped")
elif sys.argv[1] == "stop":
    pass
elif sys.argv[1] == "delete":
    if os.path.exists(os.path.join(state, "stuck-" + sys.argv[2])):
        sys.exit(1)
    if sys.argv[2] in vms:
        vms.remove(sys.argv[2])
    json.dump(vms, open(f, "w"))
else:
    sys.exit(f"tart stub: unexpected {sys.argv}")
'''

@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> Path:
    return warm_stub_dir(tmp_path_factory.mktemp("stubs"), {"tart": _TART})


@pytest.fixture
def slot(tmp_path: Path, stubs: Path):
    rundir = tmp_path / "Library" / "Application Support" / "devm-e2e"
    (rundir / "bin").mkdir(parents=True)
    state = tmp_path / "state"
    state.mkdir()
    (state / "vms.json").write_text(json.dumps(["e2e-foo-ab12", "my-own-vm"]))
    env = {**sandbox_home_env(tmp_path), "PATH": f"{stubs}:{os.environ['PATH']}",
           "STUB_STATE": str(state)}
    return rundir, state, env


def _sweep(env: dict, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(["bash", "-c", f'source "{SWEEP}"; {script}'],
                          env=env, capture_output=True, text=True, timeout=30)


def _calls(state: Path) -> list[str]:
    return (state / "calls.log").read_text().splitlines()


def test_reaping_deletes_only_e2e_vms(slot):
    _, state, env = slot
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode == 0, r.stderr
    assert json.loads((state / "vms.json").read_text()) == ["my-own-vm"]
    assert "tart delete e2e-foo-ab12" in _calls(state)


def test_registry_sweep_deletes_a_sandboxs_vm(slot, tmp_path):
    _, state, env = slot
    reg = tmp_path / "registry"
    reg.write_text("sandbox\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode == 0, r.stderr
    assert json.loads((state / "vms.json").read_text()) == ["my-own-vm"]


def test_an_evidence_entry_is_not_swept_or_announced(slot, tmp_path):
    _, state, env = slot
    reg = tmp_path / "registry"
    reg.write_text("evidence\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode == 0, r.stderr
    assert r.stdout == "" and r.stderr == "", r.stdout + r.stderr
    assert json.loads((state / "vms.json").read_text()) == ["e2e-foo-ab12", "my-own-vm"]


def test_no_e2e_vm_deletes_nothing(slot):
    _, state, env = slot
    (state / "vms.json").write_text(json.dumps(["my-own-vm"]))
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode == 0, r.stderr
    assert not any(c.startswith("tart delete") for c in _calls(state))


def test_a_failed_tart_list_fails_the_reap_and_deletes_nothing(slot):
    _, state, env = slot
    (state / "fail-tart-list").touch()
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode != 0
    assert "tart list failed" in r.stderr
    assert "tart is broken" in r.stderr
    assert not any(c.startswith("tart delete") for c in _calls(state))


def test_a_vm_that_survives_its_delete_fails_the_reap(slot):
    _, state, env = slot
    (state / "stuck-e2e-foo-ab12").touch()
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode != 0
    assert "tart VM e2e-foo-ab12 is still present after its delete" in r.stderr


def test_registry_sweep_fails_when_tart_list_fails(slot, tmp_path):
    _, state, env = slot
    (state / "fail-tart-list").touch()
    reg = tmp_path / "registry"
    reg.write_text("sandbox\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode != 0
    assert "could not check for tart VM e2e-foo-ab12" in r.stderr


def test_registry_sweep_fails_when_a_sandbox_survives_its_delete(slot, tmp_path):
    _, state, env = slot
    (state / "stuck-e2e-foo-ab12").touch()
    reg = tmp_path / "registry"
    reg.write_text("sandbox\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode != 0
    assert "still present (or unknown) after its delete" in r.stderr


# A resource registry.remove found and cleaned is still this run's leak.
def test_a_registry_leak_entry_is_reported_as_a_leak(slot, tmp_path):
    _, state, env = slot
    (state / "vms.json").write_text(json.dumps(["my-own-vm"]))
    reg = tmp_path / "registry"
    reg.write_text("leak\tvm\te2e-left-ab12\nleak\tproc\tiron-proxy for e2e-left-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry && e2e_report_leaks")
    assert r.returncode != 0
    assert "run leaked 2 leftover(s)" in r.stderr
    assert "vm\te2e-left-ab12" in r.stderr
    assert "proc\tiron-proxy for e2e-left-ab12" in r.stderr
