"""Helpers for mutagen contract tests.

Each contract test spawns its own mutagen daemon on a fresh, temporary
DataDir so tests can't cross-contaminate state. The daemon is a child of
the pytest process — we start it via `mutagen daemon start` and stop it
via `mutagen daemon stop` inside a context manager. No devm daemon
involved; contract tests pin mutagen's own CLI behavior.

The binary path is `<repo>/bin/mutagen` (produced by `just fetch-mutagen`)
so contract tests don't depend on a devm-e2e bootstrap. This mirrors
`bin/iron-proxy` used by the iron-contract suite.
"""
from __future__ import annotations

import contextlib
import json
import os
import subprocess
from collections.abc import Iterator
from pathlib import Path

from helpers.wait import wait_until


def binary_path() -> Path:
    """Return the path to bin/mutagen, or raise if it hasn't been staged.

    Not tolerated: falling back to a system mutagen or a devm-installed
    one. Contract tests pin behavior of the SPECIFIC mutagen version devm
    embeds — running against a different version silently changes what's
    tested. `just fetch-mutagen` is the only supported source.
    """
    here = Path(__file__).resolve().parent.parent.parent  # repo root
    candidate = here / "bin" / "mutagen"
    if not candidate.exists():
        raise RuntimeError(
            f"mutagen binary not found at {candidate}. "
            f"Run `just fetch-mutagen` first — contract tests need a "
            f"repo-local mutagen, not the devm-installed one."
        )
    return candidate


def agents_bundle_path() -> Path:
    """Path to mutagen-agents.tar.gz staged next to bin/mutagen."""
    return binary_path().parent / "mutagen-agents.tar.gz"


def env_for(data_dir: Path) -> dict[str, str]:
    """Env dict that isolates a mutagen invocation to data_dir. Callers
    that need to override HOME or add other vars should merge on top."""
    return {**os.environ, "MUTAGEN_DATA_DIRECTORY": str(data_dir)}


def run(
    args: list[str],
    data_dir: Path,
    env: dict[str, str] | None = None,
    check: bool = True,
    timeout: float = 15.0,
) -> subprocess.CompletedProcess:
    """Run `mutagen <args>` against data_dir. Convenience wrapper around
    subprocess.run — passes MUTAGEN_DATA_DIRECTORY and defaults to
    check=True so a non-zero exit raises with captured stderr.

    `start_new_session=True` is REQUIRED for `daemon start` to actually
    spawn the daemon: mutagen fork/execs `mutagen daemon run` and detaches
    it into a new process group, and if the CLI itself doesn't already
    live in one, the detachment silently fails — daemon start returns 0
    but writes nothing to the DataDir. Every other subcommand is unaffected,
    but it's cheaper to set it uniformly than to remember which subcommand
    needs it.
    """
    proc_env = env_for(data_dir)
    if env:
        proc_env.update(env)
    return subprocess.run(
        [str(binary_path()), *args],
        capture_output=True,
        text=True,
        timeout=timeout,
        env=proc_env,
        check=check,
        start_new_session=True,
    )


def sync_list(data_dir: Path) -> list[dict]:
    """Return the full JSON payload of `mutagen sync list` — every field
    the template exposes. Contract tests use this to pin the exact field
    names and types in the JSON output (e.g. `status` vs `paused`)."""
    r = run(
        ["sync", "list", "--template", "{{json .}}"],
        data_dir=data_dir,
    )
    stdout = r.stdout.strip()
    return json.loads(stdout) if stdout else []


@contextlib.contextmanager
def short_data_dir() -> Iterator[Path]:
    """Yield an isolated MUTAGEN_DATA_DIRECTORY on a SHORT filesystem path.

    Unix domain sockets on macOS have a hard path-length ceiling of 104
    bytes (SUN_PATH). Mutagen's daemon binds `<DataDir>/daemon/daemon.sock`
    and silently fails to bind (daemon exits 0, socket never appears) if
    the full path overflows. Pytest's tmp_path lives under
    `/private/var/folders/…/pytest-of-<user>/pytest-N/<test-name>/`,
    which routinely exceeds 100 bytes before adding the daemon.sock leaf.

    Use `mkdtemp` under `/tmp` (`/private/tmp/`) directly so the base
    path is short enough that daemon.sock fits. Caller is responsible
    for cleanup on exit.
    """
    import shutil
    import tempfile
    d = Path(tempfile.mkdtemp(prefix="mut-contract-", dir="/tmp"))
    try:
        yield d
    finally:
        shutil.rmtree(d, ignore_errors=True)


@contextlib.contextmanager
def daemon(env: dict[str, str] | None = None) -> Iterator[Path]:
    """Yield a live mutagen daemon on a fresh, isolated, short-path DataDir.

    Starts the daemon via `mutagen daemon start` and stops it via
    `mutagen daemon stop` on exit — no matter what the test does. A stop
    that fails is an error, since it can leave a detached daemon running:
    raised if the body succeeded, added as a note to the body's exception
    otherwise. `env` is merged into the daemon's environment (e.g.
    MUTAGEN_SSH_PATH, which the daemon reads, not the CLI).
    """
    with short_data_dir() as data_dir:
        run(["daemon", "start"], data_dir=data_dir, env=env)
        # `daemon start` returns before the forked daemon child has bound
        # its socket; poll for daemon.lock so subsequent CLI calls don't
        # race the daemon's startup.
        lock = data_dir / "daemon" / "daemon.lock"
        try:
            wait_until(lock.exists, f"mutagen daemon never wrote {lock}")
            yield data_dir
        except BaseException as e:
            failed = _stop_daemon(data_dir)
            if failed:
                e.add_note(failed)
            raise
        failed = _stop_daemon(data_dir)
        if failed:
            raise RuntimeError(failed)


def _stop_daemon(data_dir: Path) -> str | None:
    """Run `mutagen daemon stop`; return what went wrong, or None."""
    try:
        stop = run(["daemon", "stop"], data_dir=data_dir, check=False, timeout=10)
    except subprocess.TimeoutExpired:
        return f"mutagen daemon stop for {data_dir} timed out after 10s"
    if stop.returncode != 0:
        return f"mutagen daemon stop for {data_dir} failed (rc={stop.returncode}): {stop.stderr.strip()}"
    return None
