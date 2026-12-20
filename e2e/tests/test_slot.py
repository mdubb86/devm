"""Offline tests for helpers/slot.py: the e2e slot comes from
tools/e2e-slot (internal/identity, internal/host) under $HOME, a run of
it that goes wrong fails loudly, and log store names map to projects
exactly."""
from __future__ import annotations

import os
import pwd
import subprocess
import sys
import tempfile
from pathlib import Path

import pytest

from helpers import slot
from helpers.selftest_stubs import sandbox_home_env

pytestmark = pytest.mark.selftest

_GOOD = ("RUNTIME_DIR=/h/Library/Application Support/devm-e2e\n"
         "LOG_DIR=/h/Library/Logs/devm-e2e\n"
         "SECRETS_DIR=/h/s\n"
         "RECIPES_CACHE_DIR=/h/r\n"
         "FOLDER_RECORDS_DIR=/h/f\n"
         "ADDRESS_BOOK=/h/addresses.json\n"
         "JUMP_KEY_PRIV=/h/ssh/{project}.jump.priv\n"
         "JUMP_KEY_PUB=/h/ssh/{project}.jump.pub\n"
         "DAEMON_OUT_LOG=/h/o.log\n"
         "DAEMON_ERR_LOG=/h/e.log\n"
         "APPLY_IRON_PROXY_DELAY_HOOK=/h/hooks/d\n"
         "LAUNCHD_PLIST_DAEMON=/L/d.plist\n"
         "LAUNCHD_PLIST_HELPER=/L/h.plist\n"
         "LAUNCHD_TARGET_DAEMON=system/d\n"
         "RESOLVER_FILE=/etc/resolver/x\n"
         "HELPER_SOCKET=/var/run/h.sock\n"
         "HELPER_LOG_ROOT=/L/logs\n"
         "DAEMON_SOCKET=/h/devm.sock\n"
         "SSH_CONFIG=/h/ssh_config\n"
         'SSH_CONFIG_INCLUDE=Include "/h/ssh_config"\n'
         "SOFTNET_SOCK_DIR=/tmp/s\n"
         "LAUNCHD_LABEL_DAEMON=d\n"
         "LAUNCHD_LABEL_HELPER=h\n"
         "LAUNCHD_TARGET_HELPER=system/h\n"
         'RESOLVER_CONTENTS="nameserver 127.0.0.1\\nport 1\\n"\n'
         "DNS_BIND_ADDR=127.0.0.1:1\n"
         "TLD=x.test\n"
         "POOL_IPS=127.42.0.1 127.42.0.2\n"
         "GROUP=_g\n"
         "BROWSER_CA_NAME=g CA\n"
         "SYSTEM_KEYCHAIN=/L/k\n"
         "BASE_IMAGE=g-base\n"
         "PROXY_LOG_STORE=/h/Library/Logs/devm-e2e/store/{project}-proxy\n"
         "WATCHDOG_INTERVAL_SECONDS=60\n"
         "VM_SHUTDOWN_GRACE_SECONDS=45\n"
         "VM_SHUTDOWN_FAILED_PROBES=3\n")


def _fake_run(monkeypatch, returncode: int, stdout: str):
    done = subprocess.CompletedProcess(args=[], returncode=returncode, stdout=stdout,
                                       stderr="boom")
    monkeypatch.setattr(slot.subprocess, "run", lambda *a, **k: done)


def test_the_slot_is_the_e2e_identitys_under_home(tmp_path):
    code = ("from helpers import slot; print(slot.RUNTIME_DIR); print(slot.LOG_DIR); "
            "print(slot.project_log_store('e2e-x')); print(slot.SECRETS_DIR); "
            "print(slot.FOLDER_RECORDS_DIR); print(slot.jump_key_paths('e2e-x')[1]); "
            "print(slot.DAEMON_ERR_LOG); print(slot.APPLY_IRON_PROXY_DELAY_HOOK); "
            "print(slot.LAUNCHD_PLIST_DAEMON); print(slot.LAUNCHD_PLIST_HELPER); "
            "print(slot.LAUNCHD_TARGET_DAEMON); print(slot.RESOLVER_FILE); "
            "print(slot.HELPER_SOCKET); print(slot.SOFTNET_SOCK_DIR); "
            "print(slot.DAEMON_SOCKET); print(slot.SSH_CONFIG); print(slot.GROUP); "
            "print(slot.BASE_IMAGE); print(slot.POOL_IPS[0]); print(slot.RECIPES_CACHE_DIR); "
            "print(slot.ADDRESS_BOOK); print(slot.HELPER_LOG_ROOT)")
    r = subprocess.run([sys.executable, "-c", code], env=sandbox_home_env(tmp_path),
                       cwd=Path(__file__).resolve().parents[1], capture_output=True,
                       text=True, timeout=240, check=True)
    (runtime, logs, proxy_store, secrets, folders, jump_pub, daemon_err, hook,
     plist, helper_plist, target, resolver, helper_sock, softnet, sock, ssh_config,
     group, image, first_ip, recipes_cache, address_book,
     helper_log_root) = r.stdout.splitlines()
    rt = tmp_path / "Library" / "Application Support" / "devm-e2e"
    assert runtime == str(rt)
    assert logs == str(tmp_path / "Library" / "Logs" / "devm-e2e")
    assert proxy_store == str(tmp_path / "Library" / "Logs" / "devm-e2e" / "store" / "e2e-x-proxy")
    assert secrets == str(rt / "secrets")
    assert recipes_cache == str(rt / "recipes")
    assert folders == str(rt / "state" / "folders")
    assert address_book == str(rt / "addresses.json")
    assert jump_pub == str(rt / "ssh" / "e2e-x.jump.pub")
    assert hook == str(rt / "e2e-test-hooks" / "apply-iron-proxy-delay-ms")
    logs_dir = tmp_path / "Library" / "Logs"
    assert daemon_err == str(logs_dir / "com.devm.e2e.service.err.log")
    # Not under HOME: launchd and system paths.
    assert plist == "/Library/LaunchDaemons/com.devm.e2e.service.plist"
    assert helper_plist == "/Library/LaunchDaemons/com.devm.e2e.helper.plist"
    assert target == "system/com.devm.e2e.service"
    assert resolver == "/etc/resolver/e2e.test"
    assert helper_sock == "/var/run/devm-e2e-helper.sock"
    assert helper_log_root == "/Library/Logs/devm-e2e"
    assert softnet == f"/tmp/devm-e2e-softnet-{os.getuid()}"
    assert sock == str(rt / "devm.sock")
    assert ssh_config == str(rt / "ssh_config")
    assert (group, image, first_ip) == ("_devm-e2e", "devm-e2e-base", "127.42.0.21")


def test_reads_the_tools_values(monkeypatch):
    _fake_run(monkeypatch, 0, _GOOD)
    assert slot.read_slot()["PROXY_LOG_STORE"] == "/h/Library/Logs/devm-e2e/store/{project}-proxy"
    a = slot.attributes(slot.read_slot())
    assert a["LOG_STORE_ROOT"] == Path("/h/Library/Logs/devm-e2e/store")
    assert a["RESOLVER_CONTENTS"] == "nameserver 127.0.0.1\nport 1\n"
    assert (a["DNS_HOST"], a["DNS_PORT"]) == ("127.0.0.1", 1)
    assert a["POOL_IPS"] == ("127.42.0.1", "127.42.0.2")


def test_selftests_run_under_a_sandbox_home():
    """`just e2e-selftest` sets HOME and TMPDIR to temp dirs, so a selftest
    that forgets point_slot_at or a temp-dir override still lands outside
    the real e2e slot and the real temp dir."""
    real_home = Path(pwd.getpwuid(os.getuid()).pw_dir)
    assert not slot.RUNTIME_DIR.is_relative_to(real_home), slot.RUNTIME_DIR
    assert not slot.LOG_DIR.is_relative_to(real_home), slot.LOG_DIR
    real_tmp = os.path.realpath(subprocess.run(
        ["getconf", "DARWIN_USER_TEMP_DIR"], capture_output=True, text=True, check=True,
    ).stdout.strip())
    assert os.path.realpath(tempfile.gettempdir()) != real_tmp, tempfile.gettempdir()


@pytest.mark.parametrize(("returncode", "stdout", "match"), [
    (1, _GOOD, "exited 1"),
    (0, _GOOD + "EXTRA=x\n", "printed 'EXTRA=x'"),
    (0, _GOOD + "TLD=y.test\n", "printed 'TLD=y.test'"),
    (0, _GOOD.replace("TLD=x.test\n", ""), "printed no"),
    (0, _GOOD.replace("TLD=x.test", "TLD="), "printed 'TLD='"),
    (0, _GOOD.replace("PROXY_LOG_STORE=/h/", "PROXY_LOG_STORE="), "relative PROXY_LOG_STORE"),
    (0, _GOOD.replace("store/{project}-proxy", "{project}/proxy"),
     "PROXY_LOG_STORE without a {project} name"),
    (0, _GOOD.replace("LOG_DIR=/h/", "LOG_DIR="), "relative LOG_DIR"),
    (0, _GOOD.replace("JUMP_KEY_PUB=/h/ssh/{project}", "JUMP_KEY_PUB=/h/{project}/x"),
     "JUMP_KEY_PUB without a {project} name"),
])
def test_a_run_that_goes_wrong_raises(monkeypatch, returncode, stdout, match):
    _fake_run(monkeypatch, returncode, stdout)
    with pytest.raises(slot.SlotError, match=match):
        slot.read_slot()


@pytest.mark.parametrize(("name", "project"), [
    ("e2e-x-1a2b-proxy", "e2e-x-1a2b"),
    ("e2e-x-1a2b-peer-proxy", "e2e-x-1a2b-peer"),
    ("e2e-x-1a2b-proxy-proxy", "e2e-x-1a2b-proxy"),
    ("e2e-x-1a2b", None),
    ("e2e-x-1a2b-proxy.1", None),
    ("myproj-proxy", None),
    ("-proxy", None),
    ("daemon", None),
    ("mutagen", None),
])
def test_log_store_names_map_to_projects_exactly(name, project):
    assert slot.log_store_project(name) == project
    if project is not None:
        assert slot.project_log_store(project) == slot.LOG_STORE_ROOT / name


def test_the_binary_paths_are_the_justfiles():
    def evaluate(name: str) -> str:
        return subprocess.run(["just", "--evaluate", name], cwd=slot._REPO_ROOT,
                              capture_output=True, text=True, check=True).stdout
    assert str(slot.DEVM_E2E_BIN) == evaluate("DEVM_E2E_BIN")
    assert str(slot.DEVM_E2E_HELPER_BIN) == evaluate("DEVM_E2E_HELPER_BIN")
    assert slot.DEVM_E2E_HELPER_BIN.name == slot.DEVM_E2E_BIN.name + "-helper"


@pytest.mark.parametrize("unset", ["DEVM_E2E_BIN", "DEVM_E2E_HELPER_BIN"])
def test_a_binary_path_the_justfile_did_not_set_fails_loudly(tmp_path, unset):
    env = sandbox_home_env(tmp_path)
    env.pop(unset)
    r = subprocess.run([sys.executable, "-c", "from helpers import slot"], env=env,
                       cwd=Path(__file__).resolve().parents[1], capture_output=True,
                       text=True, timeout=240)
    assert r.returncode != 0
    assert f"{unset} is not set" in r.stderr
