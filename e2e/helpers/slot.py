"""Where the e2e identity keeps its files, how they are named, and its
launchd names, read once per process from tools/e2e-slot, which prints
each from the Go function the product itself uses. The slot's dirs and
logs hang off $HOME, so a selftest sandboxes them by running with HOME
set elsewhere (selftest_stubs.sandbox_home_env, point_slot_at).
"""
from __future__ import annotations

import json
import os
import re
import subprocess
from pathlib import Path

_REPO_ROOT = Path(__file__).resolve().parent.parent.parent
_KEYS = (
    "RUNTIME_DIR", "LOG_DIR", "SECRETS_DIR", "RECIPES_CACHE_DIR", "DAEMON_SOCKET", "FOLDER_RECORDS_DIR",
    "ADDRESS_BOOK",
    "JUMP_KEY_PRIV", "JUMP_KEY_PUB", "SSH_CONFIG", "SSH_CONFIG_INCLUDE",
    "DAEMON_OUT_LOG", "DAEMON_ERR_LOG", "APPLY_IRON_PROXY_DELAY_HOOK",
    "SOFTNET_SOCK_DIR", "LAUNCHD_LABEL_DAEMON", "LAUNCHD_LABEL_HELPER",
    "LAUNCHD_PLIST_DAEMON", "LAUNCHD_PLIST_HELPER", "LAUNCHD_TARGET_DAEMON",
    "LAUNCHD_TARGET_HELPER", "RESOLVER_FILE", "RESOLVER_CONTENTS", "HELPER_SOCKET",
    "HELPER_LOG_ROOT", "DNS_BIND_ADDR", "TLD", "POOL_IPS", "GROUP", "BROWSER_CA_NAME", "SYSTEM_KEYCHAIN",
    "BASE_IMAGE", "PROXY_LOG_STORE",
    "WATCHDOG_INTERVAL_SECONDS", "VM_SHUTDOWN_GRACE_SECONDS", "VM_SHUTDOWN_FAILED_PROBES",
)
_PATHS = (
    "RUNTIME_DIR", "LOG_DIR", "SECRETS_DIR", "RECIPES_CACHE_DIR", "DAEMON_SOCKET", "FOLDER_RECORDS_DIR",
    "ADDRESS_BOOK",
    "JUMP_KEY_PRIV", "JUMP_KEY_PUB", "SSH_CONFIG", "DAEMON_OUT_LOG", "DAEMON_ERR_LOG",
    "APPLY_IRON_PROXY_DELAY_HOOK", "SOFTNET_SOCK_DIR", "LAUNCHD_PLIST_DAEMON",
    "LAUNCHD_PLIST_HELPER", "RESOLVER_FILE", "HELPER_SOCKET", "HELPER_LOG_ROOT",
    "SYSTEM_KEYCHAIN", "PROXY_LOG_STORE",
)


class SlotError(RuntimeError):
    """tools/e2e-slot failed, or printed something other than its values."""


def read_slot(env: dict[str, str] | None = None) -> dict[str, str]:
    """Run tools/e2e-slot (with `env`, or this process's) and return its
    values."""
    r = subprocess.run(
        ["go", "run", "./tools/e2e-slot"],
        cwd=_REPO_ROOT, env=env, capture_output=True, text=True, timeout=120,
        check=False,
    )
    if r.returncode != 0:
        raise SlotError(f"go run ./tools/e2e-slot exited {r.returncode}:\n{r.stderr}")
    values: dict[str, str] = {}
    for line in r.stdout.splitlines():
        key, sep, value = line.partition("=")
        if not sep or key not in _KEYS or key in values or not value:
            raise SlotError(f"go run ./tools/e2e-slot printed {line!r}:\n{r.stdout}")
        values[key] = value
    missing = [k for k in _KEYS if k not in values]
    if missing:
        raise SlotError(f"go run ./tools/e2e-slot printed no {missing}:\n{r.stdout}")
    for key in ("JUMP_KEY_PRIV", "JUMP_KEY_PUB", "PROXY_LOG_STORE"):
        path = Path(values[key])
        if "{project}" not in path.name or "{project}" in str(path.parent):
            raise SlotError(
                f"go run ./tools/e2e-slot printed {key} without a {{project}} name"
            )
    for key in _PATHS:
        if not Path(values[key]).is_absolute():
            raise SlotError(
                f"go run ./tools/e2e-slot printed a relative {key}: {values[key]}"
            )
    return values


def attributes(values: dict[str, str]) -> dict[str, object]:
    """This module's attributes for a read_slot result."""
    return {
        "RUNTIME_DIR": Path(values["RUNTIME_DIR"]),
        "LOG_DIR": Path(values["LOG_DIR"]),
        "SECRETS_DIR": Path(values["SECRETS_DIR"]),
        "RECIPES_CACHE_DIR": Path(values["RECIPES_CACHE_DIR"]),
        "FOLDER_RECORDS_DIR": Path(values["FOLDER_RECORDS_DIR"]),
        "ADDRESS_BOOK": Path(values["ADDRESS_BOOK"]),
        "DAEMON_OUT_LOG": Path(values["DAEMON_OUT_LOG"]),
        "DAEMON_ERR_LOG": Path(values["DAEMON_ERR_LOG"]),
        "APPLY_IRON_PROXY_DELAY_HOOK": Path(values["APPLY_IRON_PROXY_DELAY_HOOK"]),
        "TEST_HOOKS_DIR": Path(values["APPLY_IRON_PROXY_DELAY_HOOK"]).parent,
        "LAUNCHD_PLIST_DAEMON": Path(values["LAUNCHD_PLIST_DAEMON"]),
        "LAUNCHD_PLIST_HELPER": Path(values["LAUNCHD_PLIST_HELPER"]),
        "LAUNCHD_TARGET_DAEMON": values["LAUNCHD_TARGET_DAEMON"],
        "RESOLVER_FILE": Path(values["RESOLVER_FILE"]),
        # Go-quoted by the tool; JSON reads the same escapes.
        "RESOLVER_CONTENTS": json.loads(values["RESOLVER_CONTENTS"]),
        "DAEMON_SOCKET": Path(values["DAEMON_SOCKET"]),
        "SSH_CONFIG": Path(values["SSH_CONFIG"]),
        "SSH_CONFIG_INCLUDE": values["SSH_CONFIG_INCLUDE"],
        "SOFTNET_SOCK_DIR": Path(values["SOFTNET_SOCK_DIR"]),
        "LAUNCHD_LABEL_DAEMON": values["LAUNCHD_LABEL_DAEMON"],
        "LAUNCHD_LABEL_HELPER": values["LAUNCHD_LABEL_HELPER"],
        "LAUNCHD_TARGET_HELPER": values["LAUNCHD_TARGET_HELPER"],
        "DNS_HOST": values["DNS_BIND_ADDR"].rpartition(":")[0],
        "DNS_PORT": int(values["DNS_BIND_ADDR"].rpartition(":")[2]),
        "TLD": values["TLD"],
        "POOL_IPS": tuple(values["POOL_IPS"].split()),
        "GROUP": values["GROUP"],
        "BROWSER_CA_NAME": values["BROWSER_CA_NAME"],
        "SYSTEM_KEYCHAIN": Path(values["SYSTEM_KEYCHAIN"]),
        "BASE_IMAGE": values["BASE_IMAGE"],
        "HELPER_SOCKET": Path(values["HELPER_SOCKET"]),
        "HELPER_LOG_ROOT": Path(values["HELPER_LOG_ROOT"]),
        "LOG_STORE_ROOT": Path(values["PROXY_LOG_STORE"]).parent,
        "JUMP_KEY_DIR": Path(values["JUMP_KEY_PRIV"]).parent,
        "_JUMP_KEY_PRIV": values["JUMP_KEY_PRIV"],
        "_JUMP_KEY_PUB": values["JUMP_KEY_PUB"],
        "_PROXY_LOG_STORE": values["PROXY_LOG_STORE"],
        "WATCHDOG_INTERVAL_SECONDS": int(values["WATCHDOG_INTERVAL_SECONDS"]),
        "VM_SHUTDOWN_GRACE_SECONDS": int(values["VM_SHUTDOWN_GRACE_SECONDS"]),
        "VM_SHUTDOWN_FAILED_PROBES": int(values["VM_SHUTDOWN_FAILED_PROBES"]),
    }


_A = attributes(read_slot())
RUNTIME_DIR: Path = _A["RUNTIME_DIR"]
LOG_DIR: Path = _A["LOG_DIR"]
SECRETS_DIR: Path = _A["SECRETS_DIR"]
# The daemon's recipes cache (recipes.db, recipes.lastcheck).
RECIPES_CACHE_DIR: Path = _A["RECIPES_CACHE_DIR"]
FOLDER_RECORDS_DIR: Path = _A["FOLDER_RECORDS_DIR"]
# The operator's address book: each project's pool address.
ADDRESS_BOOK: Path = _A["ADDRESS_BOOK"]
DAEMON_OUT_LOG: Path = _A["DAEMON_OUT_LOG"]
DAEMON_ERR_LOG: Path = _A["DAEMON_ERR_LOG"]
# The daemon's e2e-only delay hook and the dir it sits in
# (host.ApplyIronProxyDelayHook).
APPLY_IRON_PROXY_DELAY_HOOK: Path = _A["APPLY_IRON_PROXY_DELAY_HOOK"]
TEST_HOOKS_DIR: Path = _A["TEST_HOOKS_DIR"]
# The e2e identity's system-wide names: launchd plists, labels and
# targets, the resolver, the helper socket, DNS, the loopback pool, the
# group, the CA, the base image.
LAUNCHD_PLIST_DAEMON: Path = _A["LAUNCHD_PLIST_DAEMON"]
LAUNCHD_PLIST_HELPER: Path = _A["LAUNCHD_PLIST_HELPER"]
LAUNCHD_TARGET_DAEMON: str = _A["LAUNCHD_TARGET_DAEMON"]
RESOLVER_FILE: Path = _A["RESOLVER_FILE"]
HELPER_SOCKET: Path = _A["HELPER_SOCKET"]
# The root helper's logs: its log store and launchd's files for it.
HELPER_LOG_ROOT: Path = _A["HELPER_LOG_ROOT"]
LAUNCHD_LABEL_DAEMON: str = _A["LAUNCHD_LABEL_DAEMON"]
LAUNCHD_LABEL_HELPER: str = _A["LAUNCHD_LABEL_HELPER"]
LAUNCHD_TARGET_HELPER: str = _A["LAUNCHD_TARGET_HELPER"]
RESOLVER_CONTENTS: str = _A["RESOLVER_CONTENTS"]
DAEMON_SOCKET: Path = _A["DAEMON_SOCKET"]
SSH_CONFIG: Path = _A["SSH_CONFIG"]
SSH_CONFIG_INCLUDE: str = _A["SSH_CONFIG_INCLUDE"]
SOFTNET_SOCK_DIR: Path = _A["SOFTNET_SOCK_DIR"]
DNS_HOST: str = _A["DNS_HOST"]
DNS_PORT: int = _A["DNS_PORT"]
TLD: str = _A["TLD"]
POOL_IPS: tuple[str, ...] = _A["POOL_IPS"]
GROUP: str = _A["GROUP"]
BROWSER_CA_NAME: str = _A["BROWSER_CA_NAME"]
SYSTEM_KEYCHAIN: Path = _A["SYSTEM_KEYCHAIN"]
BASE_IMAGE: str = _A["BASE_IMAGE"]
# The directory of the daemon's log stores, one directory each: the
# daemon's own, mutagen's and each project's iron-proxy store.
LOG_STORE_ROOT: Path = _A["LOG_STORE_ROOT"]
# Where the jump key pairs are (host.ProjectJumpKeyPaths).
JUMP_KEY_DIR: Path = _A["JUMP_KEY_DIR"]
_JUMP_KEY_PRIV: str = _A["_JUMP_KEY_PRIV"]
_JUMP_KEY_PUB: str = _A["_JUMP_KEY_PUB"]
_PROXY_LOG_STORE: str = _A["_PROXY_LOG_STORE"]
# The daemon's timing constants the e2e tests size their waits from:
# the state watchdog's tick, and gracefulStopVM's grace and how many
# failed exec probes in a row it takes as the guest gone.
WATCHDOG_INTERVAL_SECONDS: int = _A["WATCHDOG_INTERVAL_SECONDS"]
VM_SHUTDOWN_GRACE_SECONDS: int = _A["VM_SHUTDOWN_GRACE_SECONDS"]
VM_SHUTDOWN_FAILED_PROBES: int = _A["VM_SHUTDOWN_FAILED_PROBES"]


def _justfile_path(name: str) -> Path:
    value = os.environ.get(name)
    if not value:
        raise SlotError(
            f"{name} is not set: run the e2e suite through just, which defines it"
        )
    return Path(value)


# Where `just e2e-bootstrap` installed the e2e binary and its helper (the
# justfile defines and exports both).
DEVM_E2E_BIN = _justfile_path("DEVM_E2E_BIN")
DEVM_E2E_HELPER_BIN = _justfile_path("DEVM_E2E_HELPER_BIN")

# An e2e project's id: `e2e-` plus devm's project-name characters. Only
# e2e projects are named `e2e-*` (conftest.py: sandbox_name).
PROJECT_ID = re.compile(r"e2e-[a-z0-9-]+")


def jump_key_paths(project_id: str) -> tuple[Path, Path]:
    """A project's jump client key pair (host.ProjectJumpKeyPaths)."""
    return (Path(_JUMP_KEY_PRIV.format(project=project_id)),
            Path(_JUMP_KEY_PUB.format(project=project_id)))


def project_secrets_dir(project_id: str) -> Path:
    """A project's dir in the secret store (one file per key)."""
    return SECRETS_DIR / project_id


def project_log_store(project_id: str) -> Path:
    """A project's iron-proxy log store (host.IronProxyLogStore), a
    directory under LOG_STORE_ROOT."""
    return Path(_PROXY_LOG_STORE.format(project=project_id))


def _log_store_pattern() -> re.Pattern[str]:
    return re.compile(
        re.escape(Path(_PROXY_LOG_STORE).name)
        .replace(re.escape("{project}"), f"(?P<project>{PROJECT_ID.pattern})")
    )


def log_store_project(name: str) -> str | None:
    """The e2e project whose project_log_store is named `name`; None for
    any other name."""
    m = _log_store_pattern().fullmatch(name)
    return m["project"] if m else None
