"""Pin: the `ssh -G <alias>` output internal/schema/sshtargets.go parses.

ResolveSSHTargets runs `ssh -G <alias>` and splits each line on its first
space into a lowercase key and a value. It reads `hostname`, `user`,
`port`, `proxyjump`, `hostkeyalias` and `userknownhostsfile`. Observed on
OpenSSH 10.2p1 (macOS):

  - one `key value` pair per line (most keys lowercase, but not all:
    `canonicalizePermittedcnames`; devm lowercases keys itself);
  - an unset ProxyJump or HostKeyAlias prints no line at all;
  - UserKnownHostsFile prints space-separated paths with `~/` already
    expanded to the user's home; unset, it prints the default pair
    `~/.ssh/known_hosts ~/.ssh/known_hosts2` (expanded).

Hermetic: `-F <temp config>` makes ssh read only that file, never the
user's ~/.ssh/config or /etc/ssh/ssh_config.
"""
from __future__ import annotations

import os
import pwd
import subprocess
from pathlib import Path

import pytest

pytestmark = pytest.mark.contract

READ_KEYS = ("hostname", "user", "port", "proxyjump", "hostkeyalias", "userknownhostsfile")


def _ssh_g(config: Path, alias: str) -> dict[str, str]:
    r = subprocess.run(
        ["ssh", "-F", str(config), "-G", alias],
        capture_output=True, text=True, timeout=10, stdin=subprocess.DEVNULL,
    )
    assert r.returncode == 0, f"ssh -G {alias} exit={r.returncode} stderr={r.stderr!r}"
    # Same split as parseSSHGOutput: first space separates key from value,
    # key lowercased.
    kv: dict[str, str] = {}
    for line in r.stdout.splitlines():
        key, sep, value = line.partition(" ")
        assert sep and key, f"ssh -G line is not `key value`: {line!r}"
        kv[key.lower()] = value.strip()
    return kv


def _read(kv: dict[str, str]) -> dict[str, str]:
    return {k: kv[k] for k in READ_KEYS if k in kv}


def test_ssh_G_prints_the_fields_devm_reads(tmp_path: Path):
    home = pwd.getpwuid(os.getuid()).pw_dir
    kh_one = tmp_path / "kh_one"
    config = tmp_path / "ssh_config"
    config.write_text(
        "Host pinned\n"
        "  HostName target.example.invalid\n"
        "  User contractuser\n"
        "  Port 2222\n"
        "  HostKeyAlias contract-hka\n"
        f"  UserKnownHostsFile {kh_one} ~/kh_two\n"
        "Host jumped\n"
        "  HostName inner.example.invalid\n"
        "  User jumpuser\n"
        "  ProxyJump bastion.example.invalid\n"
    )

    assert _read(_ssh_g(config, "pinned")) == {
        "hostname": "target.example.invalid",
        "user": "contractuser",
        "port": "2222",
        "hostkeyalias": "contract-hka",
        "userknownhostsfile": f"{kh_one} {home}/kh_two",
    }
    assert _read(_ssh_g(config, "jumped")) == {
        "hostname": "inner.example.invalid",
        "user": "jumpuser",
        "port": "22",
        "proxyjump": "bastion.example.invalid",
        "userknownhostsfile": f"{home}/.ssh/known_hosts {home}/.ssh/known_hosts2",
    }
