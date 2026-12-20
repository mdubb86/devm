"""Pin: macOS honours a two-label /etc/resolver file and its `port` line.

devm writes `/etc/resolver/<TLD>` with `nameserver 127.0.0.1` and
`port <p>` (internal/identity/identity.go:209-215); the e2e slot's TLD is
`e2e.test`, two labels, and must win over the prod slot's `test` file.
This pin writes `/etc/resolver/<random>.test` pointing at a Python UDP
stub on a free high port and checks that the system resolver
(`dscacheutil`) gets the stub's answer for a name under it.

Needs sudo to write /etc/resolver; the file is removed in a finally block.
"""
from __future__ import annotations

import socket
import struct
import subprocess
import threading
import time
from pathlib import Path

import pytest

from helpers.macos_system import require_sudo, sudo, unique_label

pytestmark = pytest.mark.contract_system

ANSWER = "10.9.8.7"


def _qname(packet: bytes) -> tuple[str, int]:
    """The question's name and the offset just past it."""
    labels, i = [], 12
    while packet[i]:
        n = packet[i]
        labels.append(packet[i + 1:i + 1 + n].decode())
        i += 1 + n
    return ".".join(labels), i + 1


def _serve(sock: socket.socket, seen: list[str], stop: threading.Event) -> None:
    sock.settimeout(0.2)
    while not stop.is_set():
        try:
            query, addr = sock.recvfrom(512)
        except TimeoutError:
            continue
        name, end = _qname(query)
        qtype, _ = struct.unpack("!HH", query[end:end + 4])
        seen.append(name)
        question = query[12:end + 4]
        answers = b""
        if qtype == 1:  # A
            answers = (struct.pack("!HHHIH", 0xC00C, 1, 1, 0, 4)
                       + socket.inet_aton(ANSWER))
        header = struct.pack("!HHHHHH", struct.unpack("!H", query[:2])[0],
                             0x8180, 1, 1 if answers else 0, 0, 0)
        sock.sendto(header + question + answers, addr)


def _resolver_loaded(domain: str, port: int) -> bool:
    dns = subprocess.run(["scutil", "--dns"], capture_output=True, text=True,
                         timeout=10, check=True).stdout
    for block in dns.split("\n\n"):
        fields = [line.strip() for line in block.splitlines()]
        if f"domain   : {domain}" in fields and f"port     : {port}" in fields:
            return True
    return False


def test_two_label_resolver_file_with_port(tmp_path: Path):
    require_sudo()
    resolver_dir = Path("/etc/resolver")
    assert resolver_dir.is_dir(), "/etc/resolver is missing; devm install creates it"
    domain = f"{unique_label()}.test"
    resolver_file = resolver_dir / domain

    stub = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    stub.bind(("127.0.0.1", 0))
    port = stub.getsockname()[1]
    seen: list[str] = []
    stop = threading.Event()
    server = threading.Thread(target=_serve, args=(stub, seen, stop), daemon=True)
    server.start()

    try:
        src = tmp_path / "resolver"
        src.write_text(f"nameserver 127.0.0.1\nport {port}\n")
        put = sudo("install", "-m", "644", str(src), str(resolver_file))
        assert put.returncode == 0, put

        # configd picks up /etc/resolver changes asynchronously; scutil
        # shows the resolver once the system has loaded it.
        deadline = time.monotonic() + 15
        while not _resolver_loaded(domain, port):
            assert time.monotonic() < deadline, f"{resolver_file} never showed in scutil --dns"
            time.sleep(0.2)

        name = f"a.{domain}"
        out = subprocess.run(["dscacheutil", "-q", "host", "-a", "name", name],
                             capture_output=True, text=True, timeout=15, check=True).stdout
        assert f"ip_address: {ANSWER}" in out.splitlines(), out
        assert name in seen, seen
    finally:
        stop.set()
        server.join(timeout=5)
        stub.close()
        removed = sudo("rm", "-f", str(resolver_file))
        assert removed.returncode == 0 and not resolver_file.exists(), (
            f"could not remove {resolver_file}: {removed.stderr!r}"
        )
