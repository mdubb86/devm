"""Contract pin: macOS `lo0` interface aliases + per-alias bind isolation.

The full per-project-IP design hinges on this working exactly the way we
assume — otherwise the whole model is dead in the water.

We validate:

1.  `sudo ifconfig lo0 alias 127.0.0.X up` succeeds and the address becomes
    bindable from an unprivileged user immediately.
2.  Two aliases (say 127.0.0.2 and 127.0.0.3) can each host their own
    listener on the SAME port simultaneously, and traffic sent to
    127.0.0.2:P reaches ONLY 127.0.0.2's listener (never bleeds to
    127.0.0.3's listener or vice versa).
3.  Removing an alias (`sudo ifconfig lo0 -alias 127.0.0.X`) makes the
    bind fail again with EADDRNOTAVAIL — proves cleanup actually undoes
    the setup, so uninstall paths can rely on it.
4.  Adding an alias that already exists is idempotent (does not error),
    so boot-time provisioning can run every boot.

Requires sudo: a `contract_system` pin, run with `just e2e-contract-system`.
Without a cached sudo timestamp it fails rather than prompting.

If ANY of these assertions fails, we cannot proceed with the per-project
IP model — pivot to picked host ports instead.
"""
from __future__ import annotations

import socket
import subprocess
import threading

import pytest

from helpers.macos_system import LO0_TEST_ALIASES, require_sudo, sudo

# High addresses in devm's 127.42/16 block, above both devm lo0 pools, so
# a live devm on this host keeps its allocations. The 127.42.0.0/24 range
# is essentially unclaimed by other software (Docker/Colima/OrbStack all
# route through their own virtual NICs; tutorial examples stay in
# 127.0.0.0/24).
TEST_IPS = list(LO0_TEST_ALIASES)
TEST_PORT = 54987  # arbitrary, ephemeral-range, unlikely to collide


def _add_alias(ip: str) -> subprocess.CompletedProcess:
    return sudo("/sbin/ifconfig", "lo0", "alias", ip, "up", timeout=10)


def _remove_alias(ip: str) -> subprocess.CompletedProcess:
    return sudo("/sbin/ifconfig", "lo0", "-alias", ip, timeout=10)


def _has_alias(ip: str) -> bool:
    out = subprocess.run(["/sbin/ifconfig", "lo0"], capture_output=True, text=True,
                         timeout=10, check=True).stdout
    return f"inet {ip} " in out


@pytest.fixture(autouse=True)
def _cleanup_aliases():
    """Remove the test aliases after every test, so a failure doesn't leak
    state into the next test; fail if one cannot be removed."""
    require_sudo()
    yield
    left = []
    for ip in TEST_IPS:
        if _has_alias(ip):
            removed = _remove_alias(ip)
            if _has_alias(ip):
                left.append(f"{ip}: {removed.stderr.strip()}")
    assert not left, f"could not remove lo0 aliases: {left}"


def _listen_and_echo(sock: socket.socket, marker: bytes, done: threading.Event) -> None:
    """Accept one connection, send marker, wait for the client to hang up,
    close. Set `done` when finished.

    The side that closes first holds the connection in TIME_WAIT. Letting
    the client close first leaves it on the client's ephemeral port; were
    the listener first, it would sit on TEST_PORT and the later tests'
    plain binds of it would fail with EADDRINUSE."""
    try:
        conn, _ = sock.accept()
        conn.settimeout(2.0)
        try:
            conn.sendall(marker)
            while conn.recv(64):
                pass
        finally:
            conn.close()
    finally:
        done.set()


@pytest.mark.contract_system
def test_lo0_alias_add_then_bind():
    """Section 1: `ifconfig lo0 alias 127.0.0.X up` succeeds and the
    address is immediately bindable."""
    ip = TEST_IPS[0]

    # Before: bind should fail (address doesn't exist yet).
    with socket.socket() as s:
        with pytest.raises(OSError) as excinfo:
            s.bind((ip, TEST_PORT))
        assert excinfo.value.errno == 49, (  # EADDRNOTAVAIL on macOS
            f"expected EADDRNOTAVAIL(49) before alias, got errno={excinfo.value.errno}"
        )

    # Add the alias.
    p = _add_alias(ip)
    assert p.returncode == 0, f"ifconfig alias add failed: {p.stderr}"

    # After: bind should succeed.
    with socket.socket() as s:
        s.bind((ip, TEST_PORT))  # will raise if fails; no assertion needed


@pytest.mark.contract_system
def test_lo0_two_aliases_same_port_isolated():
    """Section 2: Two aliases can each host a listener on the same port
    simultaneously, and traffic to alias A never bleeds to alias B."""
    for ip in TEST_IPS:
        p = _add_alias(ip)
        assert p.returncode == 0, f"alias {ip} add failed: {p.stderr}"

    # Bind a listener on each alias, same port.
    servers = {}
    dones = {}
    threads = []
    try:
        for ip in TEST_IPS:
            s = socket.socket()
            s.bind((ip, TEST_PORT))
            s.listen(1)
            servers[ip] = s
            dones[ip] = threading.Event()
            marker = ip.encode()  # each listener returns its own IP as its response
            t = threading.Thread(target=_listen_and_echo, args=(s, marker, dones[ip]))
            t.start()
            threads.append(t)

        # Connect to each alias in turn. Expect to receive the marker
        # matching that alias — NOT the other alias's marker.
        for ip in TEST_IPS:
            with socket.socket() as c:
                c.settimeout(2.0)
                c.connect((ip, TEST_PORT))
                got = c.recv(64)
                assert got == ip.encode(), (
                    f"traffic bled: connected to {ip}:{TEST_PORT}, "
                    f"expected marker {ip.encode()!r}, got {got!r}"
                )
    finally:
        for s in servers.values():
            s.close()
        for t in threads:
            t.join(timeout=1.0)


@pytest.mark.contract_system
def test_lo0_alias_remove_undoes_bindability():
    """Section 3: `ifconfig lo0 -alias 127.0.0.X` removes the address; a
    subsequent bind fails with EADDRNOTAVAIL again. Proves uninstall
    hygiene actually works."""
    ip = TEST_IPS[0]

    assert _add_alias(ip).returncode == 0
    with socket.socket() as s:
        s.bind((ip, TEST_PORT))  # sanity: bind works after add

    assert _remove_alias(ip).returncode == 0
    with socket.socket() as s:
        with pytest.raises(OSError) as excinfo:
            s.bind((ip, TEST_PORT))
        assert excinfo.value.errno == 49, (
            f"expected EADDRNOTAVAIL(49) after remove, got errno={excinfo.value.errno}"
        )


@pytest.mark.contract_system
def test_lo0_alias_add_is_idempotent():
    """Section 4: Adding an alias that already exists is a no-op success.
    Boot-time provisioning can safely re-run every boot."""
    ip = TEST_IPS[0]

    p1 = _add_alias(ip)
    assert p1.returncode == 0, f"first add failed: {p1.stderr}"

    p2 = _add_alias(ip)
    assert p2.returncode == 0, (
        f"second add (idempotency check) failed: {p2.stderr}"
    )

    # Bindability still works.
    with socket.socket() as s:
        s.bind((ip, TEST_PORT))
