"""Crash-safe cleanup registry shared with the bash wrapper.

Each fixture appends to the registry BEFORE creating its resource so
the sweep in run.sh can clean up anything fixtures didn't get to
(pytest SIGKILL, wedged worker, etc.). Format: one line per
resource, "<kind>\\t<value>\\n". Kinds: sandbox, workspace, and
evidence: a project whose logs are kept on purpose (project_teardown.py),
which the sweep leaves alone; and leak: "leak\\t<what>\\t<value>", a
resource a fixture left behind, which run.sh reports as a leak of the run
(sweep.sh: sweep_registry) and so fails it.

remove() verifies the resource is actually gone before dropping the
registry entry. If a fixture says "I cleaned up" but the VM, workspace or
iron-proxy is still there, remove() records a leak entry, cleans it up
and checks the cleanup worked. A check that cannot run raises: it never
reads as "gone".
"""
import json
import os
import re
import shutil
import subprocess
import sys
import threading

from helpers.wait import wait_until

_lock = threading.Lock()  # serialises remove() within one process

# The bounds on each step of a forced delete. FORCED_DELETE_BOUND, their
# worst-case sum, sizes run.sh's grace for an interrupted test's cleanup
# (tests/test_suite_markers.py checks marker-args.sh against it).
TART_LIST_TIMEOUT = 10
SESSION_TERMINATE_TIMEOUT = 60
TART_STOP_TIMEOUT = 30
TART_DELETE_TIMEOUT = 15
PGREP_TIMEOUT = 5
PKILL_TIMEOUT = 5
IRON_PROXY_EXIT_TIMEOUT = 10
FORCED_DELETE_BOUND = (
    # VM: list, terminate its sessions, stop, delete, list again.
    2 * TART_LIST_TIMEOUT + SESSION_TERMINATE_TIMEOUT + TART_STOP_TIMEOUT + TART_DELETE_TIMEOUT
    # iron-proxy: find, signal, wait for it to go (its last poll may
    # start just before the deadline).
    + 2 * PGREP_TIMEOUT + PKILL_TIMEOUT + IRON_PROXY_EXIT_TIMEOUT
)


def _path() -> str | None:
    return os.environ.get("E2E_REGISTRY") or None


def append(kind: str, value: str) -> None:
    """Append a registry entry. No-op if E2E_REGISTRY is unset."""
    p = _path()
    if p is None:
        return
    # O_APPEND single-line writes are atomic across pytest-xdist workers.
    with open(p, "a", encoding="utf-8") as f:
        f.write(f"{kind}\t{value}\n")


def values(kind: str) -> list[str]:
    """Every registered value of `kind`; none if E2E_REGISTRY is unset."""
    p = _path()
    if p is None or not os.path.exists(p):
        return []
    with open(p, "r", encoding="utf-8") as f:
        lines = f.read().splitlines()
    prefix = f"{kind}\t"
    return [line[len(prefix):] for line in lines if line.startswith(prefix)]


def remove(kind: str, value: str) -> None:
    """Remove a registry entry after verifying the resource is gone.

    If the resource is still there, force-clean it and print a WARN —
    the fixture that appended this entry didn't actually tear down.
    Leaks like this are how our tart list ended up with 200+ orphans.
    """
    _verify_gone_or_force_clean(kind, value)

    p = _path()
    if p is None or not os.path.exists(p):
        return
    target = f"{kind}\t{value}"
    with _lock:
        with open(p, "r", encoding="utf-8") as f:
            lines = f.read().splitlines()
        kept = [line for line in lines if line.strip() and line != target]
        with open(p, "w", encoding="utf-8") as f:
            for line in kept:
                f.write(line + "\n")


def _verify_gone_or_force_clean(kind: str, value: str) -> None:
    if kind == "sandbox":
        _verify_sandbox_gone(value)
    elif kind == "workspace":
        _verify_workspace_gone(value)


def _verify_sandbox_gone(name: str) -> None:
    _verify_vm_gone(name)
    _verify_iron_proxy_gone(name)


class RegistryCheckError(RuntimeError):
    """A leftover check or its cleanup could not be completed."""


def _record_leak(what: str, value: str) -> None:
    """Record a resource a fixture left behind, for run.sh's leak report."""
    append("leak", f"{what}\t{value}")


def _tart_vm_names() -> set[str]:
    r = subprocess.run(["tart", "list", "--format=json"], capture_output=True, text=True, timeout=TART_LIST_TIMEOUT)
    if r.returncode != 0:
        raise RegistryCheckError(f"tart list failed (rc={r.returncode}): {r.stderr.strip()}")
    try:
        return {vm["Name"] for vm in json.loads(r.stdout)}
    except (ValueError, KeyError, TypeError) as e:
        raise RegistryCheckError(f"tart list printed unreadable JSON ({e}): {r.stdout[:200]!r}") from e


def _verify_vm_gone(name: str) -> None:
    if name not in _tart_vm_names():
        return
    sys.stderr.write(
        f"LEAK: registry.remove(sandbox={name!r}): VM still exists after "
        f"fixture teardown; deleting it. The test or a fixture that "
        f"appended this entry did not clean up.\n"
    )
    _record_leak("vm", name)
    terminate_err = _terminate_mutagen_sessions(name)
    stop = subprocess.run(["tart", "stop", name], capture_output=True, text=True, timeout=TART_STOP_TIMEOUT)
    delete = subprocess.run(["tart", "delete", name], capture_output=True, text=True, timeout=TART_DELETE_TIMEOUT)
    if name in _tart_vm_names():
        raise RegistryCheckError(
            f"registry.remove(sandbox={name!r}): VM still exists after its delete "
            f"(stop rc={stop.returncode}: {stop.stderr.strip()}; delete rc={delete.returncode}: {delete.stderr.strip()})"
        )
    if terminate_err is not None:
        raise RegistryCheckError(
            f"registry.remove(sandbox={name!r}): VM deleted, but its "
            f"mutagen sessions could not be terminated:\n{terminate_err}"
        )


_SWEEP = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                      "scripts", "sweep.sh")


def _terminate_mutagen_sessions(name: str) -> str | None:
    """End the project's mutagen sessions before its VM is force-deleted;
    otherwise they outlive the VM for good. Same code path as run.sh's
    sweep (sweep.sh: terminate_e2e_mutagen_sessions). Returns the sweep's
    error output on failure, None on success."""
    r = subprocess.run(
        ["bash", "-c", 'source "$1"; terminate_e2e_mutagen_sessions "$2"', "_", _SWEEP, name],
        capture_output=True, text=True, timeout=SESSION_TERMINATE_TIMEOUT,
    )
    return r.stderr if r.returncode != 0 else None


def _iron_proxy_pids(pattern: str) -> list[str]:
    r = subprocess.run(["pgrep", "-f", pattern], capture_output=True, text=True, timeout=PGREP_TIMEOUT)
    if r.returncode not in (0, 1):
        raise RegistryCheckError(f"pgrep failed (rc={r.returncode}): {r.stderr.strip()}")
    return [p for p in r.stdout.split() if p.strip().isdigit()]


def _verify_iron_proxy_gone(sandbox_name: str) -> None:
    """The sandbox name is the project name, which iron-proxy's -config
    path encodes as `<e2e runtime>/iron-proxy/<project>.yaml`. Stop any
    live iron-proxy for exactly that project, in the e2e slot only. This
    catches iron-proxies leaked by tests that skipped `devm teardown` —
    the VM sweep alone wouldn't touch them (iron-proxy is a Mac-side
    process, not a tart VM).
    """
    from helpers import slot  # read at call time: the selftests sandbox HOME

    # Argv the daemon writes (SpawnIronProxy), behind its setsid shim:
    #   .../iron-proxy -config <runtime>/iron-proxy/<project>.yaml
    # The runtime dir keeps the prod slot out; `.yaml` plus end-of-word
    # keep `foo` from matching `foo-peer`.
    pattern = (rf"iron-proxy -config {re.escape(str(slot.RUNTIME_DIR))}/iron-proxy/"
               rf"{re.escape(sandbox_name)}\.yaml( |$)")
    pids = _iron_proxy_pids(pattern)
    if not pids:
        return
    sys.stderr.write(
        f"LEAK: registry.remove(sandbox={sandbox_name!r}): iron-proxy still "
        f"running for project {sandbox_name!r} (pids={pids}); stopping it. The "
        f"test skipped `devm teardown` or `devm stop`; the sandbox_name "
        f"fixture only tracks VMs, not the iron-proxy child. Add a `finally: "
        f"subprocess.run([devm.path, 'teardown', '--yes'], ...)` to the test.\n"
    )
    _record_leak("proc", f"iron-proxy for {sandbox_name}")
    r = subprocess.run(["pkill", "-f", pattern], capture_output=True, text=True, timeout=PKILL_TIMEOUT)
    if r.returncode not in (0, 1):
        raise RegistryCheckError(f"pkill failed (rc={r.returncode}): {r.stderr.strip()}")
    try:
        wait_until(lambda: not _iron_proxy_pids(pattern),
                   f"iron-proxy for {sandbox_name!r} to exit after SIGTERM", timeout=IRON_PROXY_EXIT_TIMEOUT)
    except AssertionError as e:
        raise RegistryCheckError(f"registry.remove(sandbox={sandbox_name!r}): {e}") from e


def _verify_workspace_gone(path: str) -> None:
    if not os.path.exists(path):
        return
    sys.stderr.write(
        f"LEAK: registry.remove(workspace={path!r}): path still exists "
        f"after fixture teardown; removing it.\n"
    )
    _record_leak("tmp", path)
    shutil.rmtree(path)
    if os.path.exists(path):
        raise RegistryCheckError(f"registry.remove(workspace={path!r}): still present after rmtree")
