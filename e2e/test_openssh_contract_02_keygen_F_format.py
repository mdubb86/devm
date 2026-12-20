"""Pin: the `ssh-keygen -F <key> -f <file>` behaviour devm's two callers
rely on.

- CheckKnownHosts (internal/schema/sshtargets.go) reads only the exit
  status: 0 means the file trusts the lookup key (HostKeyAlias, else
  HostName), anything else means try the next file.
- The guest's known_hosts (internal/host/sshjump_bundle.go) is built
  from stdout: lines starting with `#` are skipped, and every other
  non-blank line is a known_hosts entry (hosts field, then key type and
  blob) whose hosts field is rewritten to the lookup key.

Observed on OpenSSH 10.2p1 (macOS):

  - a plain entry for the key: exit 0; stdout is `#` comment lines plus
    the entry, verbatim;
  - a hashed entry (`ssh-keygen -H`) for the key: exit 0; the entry line
    keeps its hashed hosts field (`|1|...`) and the key;
  - no entry: exit 1, empty stdout;
  - missing file: non-zero exit (255), so a missing file counts as "no
    entry here" rather than stopping the search;
  - an entry written for a non-default port (`[host]:2222`) does NOT
    match a lookup of the bare `host`; only `[host]:2222` matches it.

Hermetic: a temp known_hosts and a throwaway host key.
"""
from __future__ import annotations

import subprocess
from pathlib import Path

import pytest

pytestmark = pytest.mark.contract


def _keygen_F(key: str, file: Path) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["ssh-keygen", "-F", key, "-f", str(file)],
        capture_output=True, text=True, timeout=10, stdin=subprocess.DEVNULL,
    )


def _entries(stdout: str) -> list[str]:
    """The lines sshjump_bundle.go keeps: non-blank, not `#`."""
    return [ln.strip() for ln in stdout.splitlines()
            if ln.strip() and not ln.strip().startswith("#")]


@pytest.fixture
def host_pub(tmp_path: Path) -> str:
    keyfile = tmp_path / "hostkey"
    subprocess.run(
        ["ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", str(keyfile)],
        check=True, timeout=10, stdin=subprocess.DEVNULL,
    )
    keytype, blob = keyfile.with_suffix(".pub").read_text().split()[:2]
    return f"{keytype} {blob}"


def test_keygen_F_exit_status_reports_a_match(tmp_path: Path, host_pub: str):
    kh = tmp_path / "known_hosts"
    kh.write_text(f"contract-hka {host_pub}\n[ported.example.invalid]:2222 {host_pub}\n")

    found = _keygen_F("contract-hka", kh)
    assert found.returncode == 0, f"stderr={found.stderr!r}"
    assert _entries(found.stdout) == [f"contract-hka {host_pub}"], found.stdout

    missing = _keygen_F("absent.example.invalid", kh)
    assert missing.returncode == 1, f"stderr={missing.stderr!r}"
    assert missing.stdout == ""

    assert _keygen_F("ported.example.invalid", kh).returncode == 1
    assert _keygen_F("[ported.example.invalid]:2222", kh).returncode == 0

    assert _keygen_F("contract-hka", tmp_path / "no_such_file").returncode == 255


def test_keygen_F_matches_a_hashed_entry(tmp_path: Path, host_pub: str):
    kh = tmp_path / "known_hosts"
    kh.write_text(f"contract-hka {host_pub}\n")
    subprocess.run(
        ["ssh-keygen", "-H", "-f", str(kh)],
        check=True, capture_output=True, timeout=10, stdin=subprocess.DEVNULL,
    )
    assert "contract-hka" not in kh.read_text(), "ssh-keygen -H left the host name in clear"

    r = _keygen_F("contract-hka", kh)
    assert r.returncode == 0, f"stderr={r.stderr!r}"
    entries = _entries(r.stdout)
    assert len(entries) == 1, r.stdout
    hosts, key = entries[0].split(" ", 1)
    assert hosts.startswith("|1|") and key == host_pub, entries[0]
