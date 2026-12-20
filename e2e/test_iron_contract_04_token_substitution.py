"""Pin: iron-proxy substitutes opaque tokens with real secret values.

The `secrets` transform in iron-proxy v0.45.0 intercepts outbound
requests, finds the opaque proxy_value token in configured headers, and
replaces it with the real secret sourced from an env var. The real value
NEVER appears in the YAML config on disk.

Shape pinned:
  transforms:
    - name: secrets
      config:
        secrets:
          - source:
              type: env
              var: DEVM_SECRET_FOO
            proxy_value: __DEVM_SECRET_FOO__
            match_headers: [Authorization]
            match_query: true
            rules:
              - host: "*"

The test:
1. Starts a loopback HTTP echo server that records the Authorization header.
2. Spawns iron-proxy configured with the secrets transform and the real
   value injected via env (DEVM_SECRET_FOO=real-secret-value).
3. Sends a request through the proxy's HTTP port with
   Authorization: Bearer __DEVM_SECRET_FOO__
4. Asserts the echo server received Authorization: Bearer real-secret-value
"""
import base64
import http.client
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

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
def test_token_substitution(tmp_path):
    received: dict[str, str | None] = {"authorization": None}

    class EchoHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            received["authorization"] = self.headers.get("Authorization")
            self.send_response(200)
            self.end_headers()

        def log_message(self, *args, **kwargs):
            pass  # suppress access log noise

    backend_port = free_ports(1)[0]
    backend = HTTPServer(("127.0.0.1", backend_port), EchoHandler)
    backend_thread = threading.Thread(target=backend.serve_forever, daemon=True)
    backend_thread.start()

    try:
        ca_cert, ca_key = _generate_ca(tmp_path)
        http_port, https_port = free_ports(2)

        # Token "__DEVM_SECRET_FOO__" in the request → env var DEVM_SECRET_FOO
        # → "real-secret-value" at the upstream.
        cfg = IronProxyConfig(
            http_listen=f"127.0.0.1:{http_port}",
            https_listen=f"127.0.0.1:{https_port}",
            ca_cert_path=str(ca_cert),
            ca_key_path=str(ca_key),
            allow_domains=["127.0.0.1"],
            secret_tokens={"__DEVM_SECRET_FOO__": "DEVM_SECRET_FOO"},
        )

        # Real secret value goes into the iron-proxy process's env only —
        # it never appears in the YAML config on disk.
        with spawn(cfg, env={"DEVM_SECRET_FOO": "real-secret-value"}):
            conn = http.client.HTTPConnection(
                "127.0.0.1", http_port, timeout=5
            )
            conn.request(
                "GET",
                f"http://127.0.0.1:{backend_port}/",
                headers={"Authorization": "Bearer __DEVM_SECRET_FOO__"},
            )
            resp = conn.getresponse()
            assert resp.status == 200, f"proxy returned {resp.status}"

        assert received["authorization"] == "Bearer real-secret-value", (
            f"expected substituted secret, got: {received['authorization']!r}"
        )
    finally:
        backend.shutdown()


@pytest.mark.contract
def test_query_param_substitution_and_path_left_alone(tmp_path):
    """Query values are substituted and re-encoded; paths are not touched."""
    received: dict[str, str | None] = {"path": None}

    class EchoHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            received["path"] = self.path
            self.send_response(200)
            self.end_headers()

        def log_message(self, *args, **kwargs):
            pass

    backend_port = free_ports(1)[0]
    backend = HTTPServer(("127.0.0.1", backend_port), EchoHandler)
    threading.Thread(target=backend.serve_forever, daemon=True).start()

    try:
        ca_cert, ca_key = _generate_ca(tmp_path)
        http_port, https_port = free_ports(2)

        cfg = IronProxyConfig(
            http_listen=f"127.0.0.1:{http_port}",
            https_listen=f"127.0.0.1:{https_port}",
            ca_cert_path=str(ca_cert),
            ca_key_path=str(ca_key),
            allow_domains=["127.0.0.1"],
            secret_tokens={"__DEVM_SECRET_FOO__": "DEVM_SECRET_FOO"},
        )

        # Value carries the URL-special characters a real credential can
        # contain — standard-alphabet base64 includes "/" and "+".
        secret = "a&b=c+d/e"
        with spawn(cfg, env={"DEVM_SECRET_FOO": secret}):
            conn = http.client.HTTPConnection("127.0.0.1", http_port, timeout=5)
            conn.request(
                "GET",
                f"http://127.0.0.1:{backend_port}"
                f"/api/__DEVM_SECRET_FOO__?token=__DEVM_SECRET_FOO__",
            )
            resp = conn.getresponse()
            assert resp.status == 200, f"proxy returned {resp.status}"

        path = received["path"]
        assert path is not None, "backend never received a request"

        # Query: substituted AND percent-encoded, so the value cannot
        # break out of its parameter.
        assert "token=a%26b%3Dc%2Bd%2Fe" in path, (
            f"query param not substituted+escaped, got: {path!r}"
        )

        # Path: deliberately untouched — the raw token reaches upstream.
        assert "/api/__DEVM_SECRET_FOO__" in path, (
            f"path must NOT be substituted (match_path is off), got: {path!r}"
        )
    finally:
        backend.shutdown()


@pytest.mark.contract
def test_basic_auth_blob_substitution(tmp_path):
    """The Basic-auth wire shape a guest git clone sends
    (CloneRepoInGuest's http.extraheader): a token inside
    `Basic base64("x-access-token:__DEVM_SECRET_*__")` is decoded,
    substituted and re-encoded before it reaches the upstream."""
    received: dict[str, str | None] = {"authorization": None}

    class EchoHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            received["authorization"] = self.headers.get("Authorization")
            self.send_response(200)
            self.end_headers()

        def log_message(self, *args, **kwargs):
            pass

    backend_port = free_ports(1)[0]
    backend = HTTPServer(("127.0.0.1", backend_port), EchoHandler)
    threading.Thread(target=backend.serve_forever, daemon=True).start()

    try:
        ca_cert, ca_key = _generate_ca(tmp_path)
        http_port, https_port = free_ports(2)
        cfg = IronProxyConfig(
            http_listen=f"127.0.0.1:{http_port}",
            https_listen=f"127.0.0.1:{https_port}",
            ca_cert_path=str(ca_cert),
            ca_key_path=str(ca_key),
            allow_domains=["127.0.0.1"],
            secret_tokens={"__DEVM_SECRET_REPO__": "DEVM_SECRET_REPO"},
        )
        client_blob = base64.b64encode(b"x-access-token:__DEVM_SECRET_REPO__").decode("ascii")
        expected_blob = base64.b64encode(b"x-access-token:real-repo-secret").decode("ascii")

        with spawn(cfg, env={"DEVM_SECRET_REPO": "real-repo-secret"}):
            conn = http.client.HTTPConnection("127.0.0.1", http_port, timeout=5)
            conn.request(
                "GET",
                f"http://127.0.0.1:{backend_port}/",
                headers={"Authorization": f"Basic {client_blob}"},
            )
            resp = conn.getresponse()
            assert resp.status == 200, f"proxy returned {resp.status}"

        assert received["authorization"] == f"Basic {expected_blob}", (
            "iron-proxy did not produce the expected Basic-auth blob at upstream; "
            f"got: {received['authorization']!r}"
        )
    finally:
        backend.shutdown()
