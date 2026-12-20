"""softnet control-socket + $PATH lookup for e2e tests that boot a VM
directly via `tart run` (bypassing the daemon's own start's spawn
path entirely -- see e.g. test_91_gate_adopt_in_place.py's raw-boot
setup step, which reproduces the boot-integrity gate's locked/inert
shape by booting outside devm on purpose).

`tart run --net-softnet` resolves a binary literally named `softnet` on
the child process's $PATH and execs it; the daemon makes that resolve
to itself via a symlink at `<runtime_dir>/softnet-bin/softnet` (see
internal/host/softnet_paths.go: ensureSoftnetSymlink), and tells
the freshly-spawned softnet where to bind its control socket via
$SOFTNET_CONTROL_SOCK (internal/host/project_ops.go's startVM).
Both are deterministic functions of (runtime_dir, project_id) -- see
softnet_paths.go: SoftnetControlSock -- so a raw `tart run` invocation
from Python can reproduce them exactly.

This matters beyond just getting softnet to run at all: the already-
running e2e daemon repopulates its in-memory projectID -> control-sock
map (softnetState) from this SAME deterministic path whenever
a start adopts the VM in place (applyIronProxy -- see
project_ops.go's softnetState.put). If a raw `tart run` here binds
its control socket somewhere else, that repopulated map entry points at
nothing, and the start's provisioning window cannot open.
"""
from __future__ import annotations

import contextlib
import hashlib
import os
import tempfile
from pathlib import Path
from typing import Iterator

from . import slot


def softnet_bin_dir() -> str:
    """Directory containing the `softnet` symlink to the devm-e2e binary.
    Created by the daemon's own start (ensureSoftnetSymlink) the
    first time any project cold-starts this daemon lifetime -- callers
    that boot a VM raw only after an earlier cold-start already ran
    (test_91's pattern: cold-start, stop, THEN raw tart run) can rely on
    it already existing."""
    return str(slot.RUNTIME_DIR / "softnet-bin")


def softnet_control_sock(project_id: str) -> str:
    """Reproduce internal/host/softnet_paths.go's
    SoftnetControlSock(cfg, projectID): sha256(runtime_dir + "\\x00" +
    project_id), first 20 hex chars, in the e2e identity's softnet socket
    dir (slot.SOFTNET_SOCK_DIR)."""
    digest = hashlib.sha256(
        (str(slot.RUNTIME_DIR) + "\x00" + project_id).encode()
    ).hexdigest()[:20]
    return str(slot.SOFTNET_SOCK_DIR / f"{digest}.sock")


def env_with_softnet(project_id: str, base_env: dict | None = None) -> dict:
    """Return an env dict (starting from base_env or a copy of the
    current process env, mirroring vm.go's `env := os.Environ()` full-
    inheritance-then-augment approach) with softnet_bin_dir() prepended
    to $PATH and $SOFTNET_CONTROL_SOCK set to project_id's deterministic
    control socket -- the exact env a raw `tart run --net-softnet
    <project_id>` needs to reproduce what the daemon's own start
    would have set up."""
    env = dict(base_env) if base_env is not None else dict(os.environ)
    bin_dir = softnet_bin_dir()
    env["PATH"] = bin_dir + os.pathsep + env.get("PATH", "")
    env["SOFTNET_CONTROL_SOCK"] = softnet_control_sock(project_id)
    return env


_DEVM_E2E_BUILD = Path(__file__).resolve().parent.parent.parent / "bin" / "devm-e2e"


class SoftnetBinaryMissing(RuntimeError):
    """bin/devm-e2e, which contract tests run as softnet, has not been built."""


@contextlib.contextmanager
def contract_softnet_env() -> Iterator[dict]:
    """Yield an env dict under which `tart run --net-softnet` runs devm's
    production softnet from the repo build (`bin/devm-e2e`), with no
    daemon involved.

    Contract tests use this instead of env_with_softnet(): they need no
    installed daemon, and leave SOFTNET_CONTROL_SOCK unset -- softnet then
    runs without a control socket and stays on its default egress
    policy, PolicyLocked (the guest reaches no outside host).

    The yielded env is a copy of os.environ with a fresh temp dir
    prepended to $PATH; that dir holds a `softnet` symlink to the
    absolute path of bin/devm-e2e. The dir is removed on exit, so keep
    the `with` block open for the whole life of every `tart run` started
    with this env. Raises SoftnetBinaryMissing if bin/devm-e2e is missing
    (`just build-e2e`).
    """
    if not _DEVM_E2E_BUILD.is_file():
        raise SoftnetBinaryMissing(
            f"{_DEVM_E2E_BUILD} not found -- run `just build-e2e` "
            f"(contract tests boot production softnet from it)"
        )
    with tempfile.TemporaryDirectory(prefix="devm-contract-softnet-") as d:
        os.symlink(_DEVM_E2E_BUILD, os.path.join(d, "softnet"))
        env = dict(os.environ)
        env["PATH"] = d + os.pathsep + env.get("PATH", "")
        yield env
