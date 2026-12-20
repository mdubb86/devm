"""Port squat on the reconcile iron-proxy respawn's readiness check.

If another process holds one of iron-proxy's listen addresses when it
spawns, iron-proxy logs a fatal bind error and exits, while the squatter
still accepts connections on that address. The handler must not report
success on the strength of the squatter answering.

proveIronProxyReady (internal/host/ironproxy_clash.go) requires
the spawned process to stay running through the readiness check
(waitIronProxyReady, ironproxy_ready.go), so the exit fails the check.
The handler then stops the iron-proxy and probes its listen addresses:
the squatter's port is in use, so the request fails naming that
address. iron-proxy's exit handler sees the same clash and keeps the
supervisor from running it again.

Reproduction needs to land a squatter on the port between the handler
stopping the old iron-proxy and spawning the new one. A file-based delay hook
(`<runtime>/e2e-test-hooks/apply-iron-proxy-delay-ms`, read once per
apply-iron-proxy call, e2e-only via identity.Config.IsE2E()) widens
that window to something a test can reliably hit: pause right before
the spawn, bind the squatter mid-pause, let the spawn (and its losing
bind) proceed.

Sequence:
  1. devm.yaml declares `env.TEST_TOKEN: !secret TEST_TOKEN`; plant
     the secret's initial value.
  2. Cold-start (iron-proxy spawns holding the initial secret hash).
  3. Read iron-proxy's on-disk config for the HTTPS listen port.
  4. Arm the delay hook (3000ms).
  5. Rotate the secret's value. `devm reconcile --yes` now sees a
     KindSecretChange → BucketEgressRestart → apply-iron-proxy fires
     (secret rotations respawn iron-proxy; allowlist edits do not —
     those are BucketLive and skip this handler entirely).
  6. In the delay window a squatter thread polls until it wins the
     freed HTTPS port and holds it. iron-proxy's spawn then loses the
     bind race and exits.
  7. Assert reconcile FAILS with the port-clash error naming the
     squatted HTTPS address.
"""
from __future__ import annotations

import socket
import subprocess
import threading
import time

import pytest
import yaml

from helpers.slot import APPLY_IRON_PROXY_DELAY_HOOK, RUNTIME_DIR

pytestmark = pytest.mark.devm

_HOOK_PATH = APPLY_IRON_PROXY_DELAY_HOOK


def _iron_proxy_https_port(vm_name: str) -> int:
    """Read iron-proxy's on-disk config and return its HTTPS listen port."""
    cfg_path = RUNTIME_DIR / "iron-proxy" / f"{vm_name}.yaml"
    cfg = yaml.safe_load(cfg_path.read_text())
    https_listen = cfg["proxy"]["https_listen"]
    return int(https_listen.rsplit(":", 1)[1])


@pytest.mark.slow
@pytest.mark.timeout(900)
def test_iron_proxy_apply_port_squat(workspace, devm):
    # Plant the secret BEFORE cold-start so iron-proxy comes up with
    # its value already baked into the hash iron-proxy tracks.
    subprocess.run(
        [devm.path, "secret", "set", "TEST_TOKEN"],
        input=b"v1\n",
        cwd=str(workspace.path),
        capture_output=True, timeout=15, check=True,
    )

    # write_devmyaml's YAML dumper won't emit a `!secret` tag, so
    # hand-craft the file. Fixture guard needs github.com in allow
    # because we're not passing no_repo=True (secret reconcile needs a
    # cold-started, running project). Actually — no_repo=True is fine
    # too since apply-iron-proxy doesn't touch the repo.
    workspace.write_devmyaml(
        no_repo=True,
        env={"TEST_TOKEN": "placeholder"},
        network={
            "allow": [
                # `{host, secrets}` shape: iron-proxy is authorized to
                # substitute TEST_TOKEN's value into requests targeting
                # api.github.com. Env reference + host binding both need
                # to be present or schema validation refuses cold-start.
                {"host": "api.github.com", "secrets": ["TEST_TOKEN"]},
            ],
        },
    )
    # write_devmyaml uses safe_dump which can't emit `!secret` tags;
    # patch it in as raw YAML.
    raw = workspace.devm_yaml_path.read_text()
    raw = raw.replace("TEST_TOKEN: placeholder", "TEST_TOKEN: !secret TEST_TOKEN")
    workspace.devm_yaml_path.write_text(raw)

    devm.approve()
    start = subprocess.run(
        [devm.path, "start"],
        cwd=str(workspace.path),
        capture_output=True,
        timeout=600,
    )
    assert start.returncode == 0, (
        f"devm start failed:\nstderr={start.stderr.decode()!r}"
    )

    https_port = _iron_proxy_https_port(workspace.vm_name)

    # Arm the delay hook: apply-iron-proxy pauses 3s between the
    # stop-gate and the spawn, wide enough for the squatter thread
    # below to land its bind before iron-proxy's own spawn attempt.
    _HOOK_PATH.parent.mkdir(parents=True, exist_ok=True)
    _HOOK_PATH.write_text("3000")

    squatter: socket.socket | None = None
    squatter_error: list[BaseException] = []

    def _squat() -> None:
        """Poll until the port is free (iron-proxy released it in the
        stop-gate) then bind before the delay hook expires and spawn
        runs. Retries at 50ms intervals for up to 10s — apply-iron-proxy
        may take longer than a fixed sleep to reach its stop-gate under
        e2e load, so a fixed lead-time races unreliably.
        """
        nonlocal squatter
        deadline = time.monotonic() + 10.0
        while time.monotonic() < deadline:
            s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            try:
                s.bind(("127.0.0.1", https_port))
            except OSError:
                s.close()
                time.sleep(0.05)
                continue
            try:
                s.listen(1)
            except OSError as exc:
                s.close()
                squatter_error.append(exc)
                return
            squatter = s
            return
        squatter_error.append(TimeoutError(
            f"squatter never won port {https_port} within 10s — "
            f"apply-iron-proxy stop-gate never released it, or the "
            f"delay hook fired and spawn re-bound before poll"
        ))

    try:
        # Rotate the secret's on-disk value. reconcile will see a
        # KindSecretChange → BucketEgressRestart → apply-iron-proxy.
        # No devm.yaml edit; approve gate stays out of it.
        subprocess.run(
            [devm.path, "secret", "set", "TEST_TOKEN"],
            input=b"v2\n",
            cwd=str(workspace.path),
            capture_output=True, timeout=15, check=True,
        )

        squat_thread = threading.Thread(target=_squat, daemon=True)
        squat_thread.start()

        reconcile = subprocess.run(
            [devm.path, "reconcile", "--yes"],
            cwd=str(workspace.path),
            capture_output=True, timeout=120,
        )

        squat_thread.join(timeout=30)
        assert not squatter_error, f"squatter thread failed: {squatter_error}"
        assert squatter is not None, "squatter never bound the iron-proxy HTTPS port"

        stderr = reconcile.stderr.decode()
        assert reconcile.returncode != 0, (
            f"reconcile should have FAILED (squatter held iron-proxy's port); "
            f"got rc=0, stdout={reconcile.stdout.decode()!r}"
        )
        held = f"HTTPS listen 127.0.0.1:{https_port}/tcp is in use by another process"
        assert "iron-proxy exited after spawn" in stderr and held in stderr, (
            f"expected the apply-iron-proxy port-clash failure in stderr; got {stderr!r}"
        )
    finally:
        if squatter is not None:
            squatter.close()
        _HOOK_PATH.unlink(missing_ok=True)
        # workspace fixture's own finally does the guaranteed
        # `devm teardown --yes` once this
        # test returns — no need to duplicate it here.
