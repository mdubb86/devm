"""Offline tests for purge_contract_system_leftovers (e2e/scripts/sweep.sh).

The system it cleans (launchd, System keychain, /etc/resolver, lo0, root
processes) needs root, so every tool it calls that reads or changes that
state (`launchctl`, `security`, `ifconfig`, `pgrep`, `kill`, `sudo`) is a
stub over a small state dir, and CONTRACT_SWEEP_ROOT points the file paths
into tmp_path. A `fail-<tool>` file in the state dir makes that stub fail
the way a broken command would. Names come from helpers.macos_system, so
the sweep and the pins cannot drift apart.
"""
from __future__ import annotations

import contextlib
import json
import os
import re
import signal
import subprocess
import time
from datetime import datetime, timezone
from pathlib import Path

import pytest

from helpers.macos_system import LO0_TEST_ALIASES, PREFIX, make_workdir, unique_label
from helpers.selftest_stubs import warm_stub_dir
from helpers.wait import wait_until

pytestmark = pytest.mark.selftest

SWEEP = Path(__file__).resolve().parents[1] / "scripts" / "sweep.sh"

_FAIL = '''
def _maybe_fail(key):
    if os.path.exists(os.path.join(os.environ["STUB_STATE"], "fail-" + key)):
        print(f"{key} stub: simulated failure", file=sys.stderr)
        sys.exit(2)
'''

_LAUNCHCTL = r'''#!/usr/bin/env python3
import json, os, sys
''' + _FAIL + r'''
_maybe_fail("launchctl")
f = os.path.join(os.environ["STUB_STATE"], "launchd.json")
jobs = json.load(open(f))
if sys.argv[1:3] == ["print", "system"]:
    for j in jobs:
        print(f"\t\t     123      - \t{j}")
elif sys.argv[1] == "bootout":
    label = sys.argv[2].removeprefix("system/")
    if label not in jobs:
        sys.exit(3)
    jobs.remove(label)
    json.dump(jobs, open(f, "w"))
else:
    sys.exit(f"launchctl stub: unexpected {sys.argv}")
'''

# certs.json: [{"sha1": ..., "label": ..., "trusted": bool}]. Deleting a
# trusted certificate keeps its trust setting (marked "deleted"), which then
# cannot be removed: remove-trusted-cert needs the certificate. So the sweep
# must untrust before it deletes.
_SECURITY = r'''#!/usr/bin/env python3
import json, os, sys
''' + _FAIL + r'''
_maybe_fail(sys.argv[1])
state = os.environ["STUB_STATE"]
f = os.path.join(state, "certs.json")
certs = json.load(open(f))
a = sys.argv[1:]
if a[0] == "dump-trust-settings":
    trusted = [c for c in certs if c["trusted"]]
    if not trusted:
        sys.exit("SecTrustSettingsCopyCertificates: No Trust Settings were found.")
    print(f"Number of trusted certs = {len(trusted)}")
    for i, c in enumerate(trusted):
        print(f"Cert {i}: {c['label']}")
elif a[0] == "show-keychain-info":
    print(f'Keychain "{a[1]}" lock-on-sleep timeout=300s')
elif a[0] == "find-certificate":
    name = a[a.index("-c") + 1]
    hits = [c for c in certs if name in c["label"] and not c.get("deleted")]
    # As the real tool: with -a, no match is exit 0 and no output; without
    # -a it is exit 44.
    if not hits:
        sys.exit(0 if "-a" in a else 44)
    if "-p" in a:
        print("PEM:" + hits[0]["label"])
    else:
        for c in hits:
            print(f"SHA-1 hash: {c['sha1']}")
            print(f'    "labl"<blob>="{c["label"]}"')
elif a[0] == "remove-trusted-cert":
    label = open(a[-1]).read().strip().removeprefix("PEM:")
    for c in certs:
        if c["label"] == label:
            c["trusted"] = False
elif a[0] == "delete-certificate":
    if os.path.exists(os.path.join(state, "delete-fails")):
        sys.exit("delete-certificate stub: refused")
    sha1 = a[a.index("-Z") + 1]
    for c in certs:
        if c["sha1"] == sha1:
            c["deleted"] = True
    certs = [c for c in certs if not (c.get("deleted") and not c["trusted"])]
else:
    sys.exit(f"security stub: unexpected {a}")
json.dump(certs, open(f, "w"))
'''

_IFCONFIG = r'''#!/usr/bin/env python3
import json, os, sys
''' + _FAIL + r'''
_maybe_fail("ifconfig")
f = os.path.join(os.environ["STUB_STATE"], "lo0.json")
addrs = json.load(open(f))
if sys.argv[1:] == ["lo0"]:
    print("lo0: flags=8049<UP,LOOPBACK,RUNNING,MULTICAST> mtu 16384")
    for a in addrs:
        print(f"\tinet {a} netmask 0xff000000")
elif sys.argv[1:3] == ["lo0", "-alias"] and sys.argv[3] in addrs:
    addrs.remove(sys.argv[3])
    json.dump(addrs, open(f, "w"))
else:
    sys.exit(f"ifconfig stub: unexpected {sys.argv}")
'''

# procs.json: [{"pid": int, "args": str}]
_PGREP = r'''#!/usr/bin/env python3
import json, os, re, sys
''' + _FAIL + r'''
_maybe_fail("pgrep")
procs = json.load(open(os.path.join(os.environ["STUB_STATE"], "procs.json")))
if sys.argv[1] == "-f":
    hits = [p["pid"] for p in procs if re.search(sys.argv[2], p["args"])]
elif sys.argv[1] == "-P":
    hits = []
else:
    sys.exit(f"pgrep stub: unexpected {sys.argv}")
for h in hits:
    print(h)
sys.exit(0 if hits else 1)
'''

_KILL = r'''#!/usr/bin/env python3
import json, os, sys
''' + _FAIL + r'''
_maybe_fail("kill")
f = os.path.join(os.environ["STUB_STATE"], "procs.json")
procs = json.load(open(f))
assert sys.argv[1] == "-KILL", sys.argv
json.dump([p for p in procs if str(p["pid"]) not in sys.argv[2:]], open(f, "w"))
'''

_SUDO = r'''#!/usr/bin/env bash
[ "$1" = -n ] || { echo "sudo stub: expected -n" >&2; exit 2; }
shift
[ -e "$STUB_STATE/no-sudo" ] && { echo "sudo: a password is required" >&2; exit 1; }
exec "$@"
'''


@pytest.fixture(scope="module")
def stubs(tmp_path_factory) -> dict[str, Path]:
    """Every stub set the module uses, by name."""
    sets = {
        "system": {"launchctl": _LAUNCHCTL, "security": _SECURITY, "sudo": _SUDO,
                   "ifconfig": _IFCONFIG, "pgrep": _PGREP, "kill": _KILL},
        "stuck-sudo": {"sudo": _STUCK_SUDO},
        "vanishing-lock": {"ln": _VANISHING_LN, "readlink": _VANISHING_READLINK},
        "slow-rm": {"rm": _SLOW_RM},
    }
    return {name: warm_stub_dir(tmp_path_factory.mktemp(name), bodies) for name, bodies in sets.items()}


def _stub(tmp_path: Path, stubs: dict[str, Path], *, root: Path | None) -> tuple[Path, dict]:
    """Stub tools over an empty system; returns (state dir, env)."""
    state = tmp_path / "state"
    state.mkdir()
    for name in ("launchd", "lo0", "certs", "procs"):
        (state / f"{name}.json").write_text("[]")
    env = {**os.environ, "PATH": f"{stubs['system']}:{os.environ['PATH']}", "STUB_STATE": str(state)}
    if root is not None:
        env["CONTRACT_SWEEP_ROOT"] = str(root)
    return state, env


@pytest.fixture
def system(tmp_path: Path, stubs: dict[str, Path]):
    """A fake system holding one leftover of every kind plus devm's own
    look-alikes, which the sweep must leave alone."""
    root = tmp_path / "root"
    for d in (root / "Library/LaunchDaemons", root / "Library/Keychains", root / "etc/resolver",
              root / "tmp"):
        d.mkdir(parents=True)
    (root / "Library/Keychains/System.keychain").write_text("keychain")
    state, env = _stub(tmp_path, stubs, root=root)

    label = f"local.{PREFIX}.eio.{unique_label()}"
    (state / "launchd.json").write_text(json.dumps([label, "com.devm.e2e.service"]))
    # devm's own pool addresses (prod 127.42.0.1, e2e 127.42.0.21) stay;
    # 127.42.0.2400 and 127x42x0x240 catch a substring or unescaped-dot match.
    (state / "lo0.json").write_text(json.dumps(
        ["127.0.0.1", "127.42.0.1", "127.42.0.21", "127.42.0.2400", "127x42x0x240",
         *LO0_TEST_ALIASES]))
    cn = unique_label()
    (state / "certs.json").write_text(json.dumps([
        {"sha1": "AAAA", "label": cn, "trusted": True},
        {"sha1": "BBBB", "label": "devm-e2e Browser CA", "trusted": True},
    ]))
    (state / "procs.json").write_text(json.dumps([
        {"pid": 999991, "args": f"/usr/bin/python3 -I -c ... /tmp/{PREFIX}-ab12cd/s.sock _appowner"},
        {"pid": 999992, "args": "/usr/local/bin/devm-e2e serve"},
        {"pid": 999993, "args": "/usr/libexec/devm-helper /tmp/devm-e2e-x/s.sock"},
    ]))
    (root / f"Library/LaunchDaemons/{label}.plist").write_text("plist")
    (root / "Library/LaunchDaemons/com.devm.e2e.service.plist").write_text("plist")
    (root / f"etc/resolver/{unique_label()}.test").write_text("nameserver 127.0.0.1\n")
    (root / "etc/resolver/e2e.test").write_text("nameserver 127.0.0.1\n")
    leftover_tmp = root / "tmp" / f"{PREFIX}-abc123"
    leftover_tmp.mkdir()
    (leftover_tmp / "root.key").write_text("key")
    (root / "tmp/devm-e2e-keep").mkdir()
    return state, root, env


def _purge(env: dict, sweep: Path = SWEEP) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["bash", "-c", f'source "{sweep}"; purge_contract_system_leftovers'],
        env=env, capture_output=True, text=True, timeout=60,
    )


def _remaining(state: Path, root: Path) -> dict:
    return {
        "launchd": json.loads((state / "launchd.json").read_text()),
        "lo0": json.loads((state / "lo0.json").read_text()),
        "procs": [p["pid"] for p in json.loads((state / "procs.json").read_text())],
        "certs": [(c["label"], c["trusted"]) for c in json.loads((state / "certs.json").read_text())],
        "files": sorted(str(p.relative_to(root)) for p in root.rglob("*") if p.is_file() or not any(p.iterdir())),
    }


def test_removes_every_kind_and_spares_devm(system):
    state, root, env = system
    done = _purge(env)
    assert done.returncode == 0, done.stderr
    assert _remaining(state, root) == {
        "launchd": ["com.devm.e2e.service"],
        "lo0": ["127.0.0.1", "127.42.0.1", "127.42.0.21", "127.42.0.2400", "127x42x0x240"],
        "procs": [999992, 999993],
        "certs": [("devm-e2e Browser CA", True)],
        "files": [
            "Library/Keychains/System.keychain",
            "Library/LaunchDaemons/com.devm.e2e.service.plist",
            "etc/resolver/e2e.test",
            "tmp/devm-e2e-keep",
        ],
    }
    assert _purge(env).returncode == 0  # nothing left to do


def test_what_it_removes_is_recorded_as_leaked(system):
    _, _, env = system
    done = subprocess.run(
        ["bash", "-c", f'source "{SWEEP}"; purge_contract_system_leftovers || exit 9; e2e_report_leaks'],
        env=env, capture_output=True, text=True, timeout=60,
    )
    assert done.returncode == 1, done.stderr
    assert "run leaked" in done.stderr
    assert "cert\tAAAA" in done.stderr.split("run leaked", 1)[1]


def test_without_sudo_fails_and_removes_nothing(system):
    state, root, env = system
    (state / "no-sudo").touch()
    before = _remaining(state, root)
    done = _purge(env)
    assert done.returncode == 1
    assert "need sudo" in done.stderr
    assert _remaining(state, root) == before


def test_temp_dirs_alone_need_no_sudo(system):
    state, root, env = system
    _purge(env)
    (state / "no-sudo").touch()
    left = root / "tmp" / f"{PREFIX}-def456"
    left.mkdir()
    done = _purge(env)
    assert done.returncode == 0, done.stderr
    assert not left.exists()


def test_a_failed_removal_fails_and_names_what_is_left(system):
    state, root, env = system
    (state / "delete-fails").touch()
    done = _purge(env)
    assert done.returncode == 1
    assert "could not be removed" in done.stderr
    assert "cert\tAAAA" in done.stderr
    # Everything else still went.
    assert _remaining(state, root)["launchd"] == ["com.devm.e2e.service"]


@pytest.mark.parametrize("broken", [
    "launchctl", "pgrep", "ifconfig", "dump-trust-settings", "show-keychain-info",
    "find-certificate",
])
def test_a_check_that_cannot_run_fails_the_sweep(system, broken):
    state, root, env = system
    assert _purge(env).returncode == 0
    (state / f"fail-{broken}").touch()
    done = _purge(env)
    assert done.returncode == 1, done
    assert "simulated failure" in done.stderr, done.stderr


def test_an_unreadable_keychain_fails_the_sweep(system):
    """find-certificate -a reports an unopenable keychain as an empty
    result, so the sweep must not read that as clean."""
    state, root, env = system
    assert _purge(env).returncode == 0
    (root / "Library/Keychains/System.keychain").unlink()
    done = _purge(env)
    assert done.returncode == 1
    assert "cannot read" in done.stderr


def test_a_missing_alias_list_fails_the_sweep(system, tmp_path):
    state, root, env = system
    lone = tmp_path / "lone"
    lone.mkdir()
    (lone / "sweep.sh").write_text(SWEEP.read_text())
    done = _purge(env, lone / "sweep.sh")
    assert done.returncode == 1
    assert "contract-lo0-aliases" in done.stderr


# _sudo_bounded's limit runs from the moment it starts sudo, and a stub
# can take longer than the limit to start under load: the timeout would
# then stop it before its trap is set or the command runs. So the first
# liveness check (`ps -p`, which comes before any look at the clock) waits
# until the command has written its pid or sudo has exited.
_GATED_PS = r'''
ps() {
    while [ ! -s "$PIDFILE" ] && command ps "$@" >/dev/null; do sleep 0.05; done
    command ps "$@"
}
'''


def _sudo_bounded(env: dict, *cmd: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["bash", "-c", f'{_GATED_PS}source "{SWEEP}"; _sudo_bounded 1 "$@"', "_", *cmd],
        env=env, capture_output=True, text=True, timeout=60,
    )


_STUCK_SUDO = r'''#!/usr/bin/env bash
shift  # -n
if [ "$1" = kill ]; then exec /bin/kill "${@:2}"; fi
trap '' TERM
"$@" &
wait
'''


def test_sudo_bounded_stops_a_command_that_runs_too_long(tmp_path, stubs):
    """sudo relays SIGTERM (the stub sudo execs the command, so it is the
    command), and the run reports the timeout."""
    state, env = _stub(tmp_path, stubs, root=None)
    pidfile = tmp_path / "pid"
    done = _sudo_bounded({**env, "PIDFILE": str(pidfile)},
                         "/bin/bash", "-c", 'echo $$ > "$PIDFILE"; exec sleep 60')
    assert done.returncode == 124, done
    assert "timed out" in done.stderr
    assert subprocess.run(["ps", "-p", pidfile.read_text().strip()],
                          capture_output=True, check=False).returncode == 1


def test_sudo_bounded_kills_what_sudo_does_not_stop(tmp_path, stubs):
    # Only sudo is a stub: the stuck sudo's children are real processes.
    pidfile = tmp_path / "pid"
    env = {**os.environ, "PATH": f"{stubs['stuck-sudo']}:{os.environ['PATH']}", "PIDFILE": str(pidfile)}
    done = _sudo_bounded(env, "/bin/bash", "-c", 'trap "" TERM; echo $$ > "$PIDFILE"; sleep 60 & wait')
    assert done.returncode == 124, done
    assert subprocess.run(["ps", "-p", pidfile.read_text().strip()],
                          capture_output=True, check=False).returncode == 1


def test_wait_gone_is_bounded_by_the_clock_not_by_passes(tmp_path):
    """Each pass of the wait forks, and under load a pass takes far longer
    than its sleep. Here every liveness check takes a second: a 1 s bound
    must end after a few checks, not after the ten a 0.1 s-per-pass count
    would make."""
    calls = tmp_path / "calls"
    script = f'ps() {{ echo >> "{calls}"; /bin/sleep 1; }}; source "{SWEEP}"; _e2e_wait_gone 1 1'
    done = subprocess.run(["bash", "-c", script], capture_output=True, text=True, timeout=60)
    assert done.returncode == 1, done
    assert len(calls.read_text().splitlines()) <= 3


def test_pin_workdir_is_swept(tmp_path, stubs):
    """A workdir the pins create is swept. Its real /tmp path is recreated
    under a temp root: a sweep of the real /tmp would remove a running
    contract_system run's workdirs."""
    workdir = make_workdir()
    workdir.rmdir()
    assert workdir.parent == Path("/tmp")
    root = tmp_path / "root"
    left = root / workdir.relative_to("/")
    left.mkdir(parents=True)
    (left / "root.key").write_text("key")
    (root / "Library/Keychains").mkdir(parents=True)
    (root / "Library/Keychains/System.keychain").write_text("keychain")
    state, env = _stub(tmp_path, stubs, root=root)
    (state / "no-sudo").touch()
    done = _purge(env)
    assert done.returncode == 0, done.stderr
    assert not left.exists()


def test_lo0_test_aliases_are_outside_devm_pools():
    identity = (Path(__file__).resolve().parents[2] / "internal/identity/identity.go").read_text()
    starts = [int(n) for n in re.findall(r"PoolStart:\s+(\d+),", identity)]
    ends = [int(n) for n in re.findall(r"PoolEnd:\s+(\d+),", identity)]
    assert starts and len(starts) == len(ends), "pool bounds not found in identity.go"
    assert LO0_TEST_ALIASES
    for ip in LO0_TEST_ALIASES:
        assert ip.startswith("127.42.0."), ip
        n = int(ip.rsplit(".", 1)[1])
        assert not any(lo <= n <= hi for lo, hi in zip(starts, ends)), (ip, starts, ends)


# --- the e2e run lock ---

def _lock(env: dict, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(["bash", "-c", f'source "{SWEEP}"; {script}'],
                          env=env, capture_output=True, text=True, timeout=30)


@pytest.fixture
def lock_env(tmp_path: Path) -> dict:
    return {**os.environ, "E2E_RUN_LOCK": str(tmp_path / "run-lock")}


@contextlib.contextmanager
def _live_holder(env: dict, tmp_path: Path):
    """A bash process holding the run lock until the block ends."""
    ready = tmp_path / "ready"
    holder = subprocess.Popen(
        ["bash", "-c", f'source "{SWEEP}"; e2e_run_lock_acquire || exit 1; touch "{ready}"; exec sleep 30'],
        env=env)
    try:
        wait_until(ready.exists, "holder never took the lock", proc=holder)
        yield holder
    finally:
        holder.kill()
        holder.wait()


def test_run_lock_refuses_while_a_live_run_holds_it(lock_env, tmp_path):
    with _live_holder(lock_env, tmp_path):
        second = _lock(lock_env, "e2e_run_lock_acquire")
        assert second.returncode == 1
        assert "refusing to run" in second.stderr
        # Not the owner: release leaves the holder's lock in place.
        _lock(lock_env, "e2e_run_lock_release")
        assert os.path.islink(lock_env["E2E_RUN_LOCK"])


@pytest.mark.parametrize("holder_env,second_env", [
    ({"TZ": "Asia/Tokyo", "LC_ALL": "de_DE.UTF-8"}, {"TZ": "UTC0", "LC_ALL": "C"}),
    ({"TZ": "UTC0", "LANG": "ja_JP.UTF-8"}, {"TZ": "America/Los_Angeles", "LC_ALL": "C"}),
])
def test_run_lock_owner_does_not_depend_on_time_zone_or_locale(lock_env, tmp_path,
                                                                 holder_env, second_env):
    clean = {k: v for k, v in lock_env.items() if k != "TZ" and k != "LANG" and not k.startswith("LC_")}
    with _live_holder({**clean, **holder_env}, tmp_path):
        second = _lock({**clean, **second_env}, "e2e_run_lock_acquire")
        assert second.returncode == 1, second.stderr
        assert "another e2e run holds" in second.stderr


def test_ps_prints_utc_start_time_with_tz_as_its_only_variable():
    """Pins the macOS ps behaviour _e2e_lock_owner relies on: with TZ=UTC0
    as its whole environment, `ps -o lstart` prints the start in UTC."""
    before = int(time.time())
    proc = subprocess.Popen(["sleep", "30"])
    after = int(time.time())
    try:
        out = subprocess.run(["env", "-i", "TZ=UTC0", "/bin/ps", "-o", "lstart=", "-p", str(proc.pid)],
                             capture_output=True, text=True, check=True, timeout=10).stdout
    finally:
        proc.kill()
        proc.wait()
    started = datetime.strptime(out.strip(), "%a %b %d %H:%M:%S %Y").replace(tzinfo=timezone.utc)
    assert before - 1 <= started.timestamp() <= after + 1, (out, before, after)


def test_kill_owner_signals_only_the_process_it_names():
    """_e2e_kill_owner signals a pid only while it is still the process its
    "<pid> <start time>" owner string names: a pid another process holds
    (a different start time) is left alone."""
    proc = subprocess.Popen(["sleep", "30"])

    def kill_owner(owner: str) -> None:
        done = subprocess.run(["bash", "-c", f'source "{SWEEP}"; _e2e_kill_owner TERM "{owner}"'],
                              capture_output=True, text=True, timeout=10)
        assert done.returncode == 0, done.stderr

    try:
        kill_owner(f"{proc.pid} Mon Jan  1 00:00:00 2001")
        time.sleep(0.3)
        assert proc.poll() is None, "a pid another process holds was signalled"
        owner = subprocess.run(["bash", "-c", f'source "{SWEEP}"; _e2e_lock_owner {proc.pid}'],
                               capture_output=True, text=True, check=True, timeout=10).stdout
        kill_owner(owner)
        assert proc.wait(timeout=5) == -signal.SIGTERM
    finally:
        proc.kill()
        proc.wait()


def test_wait_gone_ends_once_the_pid_is_another_process():
    """With an owner, _e2e_wait_gone treats a pid whose start time is no
    longer the owner's as exited (another process took it), and waits out
    the limit for the owner itself."""
    proc = subprocess.Popen(["sleep", "30"])
    try:
        stranger = subprocess.run(
            ["bash", "-c", f'source "{SWEEP}"; _e2e_wait_gone {proc.pid} 5 "{proc.pid} Mon Jan  1 00:00:00 2001"'],
            capture_output=True, text=True, timeout=10)
        assert stranger.returncode == 0, stranger.stderr
        own = subprocess.run(
            ["bash", "-c", f'source "{SWEEP}"; _e2e_wait_gone {proc.pid} 1 "$(_e2e_lock_owner {proc.pid})"'],
            capture_output=True, text=True, timeout=10)
        assert own.returncode == 1, own.stderr
    finally:
        proc.kill()
        proc.wait()


_VANISHING_LN = r'''#!/usr/bin/env bash
# First call fails as if the lock existed; later calls are the real ln.
if [ ! -e "$STUB_STATE/ln-failed" ]; then touch "$STUB_STATE/ln-failed"; exit 1; fi
exec /bin/ln "$@"
'''

_VANISHING_READLINK = r'''#!/usr/bin/env bash
# First call: the lock was released before the read, and a third run took
# it before the caller acts. Later calls are the real readlink.
if [ ! -e "$STUB_STATE/readlink-raced" ]; then
    touch "$STUB_STATE/readlink-raced"
    /bin/ln -s "$THIRD_OWNER" "$E2E_RUN_LOCK"
    exit 1
fi
exec /usr/bin/readlink "$@"
'''


def test_run_lock_vanishing_before_it_is_read_is_not_stale(lock_env, tmp_path, stubs):
    """A lock released between a failed ln and the readlink is retried, so
    the lock a third run makes in that gap is never removed."""
    state = tmp_path / "state"
    state.mkdir()
    third = subprocess.Popen(["sleep", "30"])
    try:
        owner = _lock(lock_env, f"_e2e_lock_owner {third.pid}").stdout
        env = {**lock_env, "PATH": f"{stubs['vanishing-lock']}:{lock_env['PATH']}",
               "STUB_STATE": str(state), "THIRD_OWNER": owner}
        done = _lock(env, "e2e_run_lock_acquire")
        assert (state / "readlink-raced").exists()
        assert done.returncode == 1, done.stderr
        assert "another e2e run holds" in done.stderr
        assert os.readlink(lock_env["E2E_RUN_LOCK"]) == owner
    finally:
        third.kill()
        third.wait()


def test_run_lock_released_by_its_owner(lock_env):
    done = _lock(lock_env, "e2e_run_lock_acquire && e2e_run_lock_release")
    assert done.returncode == 0, done.stderr
    assert not os.path.lexists(lock_env["E2E_RUN_LOCK"])


@pytest.mark.parametrize("stale_owner", [
    "999999 Thu Jan  1 00:00:00 1970",           # pid gone
    f"{os.getpid()} Thu Jan  1 00:00:00 1970",   # pid alive, reused: wrong start time
])
def test_run_lock_takes_over_a_stale_lock(lock_env, stale_owner):
    os.symlink(stale_owner, lock_env["E2E_RUN_LOCK"])
    done = _lock(lock_env, 'e2e_run_lock_acquire && readlink "$E2E_RUN_LOCK"')
    assert done.returncode == 0, done.stderr
    assert "taking over stale" in done.stderr
    assert done.stdout.strip() != stale_owner


_SLOW_RM = r'''#!/usr/bin/env bash
# Holds a takeover's rm open, RM_DELAY for the first caller and three times
# that for any later one, and marks that it got there. The mark comes after
# the last fork: macOS killpg misses a child that is still being forked, so
# a group killed on seeing the mark leaves no orphan holding the guard.
if mkdir "$STUB_STATE/first-rm" 2>/dev/null; then delay=$RM_DELAY; else delay=$((RM_DELAY * 3)); fi
sleep "$delay" &
touch "$STUB_STATE/in-rm-$$"
wait $!
exec /bin/rm "$@"
'''


def _slow_rm_env(lock_env: dict, tmp_path: Path, stubs: dict[str, Path],
                 delay: str) -> tuple[dict, Path]:
    state = tmp_path / "state"
    state.mkdir()
    env = {**lock_env, "PATH": f"{stubs['slow-rm']}:{lock_env['PATH']}", "STUB_STATE": str(state),
           "RM_DELAY": delay}
    return env, state


_DEAD_OWNER = "999999 Thu Jan  1 00:00:00 1970"


def _kill_group(run: subprocess.Popen) -> None:
    """SIGKILL run's process group and reap run. A group that is already
    gone (run exited and nothing else was left in it) is not an error, so
    the error that led here stays the reported one."""
    with contextlib.suppress(ProcessLookupError):
        os.killpg(run.pid, signal.SIGKILL)
    run.wait()


def test_two_runs_taking_over_one_stale_lock_cannot_both_win(lock_env, tmp_path, stubs):
    """Both start while a dead run's lock is in place. The second takeover's
    rm comes after the first has linked its lock, so without the guard it
    removes the first run's live lock and both runs go ahead."""
    os.symlink(_DEAD_OWNER, lock_env["E2E_RUN_LOCK"])
    env, state = _slow_rm_env(lock_env, tmp_path, stubs, "1")
    runs = [subprocess.Popen(
        ["bash", "-c", f'source "{SWEEP}"; if e2e_run_lock_acquire; then touch "$STUB_STATE/won-{n}"; '
                       f'else touch "$STUB_STATE/lost-{n}"; fi; exec sleep 30'],
        env=env, start_new_session=True) for n in (1, 2)]
    try:
        wait_until(lambda: len(list(state.glob("won-*")) + list(state.glob("lost-*"))) == 2,
                   "both runs never finished taking the lock")
        won = sorted(p.name for p in state.glob("won-*"))
        lost = sorted(p.name for p in state.glob("lost-*"))
        assert len(won) == 1 and len(lost) == 1, (won, lost)
        winner = runs[int(won[0][-1]) - 1]
        assert os.readlink(lock_env["E2E_RUN_LOCK"]).split(" ")[0] == str(winner.pid)
    finally:
        for run in runs:
            _kill_group(run)


def test_a_run_killed_while_taking_over_leaves_nothing_stuck(lock_env, tmp_path, stubs):
    os.symlink(_DEAD_OWNER, lock_env["E2E_RUN_LOCK"])
    env, state = _slow_rm_env(lock_env, tmp_path, stubs, "30")
    run = subprocess.Popen(["bash", "-c", f'source "{SWEEP}"; e2e_run_lock_acquire'],
                           env=env, start_new_session=True)
    try:
        wait_until(lambda: list(state.glob("in-rm-*")), "the takeover never reached its rm", proc=run)
    finally:
        _kill_group(run)
    assert os.path.exists(lock_env["E2E_RUN_LOCK"] + ".guard")
    done = _lock(lock_env, "e2e_run_lock_acquire")
    assert done.returncode == 0, done.stderr
    assert "taking over stale" in done.stderr


def test_run_lock_refuses_while_the_guard_is_held(lock_env, tmp_path):
    """The guard is a lock that can fire: a process holding it past the
    10 s limit makes acquire refuse."""
    guard = lock_env["E2E_RUN_LOCK"] + ".guard"
    # The holder becomes the sleep, so killing it leaves no orphan behind.
    holder = subprocess.Popen(["bash", "-c", 'exec 9>>"$1"; lockf -s 9 && exec sleep 30', "_", guard])
    try:
        wait_until(lambda: subprocess.run(["lockf", "-k", "-s", "-t", "0", guard, "true"]).returncode != 0,
                   "the holder never took the guard", proc=holder)
        done = _lock(lock_env, "e2e_run_lock_acquire")
        assert done.returncode == 1
        assert "could not lock" in done.stderr
        assert not os.path.lexists(lock_env["E2E_RUN_LOCK"])
    finally:
        holder.kill()
        holder.wait()


def test_the_guard_file_alone_does_not_block(lock_env):
    Path(lock_env["E2E_RUN_LOCK"] + ".guard").write_text("")
    done = _lock(lock_env, "e2e_run_lock_acquire")
    assert done.returncode == 0, done.stderr


@pytest.mark.parametrize("script,sweep_start", [
    ("run.sh", "trap on_exit EXIT"),
    ("purge-leftovers.sh", "purge_e2e_leftovers"),
])
def test_scripts_take_the_lock_before_they_can_sweep(script, sweep_start):
    """The scripts cannot run here (they sweep the real machine), so pin the
    order: the lock comes before anything that sweeps, and is released."""
    lines = (SWEEP.parent / script).read_text().splitlines()

    def first(key: str) -> int:
        return next(i for i, line in enumerate(lines) if line.lstrip().startswith(key))

    assert first("e2e_run_lock_acquire || exit 1") < first(sweep_start)
    assert first("e2e_run_lock_acquire || exit 1") < first("purge_e2e_leftovers")
    assert any("e2e_run_lock_release" in line for line in lines)


# A holder hands its lock to a child it runs (just e2e-bootstrap runs
# purge-leftovers.sh this way); the child gets through, and leaves the
# lock to its holder. Anyone else naming the holder is still refused.
def test_run_lock_handed_to_the_holders_own_child(lock_env):
    child = f'bash -c \'source "{SWEEP}"; e2e_run_lock_acquire && e2e_run_lock_release\''
    done = _lock(lock_env, 'e2e_run_lock_acquire || exit 9; '
                 f'E2E_RUN_LOCK_HELD_BY=$(readlink "$E2E_RUN_LOCK") {child} || exit 8; '
                 '[ -L "$E2E_RUN_LOCK" ] || exit 7; e2e_run_lock_release')
    assert done.returncode == 0, done.stderr
    assert not os.path.lexists(lock_env["E2E_RUN_LOCK"])


def test_run_lock_not_handed_to_a_process_that_is_not_the_holders_child(lock_env, tmp_path):
    with _live_holder(lock_env, tmp_path):
        held = os.readlink(lock_env["E2E_RUN_LOCK"])
        other = _lock({**lock_env, "E2E_RUN_LOCK_HELD_BY": held}, "e2e_run_lock_acquire")
        assert other.returncode == 1
        assert "refusing to run" in other.stderr
