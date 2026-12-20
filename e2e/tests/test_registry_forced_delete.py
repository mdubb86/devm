"""Offline test: registry.remove's forced delete of a VM a test left
behind fails the test when the VM's mutagen sessions could not be
terminated, after the VM is deleted."""
from __future__ import annotations

import os
from pathlib import Path

import pytest

from helpers import registry
from helpers.selftest_stubs import sandbox_home_env, warm_stub_dir

pytestmark = pytest.mark.selftest

# Lists e2e-left-ab12 until its delete, which removes it unless a
# $TART_STATE/stuck file is present. $TART_STATE/list-fails makes list
# fail; list-garbage makes it print something that is not JSON.
_TART = r'''#!/bin/sh
echo "tart $*" >> "$TART_LOG"
case "$1" in
  list)
    [ -e "$TART_STATE/list-fails" ] && { echo "tart: broken" >&2; exit 1; }
    [ -e "$TART_STATE/list-garbage" ] && { echo "not json"; exit 0; }
    if [ -e "$TART_STATE/deleted" ]; then echo '[]'; else echo '[{"Name": "e2e-left-ab12"}]'; fi ;;
  delete) [ -e "$TART_STATE/stuck" ] && exit 1; touch "$TART_STATE/deleted" ;;
esac
exit 0
'''


@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> Path:
    return warm_stub_dir(tmp_path_factory.mktemp("stubs"), {"tart": _TART})


def test_forced_delete_raises_when_sessions_survive(tmp_path, monkeypatch, stubs):
    log = tmp_path / "tart.log"
    monkeypatch.setenv("PATH", f"{stubs}:{os.environ['PATH']}")
    monkeypatch.setenv("TART_LOG", str(log))
    monkeypatch.setenv("TART_STATE", str(tmp_path))
    # An e2e slot with no mutagen in it: listing the sessions fails, the
    # way any terminate failure reports.
    for var, value in sandbox_home_env(tmp_path).items():
        monkeypatch.setenv(var, value)
    monkeypatch.delenv("E2E_REGISTRY", raising=False)

    survived = "mutagen sessions could not be terminated"
    with pytest.raises(RuntimeError, match=survived) as e:
        registry.remove("sandbox", "e2e-left-ab12")
    assert "mutagen sync list failed" in str(e.value)
    assert "tart delete e2e-left-ab12" in log.read_text().splitlines()


@pytest.fixture
def tart_env(tmp_path, monkeypatch, stubs):
    monkeypatch.setenv("PATH", f"{stubs}:{os.environ['PATH']}")
    monkeypatch.setenv("TART_LOG", str(tmp_path / "tart.log"))
    monkeypatch.setenv("TART_STATE", str(tmp_path))
    for var, value in sandbox_home_env(tmp_path).items():
        monkeypatch.setenv(var, value)
    monkeypatch.delenv("E2E_REGISTRY", raising=False)
    return tmp_path


@pytest.mark.parametrize("broken, says", [("list-fails", "tart list failed"),
                                          ("list-garbage", "unreadable JSON")])
def test_a_check_that_cannot_run_raises_not_gone(tart_env, broken, says):
    (tart_env / broken).touch()
    with pytest.raises(registry.RegistryCheckError, match=says):
        registry.remove("sandbox", "e2e-left-ab12")


def test_a_vm_that_survives_its_delete_raises(tart_env):
    (tart_env / "stuck").touch()
    with pytest.raises(registry.RegistryCheckError, match="still exists after its delete"):
        registry.remove("sandbox", "e2e-left-ab12")


def test_a_leaked_vm_is_recorded_as_a_leak(tart_env, monkeypatch):
    reg = tart_env / "registry"
    reg.write_text("sandbox\te2e-left-ab12\n")
    monkeypatch.setenv("E2E_REGISTRY", str(reg))
    with pytest.raises(registry.RegistryCheckError):  # no mutagen in the sandbox slot
        registry.remove("sandbox", "e2e-left-ab12")
    assert "leak\tvm\te2e-left-ab12" in reg.read_text().splitlines()


def test_a_leaked_workspace_is_recorded_and_removed(tart_env, monkeypatch):
    reg = tart_env / "registry"
    ws = tart_env / "ws"
    (ws / "sub").mkdir(parents=True)
    reg.write_text(f"workspace\t{ws}\n")
    monkeypatch.setenv("E2E_REGISTRY", str(reg))
    registry.remove("workspace", str(ws))
    assert not ws.exists()
    assert reg.read_text().splitlines() == [f"leak\ttmp\t{ws}"]
