"""Pin: iron-proxy mints leaf certs signed by the configured CA.

Iron-proxy v0.45.0 uses MITM architecture: when a client connects to
https_listen with TLS (SNI = target hostname), iron-proxy generates a
leaf certificate for that hostname signed by the configured CA.

This test verifies that:
1. A client that trusts ONLY the configured CA can verify the leaf cert.
2. The TLS handshake succeeds (proving our CA signed the leaf).

CA generation requires basicConstraints=CA:TRUE and keyCertSign in keyUsage
or iron-proxy will refuse to load the CA.

How the MITM works:
  - Connect to https_listen (the MITM port) with TLS, SNI = target hostname.
  - Iron-proxy presents a fresh leaf cert for that hostname, signed by
    the configured CA.
  - The TLS handshake validates against our CA (not the real upstream's CA).

The leaf is minted before iron-proxy makes any allow decision or upstream
dial, so the handshake alone is the whole pin: no allowlist entry and no
upstream are involved.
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
        [
            "openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes",
            "-keyout", str(ca_key), "-out", str(ca_cert),
            "-days", "1", "-subj", "/CN=devm-test-ca",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign,digitalSignature",
        ],
        check=True,
        capture_output=True,
    )
    return ca_cert, ca_key


@pytest.mark.contract
def test_leaf_cert_signed_by_ca(tmp_path):
    ca_cert, ca_key = _generate_ca(tmp_path)

    http_port, https_port = free_ports(2)
    cfg = IronProxyConfig(
        http_listen=f"127.0.0.1:{http_port}",
        https_listen=f"127.0.0.1:{https_port}",
        ca_cert_path=str(ca_cert),
        ca_key_path=str(ca_key),
        allow_domains=[],
    )

    with spawn(cfg):
        # Use a context that trusts ONLY our test CA. If iron-proxy minted
        # the leaf cert with a different CA the TLS handshake will fail.
        # Iron-proxy MITM: connect to https_listen with SNI = target hostname.
        raw = socket.create_connection(("127.0.0.1", https_port), timeout=10)
        ctx = ssl.create_default_context(cafile=str(ca_cert))
        ctx.check_hostname = False  # connecting to 127.0.0.1, not the target
        # This will raise ssl.SSLCertVerificationError if the leaf cert is not
        # signed by our CA — that's the pin we're asserting.
        tls = ctx.wrap_socket(raw, server_hostname="leaf.invalid")
        leaf = tls.getpeercert()
        tls.close()
        raw.close()

        # The leaf names the SNI host and is issued by our CA's subject.
        assert leaf["subjectAltName"] == (("DNS", "leaf.invalid"),), leaf
        assert leaf["issuer"] == ((("commonName", "devm-test-ca"),),), leaf
