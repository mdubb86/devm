"""Offline unit tests for helpers (no tart, no devm)."""
import json
import subprocess

import pytest
import yaml

from helpers import registry, slot
from helpers.devm import Devm, DevmError
from helpers.pool import pool_ip
from helpers.workspace import Workspace

pytestmark = pytest.mark.selftest


# --- registry ---

def test_registry_append_and_remove(tmp_path, monkeypatch):
    reg = tmp_path / "reg"
    monkeypatch.setenv("E2E_REGISTRY", str(reg))

    registry.append("sandbox", "e2e-foo-1234")
    registry.append("workspace", "/tmp/devm-e2e-foo-1234")
    registry.append("policy", "x.example.invalid")

    lines = reg.read_text().splitlines()
    assert "sandbox\te2e-foo-1234" in lines
    assert "workspace\t/tmp/devm-e2e-foo-1234" in lines
    assert "policy\tx.example.invalid" in lines

    registry.remove("sandbox", "e2e-foo-1234")
    remaining = reg.read_text().splitlines()
    assert "sandbox\te2e-foo-1234" not in remaining
    assert len(remaining) == 2


def test_registry_noop_when_env_unset(tmp_path, monkeypatch):
    monkeypatch.delenv("E2E_REGISTRY", raising=False)
    # Must not raise even though there's no registry file.
    registry.append("sandbox", "whatever")
    registry.remove("sandbox", "whatever")


# --- workspace ---

def test_workspace_write_minimal_devmyaml(tmp_path):
    ws = Workspace(tmp_path, slug="example", vm_name="e2e-example-1234")
    ws.write_devmyaml(no_repo=True)
    cfg = yaml.safe_load((tmp_path / "devm.yaml").read_text())
    assert cfg["project"]["name"] == "e2e-example-1234"
    assert "repo" not in cfg


def test_workspace_write_with_services_install(tmp_path):
    ws = Workspace(tmp_path, slug="x", vm_name="e2e-x-aaaa")
    ws.write_devmyaml(
        no_repo=True,
        services={"api": {"port": 8080}},
    )
    ws.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  touch /tmp/m\n"
        "}\n"
    )
    cfg = yaml.safe_load((tmp_path / "devm.yaml").read_text())
    assert cfg["services"]["api"]["port"] == 8080
    sh = (tmp_path / "devm.sh").read_text()
    assert "install() {" in sh
    assert "touch /tmp/m" in sh


def test_workspace_write_devm_sh_overwrites(tmp_path):
    ws = Workspace(tmp_path, slug="x", vm_name="e2e-x-aaaa")
    ws.write_devmyaml(no_repo=True)
    ws.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  touch /tmp/a\n"
        "}\n"
    )
    ws.write_devm_sh(
        "#!/usr/bin/env bash\n"
        "set -eo pipefail\n"
        "install() {\n"
        "  touch /tmp/b\n"
        "}\n"
    )
    sh = (tmp_path / "devm.sh").read_text()
    assert "touch /tmp/b" in sh
    assert "touch /tmp/a" not in sh


# --- devm ---

def test_devm_from_env_returns_bootstrapped_e2e_binary():
    assert Devm.from_env().path == str(slot.DEVM_E2E_BIN)


def test_devm_reconcile_invokes_subprocess(monkeypatch, tmp_path):
    binary = tmp_path / "devm"
    binary.write_text("")
    binary.chmod(0o755)
    captured: dict[str, list[str]] = {}
    fake = subprocess.CompletedProcess(args=[], returncode=0, stdout=b"OK", stderr=b"")

    def fake_run(args, **kw):
        captured["args"] = args
        return fake

    monkeypatch.setattr(subprocess, "run", fake_run)
    Devm(str(binary), cwd=str(tmp_path)).reconcile(yes=True)
    assert captured["args"] == [str(binary), "reconcile", "--yes"]


def test_devm_reconcile_raises_on_nonzero(monkeypatch, tmp_path):
    binary = tmp_path / "devm"
    binary.write_text("")
    binary.chmod(0o755)
    fake = subprocess.CompletedProcess(args=[], returncode=2, stdout=b"", stderr=b"boom")
    monkeypatch.setattr(subprocess, "run", lambda *a, **k: fake)
    try:
        Devm(str(binary), cwd=str(tmp_path)).reconcile()
    except DevmError as e:
        assert e.returncode == 2
        assert "boom" in str(e)
    else:
        raise AssertionError("expected DevmError")


def test_add_systemd_service_writes_block(tmp_path):
    from helpers.workspace import Workspace
    ws = Workspace(tmp_path, slug="hsmoke", vm_name="hsmoke-vm")
    ws.write_devmyaml(no_repo=True)
    ws.add_systemd_service("greeter", exec=["/usr/bin/echo", "hi"])
    import yaml
    cfg = yaml.safe_load(ws.devm_yaml_path.read_text())
    assert cfg["services"]["greeter"]["exec"] == ["/usr/bin/echo", "hi"]
    assert cfg["services"]["greeter"]["restart"] == "always"


def test_add_systemd_service_idempotent_last_wins(tmp_path):
    from helpers.workspace import Workspace
    ws = Workspace(tmp_path, slug="hsmoke", vm_name="hsmoke-vm")
    ws.write_devmyaml(no_repo=True)
    ws.add_systemd_service("svc", exec=["/bin/a"])
    ws.add_systemd_service("svc", exec=["/bin/b"], restart="no")
    import yaml
    cfg = yaml.safe_load(ws.devm_yaml_path.read_text())
    assert cfg["services"]["svc"]["exec"] == ["/bin/b"]
    assert cfg["services"]["svc"]["restart"] == "no"


# --- pool ---

def test_pool_ip_reads_the_address_book(tmp_path, monkeypatch):
    book = tmp_path / "addresses.json"
    monkeypatch.setattr(slot, "ADDRESS_BOOK", book)
    book.write_text(json.dumps({"my-project": "127.42.0.7"}))

    assert pool_ip("my-project") == "127.42.0.7"


def test_pool_ip_raises_when_the_book_holds_no_address(tmp_path, monkeypatch):
    book = tmp_path / "addresses.json"
    monkeypatch.setattr(slot, "ADDRESS_BOOK", book)
    book.write_text(json.dumps({"other-project": "127.42.0.7"}))
    try:
        pool_ip("missing-project")
    except RuntimeError as e:
        assert "missing-project" in str(e)
    else:
        raise AssertionError("expected RuntimeError")


# --- lifecycle ---

@pytest.fixture
def daemon_sock(monkeypatch):
    """A socket path short enough for AF_UNIX, standing in for the e2e
    daemon's socket."""
    import shutil
    import tempfile
    from helpers import lifecycle
    d = tempfile.mkdtemp(prefix="devm-selftest-", dir="/tmp")
    path = f"{d}/devm.sock"
    monkeypatch.setattr(lifecycle, "socket_path", lambda: path)
    yield path
    shutil.rmtree(d, ignore_errors=True)


def _serve_health(path: str, status: int):
    """Serve GET /health on the unix socket path with status, in a
    background thread; returns the server."""
    import http.server
    import socketserver
    import threading

    class Handler(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(status)
            self.end_headers()

        def log_message(self, *args):
            pass

    class Server(socketserver.UnixStreamServer):
        def get_request(self):
            conn, _ = super().get_request()
            return conn, ("local", 0)

    srv = Server(path, Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv


def test_wait_e2e_daemon_serving_returns_once_health_answers(daemon_sock):
    from helpers.lifecycle import wait_e2e_daemon_serving
    srv = _serve_health(daemon_sock, 200)
    try:
        wait_e2e_daemon_serving(timeout=5)
    finally:
        srv.shutdown()
        srv.server_close()


def test_wait_e2e_daemon_serving_waits_out_a_missing_socket(daemon_sock):
    from helpers.lifecycle import wait_e2e_daemon_serving
    with pytest.raises(AssertionError, match="daemon serving"):
        wait_e2e_daemon_serving(timeout=0.5)


def test_wait_e2e_daemon_serving_waits_out_a_socket_nothing_listens_on(daemon_sock):
    import socket
    from helpers.lifecycle import wait_e2e_daemon_serving
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.bind(daemon_sock)  # bound, never listening: what a killed daemon leaves
    try:
        with pytest.raises(AssertionError, match="daemon serving"):
            wait_e2e_daemon_serving(timeout=0.5)
    finally:
        s.close()


def test_wait_e2e_daemon_serving_fails_on_an_unhealthy_answer(daemon_sock):
    from helpers.lifecycle import wait_e2e_daemon_serving
    srv = _serve_health(daemon_sock, 500)
    try:
        with pytest.raises(AssertionError, match="returned 500"):
            wait_e2e_daemon_serving(timeout=5)
    finally:
        srv.shutdown()
        srv.server_close()


class _FakeLaunchctl:
    """Stands in for subprocess.run in helpers.lifecycle: records each
    command, and answers `launchctl print` as still loaded for the first
    `loaded_for` calls, then as not found."""

    def __init__(self, loaded_for: int, print_stderr: bytes = b'Could not find service "x" in domain for system'):
        self.calls: list[list[str]] = []
        self.loaded_for = loaded_for
        self.print_stderr = print_stderr

    def __call__(self, args, **kwargs):
        self.calls.append(list(args))
        if args[:2] == ["launchctl", "print"]:
            if self.loaded_for > 0:
                self.loaded_for -= 1
                return subprocess.CompletedProcess(args, 0, b"", b"")
            return subprocess.CompletedProcess(args, 113, b"", self.print_stderr)
        return subprocess.CompletedProcess(args, 0, b"", b"")


def _stub_lifecycle(monkeypatch, fake):
    from helpers import lifecycle
    monkeypatch.setattr(lifecycle.subprocess, "run", fake)
    monkeypatch.setattr(lifecycle, "wait_e2e_daemon_serving", lambda timeout=30.0: None)
    return lifecycle


def test_restart_e2e_daemon_bootstraps_only_once_launchd_dropped_the_job(monkeypatch):
    fake = _FakeLaunchctl(loaded_for=3)
    lifecycle = _stub_lifecycle(monkeypatch, fake)
    lifecycle.restart_e2e_daemon(timeout=5)
    verbs = [c[2] if c[0] == "sudo" else c[1] for c in fake.calls]
    assert verbs[0] == "bootout"
    assert verbs[-1] == "bootstrap"
    assert verbs[1:-1] == ["print"] * 4, "bootstrap waits until print reports the job gone"


def test_restart_e2e_daemon_fails_when_launchd_keeps_the_job(monkeypatch):
    fake = _FakeLaunchctl(loaded_for=1 << 30)
    lifecycle = _stub_lifecycle(monkeypatch, fake)
    with pytest.raises(AssertionError, match="launchd removed"):
        lifecycle.restart_e2e_daemon(timeout=0.3)
    assert not any("bootstrap" in c for c in fake.calls)


def test_restart_e2e_daemon_fails_on_an_unexpected_print_error(monkeypatch):
    fake = _FakeLaunchctl(loaded_for=0, print_stderr=b"Operation not permitted")
    lifecycle = _stub_lifecycle(monkeypatch, fake)
    with pytest.raises(AssertionError, match="Operation not permitted"):
        lifecycle.restart_e2e_daemon(timeout=5)
