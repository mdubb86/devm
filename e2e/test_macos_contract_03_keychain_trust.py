"""Pin: the macOS System keychain behaviour devm's browser CA relies on.

- `security find-certificate -c <CN> /Library/Keychains/System.keychain`
  exits 44 when no certificate has that CN and 0 when one does; devm reads
  44 as "CA not installed" (internal/maccheck/cert_trust.go CheckCATrusted). No
  sudo: the System keychain is world-readable.
- A browser root made by devm's own code (internal/devmca
  LoadOrGenerateBrowser, emitted by its devmcafixture test helper), trusted
  with `security add-trusted-cert -d -r trustRoot` as `devm install` does
  (internal/installer/service.go: buildInstallScript), makes macOS accept
  a leaf under the TLD and reject, for violating the name constraints, a
  leaf for www.google.com and a leaf for an IP. Deleting the root takes
  that trust away again. So macOS is checked against the constraints
  exactly as devm encodes them.

The trust half needs sudo, and macOS asks someone at the screen to approve
the trust change, so it runs only under `just e2e-contract-system`.
The root's CN and work dir carry the devmcontract prefix the leftover sweep
knows. The root key never leaves the helper's own temp dir, and the root is
removed in a finally block.
"""
from __future__ import annotations

import hashlib
import os
import shutil
import ssl
import subprocess
from pathlib import Path

import pytest

from helpers.macos_system import make_workdir, require_sudo, sudo, unique_label

SYSTEM_KEYCHAIN = "/Library/Keychains/System.keychain"
TLD = "test"


def _find(cn: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["security", "find-certificate", "-c", cn, SYSTEM_KEYCHAIN],
        capture_output=True, text=True, timeout=10, stdin=subprocess.DEVNULL,
    )


@pytest.mark.contract
def test_find_certificate_exits_44_for_unknown_cn():
    missing = _find(unique_label())
    assert missing.returncode == 44, missing


_REPO_ROOT = Path(__file__).resolve().parents[1]


def _devmca_fixture(d: Path, name: str, dns: list[str], ips: list[str]) -> str:
    """Write devm's browser root for identity `name` and leaves signed with
    its key into d (root.crt, <leaf>.crt); return the root's CN."""
    env = {
        **os.environ,
        "DEVMCA_FIXTURE_OUT": str(d),
        "DEVMCA_FIXTURE_NAME": name,
        "DEVMCA_FIXTURE_TLD": TLD,
        "DEVMCA_FIXTURE_DNS_LEAVES": ",".join(dns),
        "DEVMCA_FIXTURE_IP_LEAVES": ",".join(ips),
    }
    r = subprocess.run(
        ["go", "test", "-tags", "devmcafixture", "-run", "^TestEmitBrowserFixture$",
         "-count=1", "./internal/devmca"],
        cwd=_REPO_ROOT, env=env, capture_output=True, text=True, timeout=240,
        stdin=subprocess.DEVNULL,
    )
    assert r.returncode == 0, r
    assert not list(d.glob("*.key")), "the root key must stay in the helper's temp dir"
    return (d / "root.cn").read_text()


def _verify(leaf: Path, root: Path, host: str) -> subprocess.CompletedProcess:
    # Trust comes from the system trust settings only: the root is passed
    # as a chain member (-c), never as an anchor (-r).
    return subprocess.run(
        ["security", "verify-cert", "-c", str(leaf), "-c", str(root),
         "-p", "ssl", "-n", host, "-L", "-v"],
        capture_output=True, text=True, timeout=30, stdin=subprocess.DEVNULL,
    )


def _sha1(cert: Path) -> str:
    der = ssl.PEM_cert_to_DER_cert(cert.read_text())
    return hashlib.sha1(der).hexdigest().upper()


def _admin_trusts(cn: str) -> bool:
    dump = subprocess.run(
        ["security", "dump-trust-settings", "-d"],
        capture_output=True, text=True, timeout=10, stdin=subprocess.DEVNULL,
    )
    if dump.returncode != 0:
        # The admin domain can hold no trust settings at all.
        assert "No Trust Settings were found" in dump.stderr, dump
        return False
    return any(line.split(": ", 1)[-1] == cn
               for line in dump.stdout.splitlines() if line.startswith("Cert "))


def _remove_root(cn: str, root: Path) -> None:
    """Remove whatever of the throwaway root got installed, each step on its
    own, then check that neither the certificate nor its trust setting is
    left; raise with every step's error."""
    errors: list[str] = []
    try:
        if _admin_trusts(cn):
            r = sudo("security", "remove-trusted-cert", "-d", str(root), timeout=60)
            if r.returncode != 0:
                errors.append(f"remove-trusted-cert: {r.stderr.strip()}")
    except Exception as e:
        errors.append(f"remove-trusted-cert: {e!r}")
    try:
        if _find(cn).returncode != 44:
            r = sudo("security", "delete-certificate", "-Z", _sha1(root), SYSTEM_KEYCHAIN)
            if r.returncode != 0:
                errors.append(f"delete-certificate: {r.stderr.strip()}")
    except Exception as e:
        errors.append(f"delete-certificate: {e!r}")
    try:
        if _admin_trusts(cn):
            errors.append("admin trust setting still present")
        if _find(cn).returncode != 44:
            errors.append(f"certificate still in {SYSTEM_KEYCHAIN}")
    except Exception as e:
        errors.append(f"final check: {e!r}")
    if errors:
        raise AssertionError(f"throwaway root {cn!r} not cleaned up: " + "; ".join(errors))


@pytest.mark.contract_system
# Leaves time to build the helper and for the person at the screen to
# approve the trust change.
@pytest.mark.timeout(540)
def test_name_constrained_root_trusted_only_for_its_tld():
    require_sudo()
    host = f"app.x.{TLD}"
    workdir = make_workdir()
    try:
        cn = _devmca_fixture(workdir, unique_label(), [host, "www.google.com"], ["127.0.0.1"])
        root = workdir / "root.crt"
        in_tld = workdir / f"{host}.crt"
        google = workdir / "www.google.com.crt"
        ip = workdir / "127.0.0.1.crt"

        before = _verify(in_tld, root, host)
        assert before.returncode != 0 and "[AnchorTrusted]" in before.stdout + before.stderr, before

        try:
            added = sudo("security", "add-trusted-cert", "-d", "-r", "trustRoot",
                         "-k", SYSTEM_KEYCHAIN, str(root), timeout=120)
            assert added.returncode == 0, added

            assert _find(cn).returncode == 0
            assert _admin_trusts(cn)

            trusted = _verify(in_tld, root, host)
            assert trusted.returncode == 0, trusted

            for leaf, name in ((google, "www.google.com"), (ip, "127.0.0.1")):
                refused = _verify(leaf, root, name)
                out = refused.stdout + refused.stderr
                assert refused.returncode != 0 and "[NameConstraints]" in out, refused
        finally:
            _remove_root(cn, root)

        after = _verify(in_tld, root, host)
        assert after.returncode != 0 and "[AnchorTrusted]" in after.stdout + after.stderr, after
    finally:
        shutil.rmtree(workdir)
