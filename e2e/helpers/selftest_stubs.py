"""Stub executables for the e2e selftests, written and run once per module.

macOS assesses every newly created executable on its first exec, and those
checks queue machine-wide: under load a fresh stub can take seconds to
start and blow the timeout of the call under test. So a module writes its
stubs once in a module-scoped fixture and runs each one there, with no
timeout, before any test uses them. Stubs take their per-test behaviour
from environment variables, never from being rewritten.
"""
from __future__ import annotations

import functools
import os
import subprocess
from pathlib import Path


def warm_stub_dir(directory: Path, stubs: dict[str, str]) -> Path:
    """Write each stub (name -> script) into directory, executable, and
    run it once. The first run's outcome is irrelevant: it is the exec
    that pays the assessment."""
    directory.mkdir(parents=True, exist_ok=True)
    for name, body in stubs.items():
        path = directory / name
        path.write_text(body)
        path.chmod(0o755)
        subprocess.run([str(path)], capture_output=True)
    return directory


@functools.cache
def _toolchain_caches() -> dict[str, str]:
    env = {}
    for var in ("GOCACHE", "GOMODCACHE", "GOPATH"):
        env[var] = subprocess.run(["go", "env", var], capture_output=True,
                                  text=True, check=True).stdout.strip()
    env["UV_CACHE_DIR"] = subprocess.run(["uv", "cache", "dir"], capture_output=True,
                                         text=True, check=True).stdout.strip()
    env["UV_PYTHON_INSTALL_DIR"] = subprocess.run(["uv", "python", "dir"], capture_output=True,
                                                  text=True, check=True).stdout.strip()
    return env


def sandbox_home_env(home: Path) -> dict[str, str]:
    """os.environ with HOME set to `home`, so the e2e slot paths
    (tools/e2e-slot, from internal/identity) resolve under it, keeping the
    real Go and uv caches so nothing is rebuilt or downloaded there. No
    E2E_REGISTRY: a test that wants one sets it."""
    env = {**os.environ, "HOME": str(home), **_toolchain_caches()}
    env.pop("E2E_REGISTRY", None)
    env.pop("E2E_RUN_SCOPE", None)
    return env


def point_slot_at(monkeypatch, home: Path) -> None:
    """Point helpers.slot at the e2e slot under `home`, as tools/e2e-slot
    prints it there, for the rest of the test."""
    from . import slot

    for name, value in slot.attributes(slot.read_slot(sandbox_home_env(home))).items():
        monkeypatch.setattr(slot, name, value)
