"""Pin: a bare "*" in allowlist domains matches every host — apex,
subdomain, arbitrary depth. Open mode relies on this.

The allow decision is read from iron-proxy's response: a denied host gets
403 with an empty body before any dial; an allowed `.invalid` host is
dialed, the dial fails, and iron-proxy answers 502 "bad gateway".
"""
import socket
import ssl
import subprocess

import pytest

from helpers.iron_proxy import IronProxyConfig, free_ports, spawn


def _generate_ca(tmp_path):
    ca_cert = tmp_path / "ca.crt"
    ca_key = tmp_path / "ca.key"
    subprocess.run(
        ["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
         "-keyout", str(ca_key), "-out", str(ca_cert), "-days", "1",
         "-subj", "/CN=test-ca",
         "-addext", "basicConstraints=critical,CA:TRUE",
         "-addext", "keyUsage=critical,keyCertSign,cRLSign,digitalSignature"],
        check=True, capture_output=True,
    )
    return ca_cert, ca_key


def _get_via_mitm(https_port: int, ca_cert, host: str) -> bytes:
    raw = socket.create_connection(("127.0.0.1", https_port), timeout=10)
    ctx = ssl.create_default_context(cafile=str(ca_cert))
    ctx.check_hostname = False
    tls = ctx.wrap_socket(raw, server_hostname=host)
    tls.sendall(f"GET / HTTP/1.1\r\nHost: {host}\r\nConnection: close\r\n\r\n".encode())
    resp = b""
    while True:
        chunk = tls.recv(4096)
        if not chunk:
            break
        resp += chunk
    tls.close()
    raw.close()
    return resp


@pytest.mark.contract
@pytest.mark.parametrize("host", ["example.invalid", "a.b.c.example.invalid"])
def test_star_allows_any_host(tmp_path, host):
    ca_cert, ca_key = _generate_ca(tmp_path)
    http_port, https_port = free_ports(2)
    cfg = IronProxyConfig(
        http_listen=f"127.0.0.1:{http_port}",
        https_listen=f"127.0.0.1:{https_port}",
        ca_cert_path=str(ca_cert),
        ca_key_path=str(ca_key),
        allow_domains=["*"],
    )
    with spawn(cfg):
        resp = _get_via_mitm(https_port, ca_cert, host)
        assert resp.startswith(b"HTTP/1.1 502 Bad Gateway\r\n"), (
            f"expected '*' to allow {host} (502 from the failed upstream "
            f"dial; 403 means denied): {resp!r}"
        )
