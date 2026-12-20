"""Pin: iron-proxy's DNS server listens on UDP only, never TCP.

devm picks the DNS port by asking the kernel for a free UDP port
(pickIronProxyPorts in internal/host/vm.go). That is enough only
while iron-proxy binds DNS on UDP alone: if it also bound TCP, a port
already held on TCP would make iron-proxy exit on its DNS bind.

The test holds a TCP listener on the DNS port for the whole run, then
asserts iron-proxy answers a UDP query there with dns.proxy_ip and logs
no fatal error. It goes red if iron-proxy starts binding DNS on TCP (the
held listener makes that bind fail) or stops answering on UDP.
"""
import socket
import struct
import subprocess
import time

import pytest

from helpers.iron_proxy import IronProxyConfig, free_ports, spawn

PROXY_IP = "192.0.2.1"


def _generate_ca(tmp_path):
    ca_cert = tmp_path / "ca.crt"
    ca_key = tmp_path / "ca.key"
    subprocess.run(
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(ca_key), "-out", str(ca_cert),
            "-days", "1", "-subj", "/CN=test-ca",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign",
        ],
        check=True,
        capture_output=True,
    )
    return ca_cert, ca_key


def _hold_tcp_on_udp_free_port() -> socket.socket:
    """A listening TCP socket on a port that is also free on UDP.

    A port held on UDP by another process would fail iron-proxy's DNS
    bind for a reason this test is not about, so such ports are skipped.
    """
    for _ in range(20):
        tcp = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        tcp.bind(("127.0.0.1", 0))
        tcp.listen()
        port = tcp.getsockname()[1]
        udp = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
        try:
            udp.bind(("127.0.0.1", port))
        except OSError:
            tcp.close()
            continue
        finally:
            udp.close()
        return tcp
    raise RuntimeError("no port free on UDP among 20 kernel-chosen TCP ports")


def _a_query(name: str, query_id: int) -> bytes:
    header = struct.pack("!HHHHHH", query_id, 0x0100, 1, 0, 0, 0)
    qname = b"".join(
        bytes([len(label)]) + label.encode() for label in name.split(".")
    ) + b"\x00"
    return header + qname + struct.pack("!HH", 1, 1)  # QTYPE A, QCLASS IN


def _query_udp(port: int, deadline: float) -> bytes:
    """Send an A query over UDP until answered; the DNS server starts in
    its own goroutine, so the first send can beat its bind."""
    query = _a_query("contract.invalid", 0x1D11)
    last_err: Exception | None = None
    while time.monotonic() < deadline:
        with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
            s.settimeout(0.5)
            try:
                s.sendto(query, ("127.0.0.1", port))
                reply, _ = s.recvfrom(512)
                return reply
            except OSError as e:
                last_err = e
        time.sleep(0.1)
    raise AssertionError(f"no UDP DNS answer on 127.0.0.1:{port}: {last_err!r}")


@pytest.mark.contract
def test_dns_answers_on_udp_while_tcp_port_is_taken(tmp_path):
    ca_cert, ca_key = _generate_ca(tmp_path)
    http_port, https_port = free_ports(2)
    held_tcp = _hold_tcp_on_udp_free_port()
    dns_port = held_tcp.getsockname()[1]
    cfg = IronProxyConfig(
        http_listen=f"127.0.0.1:{http_port}",
        https_listen=f"127.0.0.1:{https_port}",
        ca_cert_path=str(ca_cert),
        ca_key_path=str(ca_key),
        dns_enabled=True,
        dns_listen=f"127.0.0.1:{dns_port}",
        dns_proxy_ip=PROXY_IP,
    )

    try:
        with spawn(cfg) as proc:
            reply = _query_udp(dns_port, time.monotonic() + 5)
            proc.terminate()
            _, stderr = proc.communicate(timeout=5)
    finally:
        held_tcp.close()

    log = stderr.decode(errors="replace")
    query_id, _flags, _qd, ancount = struct.unpack("!HHHH", reply[:8])
    assert query_id == 0x1D11, reply
    assert ancount == 1, f"expected one A answer, got {ancount}: {reply!r}"
    # The single A record is the last thing in the reply: its RDATA.
    assert reply[-4:] == socket.inet_aton(PROXY_IP), reply
    assert "dns server starting" in log, log
    # A TCP DNS listener could not bind the held port and would end the
    # process with a fatal error.
    assert "fatal error" not in log, log
