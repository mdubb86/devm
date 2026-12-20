"""Pin: iron-proxy refuses to dial an upstream inside `upstream_deny_cidrs`.

The iron contract tests rely on this for hermeticity: the helper's
`IronProxyConfig` denies every non-loopback range (`NON_LOOPBACK_CIDRS`),
so an allowed public host gets 502 instead of a real answer. A 502 alone
cannot tell the deny list apart from a failed lookup, so this test reads
iron-proxy's log for the deny itself.
"""
import http.client
import ipaddress
import re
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
            "-days", "1", "-subj", "/CN=test-ca",
            "-addext", "basicConstraints=critical,CA:TRUE",
            "-addext", "keyUsage=critical,keyCertSign,cRLSign,digitalSignature",
        ],
        check=True,
        capture_output=True,
    )
    return ca_cert, ca_key


@pytest.mark.contract
def test_public_ip_upstream_refused_by_deny_list(tmp_path):
    ca_cert, ca_key = _generate_ca(tmp_path)
    http_port, https_port = free_ports(2)
    cfg = IronProxyConfig(
        http_listen=f"127.0.0.1:{http_port}",
        https_listen=f"127.0.0.1:{https_port}",
        ca_cert_path=str(ca_cert),
        ca_key_path=str(ca_key),
        allow_domains=["1.1.1.1"],
    )

    with spawn(cfg) as proc:
        conn = http.client.HTTPConnection("127.0.0.1", http_port, timeout=10)
        conn.request("GET", "http://1.1.1.1/")
        resp = conn.getresponse()
        body = resp.read()
        proc.terminate()
        _, stderr = proc.communicate(timeout=5)

    log = stderr.decode(errors="replace")
    assert (resp.status, body) == (502, b"bad gateway\n"), (
        f"expected 502 from the refused dial, got {resp.status} {body!r}"
    )
    # Which configured range iron-proxy names depends on its order; any one
    # that holds the address proves the deny list refused the dial.
    denied = re.findall(r"denied by upstream_deny_cidrs: 1\.1\.1\.1 in ([0-9a-fA-F.:]+/[0-9]+)", log)
    assert denied, f"iron-proxy did not log the deny-list refusal; log:\n{log}"
    for cidr in denied:
        assert cidr in cfg.upstream_deny_cidrs, (cidr, cfg.upstream_deny_cidrs)
        assert ipaddress.ip_address("1.1.1.1") in ipaddress.ip_network(cidr), cidr
