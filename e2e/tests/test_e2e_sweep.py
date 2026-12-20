"""Offline tests for the e2e-slot VM sweep (e2e/scripts/sweep.sh): a VM the
sweep deletes takes its mutagen sessions with it, in the e2e slot's mutagen
daemon only.

`tart` and the slot's `mutagen` are stubs over a state dir; HOME is
tmp_path, so the e2e slot is under it.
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

# sessions.json: [{"id", "name"}]. A fail-terminate-<id> or fail-list file
# makes that call fail the way mutagen does.
_MUTAGEN = r'''#!/usr/bin/env python3
import json, os, sys
state = os.environ["STUB_STATE"]
f = os.path.join(state, "sessions.json")
sessions = json.load(open(f))
with open(os.path.join(state, "calls.log"), "a") as log:
    log.write("mutagen " + " ".join(sys.argv[1:2] + sys.argv[2:3]) + "\n")
with open(os.path.join(state, "mutagen-env.json"), "w") as e:
    json.dump({k: os.environ.get(k) for k in
               ("MUTAGEN_DATA_DIRECTORY", "MUTAGEN_SSH_PATH", "MUTAGEN_DISABLE_AUTOSTART")}, e)
if sys.argv[1:3] == ["sync", "list"]:
    if os.path.exists(os.path.join(state, "fail-list")):
        print("Error: unable to connect to daemon", file=sys.stderr)
        sys.exit(1)
    for s in sessions:
        print(s["id"], s["name"])
elif sys.argv[1:3] == ["sync", "terminate"]:
    sid = sys.argv[3]
    if os.path.exists(os.path.join(state, "fail-terminate-" + sid)):
        print("Error: unable to terminate session", file=sys.stderr)
        sys.exit(1)
    json.dump([s for s in sessions if s["id"] != sid], open(f, "w"))
else:
    sys.exit(f"mutagen stub: unexpected {sys.argv}")
'''

SESSIONS = [
    {"id": "s1", "name": "devm-e2e-foo-ab12-repo"},
    {"id": "s2", "name": "devm-e2e-foo-ab12-config-sync"},
    # Another project whose name extends e2e-foo-ab12: must survive.
    {"id": "s3", "name": "devm-e2e-foo-ab12cd-repo"},
    # A project whose VM is already gone: not this sweep's to touch.
    {"id": "s4", "name": "devm-e2e-gone-9999-repo"},
]


@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> Path:
    return warm_stub_dir(tmp_path_factory.mktemp("stubs"), {"tart": _TART, "mutagen": _MUTAGEN})


@pytest.fixture
def slot(tmp_path: Path, stubs: Path):
    rundir = tmp_path / "Library" / "Application Support" / "devm-e2e"
    (rundir / "bin").mkdir(parents=True)
    state = tmp_path / "state"
    state.mkdir()
    (rundir / "bin" / "mutagen").symlink_to(stubs / "mutagen")
    (state / "vms.json").write_text(json.dumps(["e2e-foo-ab12", "my-own-vm"]))
    (state / "sessions.json").write_text(json.dumps(SESSIONS))
    env = {**sandbox_home_env(tmp_path), "PATH": f"{stubs}:{os.environ['PATH']}",
           "STUB_STATE": str(state)}
    return rundir, state, env


def _sweep(env: dict, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(["bash", "-c", f'source "{SWEEP}"; {script}'],
                          env=env, capture_output=True, text=True, timeout=30)


def _session_names(state: Path) -> list[str]:
    return [s["name"] for s in json.loads((state / "sessions.json").read_text())]


def _calls(state: Path) -> list[str]:
    return (state / "calls.log").read_text().splitlines()


def test_reaping_a_vm_terminates_its_sessions_first(slot):
    rundir, state, env = slot
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode == 0, r.stderr
    assert _session_names(state) == ["devm-e2e-foo-ab12cd-repo", "devm-e2e-gone-9999-repo"]
    assert json.loads((state / "vms.json").read_text()) == ["my-own-vm"]
    calls = _calls(state)
    assert calls.index("mutagen sync terminate") < calls.index("tart delete e2e-foo-ab12")
    assert json.loads((state / "mutagen-env.json").read_text()) == {
        "MUTAGEN_DATA_DIRECTORY": str(rundir / "mutagen" / "data"),
        "MUTAGEN_SSH_PATH": str(rundir / "mutagen-ssh-dir"),
        "MUTAGEN_DISABLE_AUTOSTART": "1",
    }


def test_registry_sweep_terminates_a_sandboxs_sessions(slot, tmp_path):
    _, state, env = slot
    reg = tmp_path / "registry"
    reg.write_text("sandbox\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode == 0, r.stderr
    assert _session_names(state) == ["devm-e2e-foo-ab12cd-repo", "devm-e2e-gone-9999-repo"]
    assert json.loads((state / "vms.json").read_text()) == ["my-own-vm"]


def test_an_evidence_entry_is_not_swept_or_announced(slot, tmp_path):
    _, state, env = slot
    reg = tmp_path / "registry"
    reg.write_text("evidence\te2e-foo-ab12\n")
    r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "sweep_registry")
    assert r.returncode == 0, r.stderr
    assert r.stdout == "" and r.stderr == "", r.stdout + r.stderr
    assert json.loads((state / "vms.json").read_text()) == ["e2e-foo-ab12", "my-own-vm"]


def test_no_e2e_vm_touches_no_mutagen(slot):
    _, state, env = slot
    (state / "vms.json").write_text(json.dumps(["my-own-vm"]))
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode == 0, r.stderr
    assert not any(c.startswith("mutagen") for c in _calls(state))
    assert len(_session_names(state)) == len(SESSIONS)


def test_a_failed_list_fails_the_sweep(slot):
    _, state, env = slot
    (state / "fail-list").touch()
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode != 0
    assert "unable to connect to daemon" in r.stderr
    assert json.loads((state / "vms.json").read_text()) == ["my-own-vm"], \
        "the VM is still deleted"


def test_a_failed_terminate_fails_and_the_rest_still_go(slot):
    _, state, env = slot
    (state / "fail-terminate-s1").touch()
    r = _sweep(env, "reap_e2e_vms")
    assert r.returncode != 0
    assert "devm-e2e-foo-ab12-repo" in r.stderr
    assert _session_names(state) == ["devm-e2e-foo-ab12-repo", "devm-e2e-foo-ab12cd-repo",
                                     "devm-e2e-gone-9999-repo"]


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
