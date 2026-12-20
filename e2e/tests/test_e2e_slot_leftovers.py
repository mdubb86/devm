"""Offline tests for the e2e-slot leftover sweep (e2e/scripts/sweep.sh:
_e2e_slot_leftovers, purge_e2e_slot_leftovers): stray mutagen daemons,
orphaned softnet control sockets and stale e2e temp dirs.

The mutagen daemons are perl stand-ins that rewrite their argv to
`mutagen daemon run`, hold a file in the slot's daemon dir open and, like
mutagen (pinned by e2e/test_mutagen_contract_16_stray_daemon_on_deleted_dir.py),
unlink the daemon.sock path when they get SIGTERM.
"""
from __future__ import annotations

import os
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

import pytest

from helpers.selftest_stubs import sandbox_home_env

pytestmark = pytest.mark.selftest

SWEEP = Path(__file__).resolve().parents[1] / "scripts" / "sweep.sh"

_FAKE_DAEMON = r'''
$0 = "mutagen daemon run";
open(my $held, "<", $ARGV[0]) or die "open $ARGV[0]: $!";
$SIG{TERM} = sub { unlink $ARGV[1]; exit 0 };
sleep 1 while 1;
'''


def _sweep(env: dict, script: str) -> subprocess.CompletedProcess:
    return subprocess.run(["bash", "-c", f'source "{SWEEP}"; {script}'],
                          env=env, capture_output=True, text=True, timeout=60)


def _alive(p: subprocess.Popen) -> bool:
    return p.poll() is None


def _wait(cond, timeout=10.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if cond():
            return True
        time.sleep(0.1)
    return cond()


@pytest.fixture
def slot(tmp_path: Path):
    # Real paths: lsof reports /private/var/... for /var/....
    root = tmp_path.resolve()
    # HOME is root, so the e2e slot (tools/e2e-slot) is under it.
    rundir = root / "Library" / "Application Support" / "devm-e2e"
    rundir.mkdir(parents=True)
    # A short /tmp path: an AF_UNIX path is capped at 104 bytes.
    softnet = Path(tempfile.mkdtemp(prefix="devm-e2e-softnet-", dir="/tmp")).resolve()
    tmpdir = root / "T"
    tmpdir.mkdir()
    (root / "Library" / "Logs" / "devm-e2e").mkdir(parents=True)
    # go run's work dir, apart from the TMPDIR a test may make read-only.
    gotmp = root / "gotmp"
    gotmp.mkdir()
    env = {**sandbox_home_env(root), "E2E_SELFTEST_SOFTNET_DIR": str(softnet),
           "TMPDIR": str(tmpdir), "GOTMPDIR": str(gotmp)}
    procs: list[subprocess.Popen] = []
    yield rundir, softnet, tmpdir, env, procs
    for p in procs:
        if _alive(p):
            p.kill()
            p.wait()
    shutil.rmtree(softnet, ignore_errors=True)


def _fake_daemon(procs: list, held: Path, sock: Path) -> subprocess.Popen:
    p = subprocess.Popen(["perl", "-e", _FAKE_DAEMON, str(held), str(sock)])
    procs.append(p)

    def holds() -> bool:
        r = subprocess.run(["lsof", "-p", str(p.pid), "-Fn"], capture_output=True, text=True)
        title = subprocess.run(["ps", "-o", "command=", "-p", str(p.pid)],
                               capture_output=True, text=True).stdout
        return f"n{held}" in r.stdout and title.startswith("mutagen daemon run")

    assert _wait(holds), "the stand-in daemon never opened its file"
    return p


def test_a_stray_daemon_is_killed_without_unlinking_the_live_socket(slot):
    rundir, _, _, env, procs = slot
    daemon_dir = rundir / "mutagen" / "data" / "daemon"
    daemon_dir.mkdir(parents=True)
    (daemon_dir / "daemon.lock").touch()
    stray = _fake_daemon(procs, daemon_dir / "daemon.lock", daemon_dir / "daemon.sock")

    # The runtime dir is deleted under the stray, and the next install's
    # daemon starts on fresh files at the same paths.
    shutil.rmtree(rundir / "mutagen")
    daemon_dir.mkdir(parents=True)
    (daemon_dir / "daemon.lock").touch()
    live_sock = daemon_dir / "daemon.sock"
    live_sock.touch()
    live = _fake_daemon(procs, daemon_dir / "daemon.lock", live_sock)

    # Another identity's daemon: nothing open in this slot.
    other_dir = rundir.parent / "devm" / "mutagen" / "data" / "daemon"
    other_dir.mkdir(parents=True)
    (other_dir / "daemon.lock").touch()
    other = _fake_daemon(procs, other_dir / "daemon.lock", other_dir / "daemon.sock")

    listed = _sweep(env, "_e2e_slot_leftovers")
    assert listed.returncode == 0, listed.stderr
    lines = listed.stdout.splitlines()
    assert len(lines) == 1 and lines[0].startswith(f"mutagen\t{stray.pid} "), listed.stdout

    r = _sweep(env, "purge_e2e_slot_leftovers")
    assert r.returncode == 0, r.stderr
    assert "removing e2e-slot leftovers" in r.stderr
    assert _wait(lambda: not _alive(stray)), "the stray daemon is still running"
    assert stray.returncode == -signal.SIGKILL, \
        f"stray stopped by {stray.returncode}, not SIGKILL"
    assert live_sock.exists(), "the stray's exit unlinked the live daemon's socket"
    assert _alive(live)
    assert _alive(other)


def test_no_live_daemon_still_finds_the_stray(slot):
    rundir, _, _, env, procs = slot
    daemon_dir = rundir / "mutagen" / "data" / "daemon"
    daemon_dir.mkdir(parents=True)
    (daemon_dir / "daemon.lock").touch()
    stray = _fake_daemon(procs, daemon_dir / "daemon.lock", daemon_dir / "daemon.sock")
    shutil.rmtree(rundir / "mutagen")

    r = _sweep(env, "purge_e2e_slot_leftovers")
    assert r.returncode == 0, r.stderr
    assert _wait(lambda: not _alive(stray)), "the stray daemon is still running"


def test_an_unheld_softnet_socket_goes_and_a_held_one_stays(slot):
    _, softnet, _, env, _ = slot
    orphan = softnet / "aaaa.sock"
    s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    s.bind(str(orphan))
    s.close()  # leaves the file, as a SIGKILLed softnet does
    held_path = softnet / "bbbb.sock"
    held = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    held.bind(str(held_path))
    held.listen()
    try:
        r = _sweep(env, "purge_e2e_slot_leftovers")
        assert r.returncode == 0, r.stderr
        assert f"softnet\t{orphan}" in r.stderr
        assert not orphan.exists()
        assert held_path.exists()
    finally:
        held.close()


def test_e2e_temp_dirs_go_even_locked_and_the_registry_stays(slot):
    _, _, tmpdir, env, _ = slot
    ws = tmpdir / "devm-e2e-some-test-1a2b3c4d"
    ws.mkdir()
    locked = ws / "devm.yaml"
    locked.write_text("project: {}\n")
    subprocess.run(["chflags", "uchg", str(locked)], check=True)
    old_reg = tmpdir / "devm-e2e-reg.XXXX.old"
    old_reg.touch()
    reg = tmpdir / "devm-e2e-reg.XXXX.mine"
    reg.touch()
    unrelated = tmpdir / "devm-run-123"
    unrelated.mkdir()
    try:
        r = _sweep({**env, "E2E_REGISTRY": str(reg)}, "purge_e2e_slot_leftovers")
        assert r.returncode == 0, r.stderr
        assert not ws.exists()
        assert not old_reg.exists()
        assert reg.exists()
        assert unrelated.exists()
    finally:
        if locked.exists():
            subprocess.run(["chflags", "nouchg", str(locked)])


def test_a_leftover_that_cannot_be_removed_fails_the_sweep(slot):
    _, _, tmpdir, env, _ = slot
    ws = tmpdir / "devm-e2e-stuck-0000"
    ws.mkdir()
    (ws / "f").touch()
    # No write on the dir holding it: the sweep only opens up the
    # leftover itself, so its entry cannot be removed.
    tmpdir.chmod(0o500)
    try:
        r = _sweep(env, "purge_e2e_slot_leftovers")
        assert r.returncode != 0
        assert "could not be removed" in r.stderr
        assert str(ws) in r.stderr
    finally:
        tmpdir.chmod(0o700)


@pytest.mark.parametrize("kind", ["tmp", "kept"])
def test_a_read_only_leftover_is_opened_up_and_removed(slot, kind):
    rundir, _, tmpdir, env, _ = slot
    left = {"tmp": tmpdir / "devm-e2e-ro-0000", "kept": rundir / "e2e-ro-0000"}[kind]
    # A Go module cache: read-only dirs, one not even listable.
    (left / "mod" / "pkg").mkdir(parents=True)
    (left / "mod" / "pkg" / "f.go").touch()
    (left / "sealed").mkdir()
    (left / "sealed" / "g").touch()
    (left / "mod" / "pkg").chmod(0o555)
    (left / "mod").chmod(0o555)
    (left / "sealed").chmod(0o000)
    try:
        r = _sweep(env, "purge_e2e_slot_leftovers")
        assert r.returncode == 0, r.stderr
        assert f"{kind}\t{left}" in r.stderr
        assert not left.exists()
    finally:
        if left.exists():
            subprocess.run(["chmod", "-R", "u+rwX", str(left)])


def test_refuses_a_softnet_dir_that_is_not_e2e(slot):
    _, _, _, env, _ = slot
    prod = f"/tmp/devm-softnet-{os.getuid()}"
    r = _sweep({**env, "E2E_SELFTEST_SOFTNET_DIR": prod}, "purge_e2e_slot_leftovers")
    assert r.returncode != 0
    assert "refusing" in r.stderr


def test_the_selftest_softnet_hook_is_refused_outside_selftests(slot):
    _, _, _, env, _ = slot
    env = {k: v for k, v in env.items() if k != "E2E_SELFTEST"}
    r = _sweep(env, "purge_e2e_slot_leftovers")
    assert r.returncode != 0
    assert "refusing E2E_SELFTEST_SOFTNET_DIR" in r.stderr


def test_the_softnet_dir_is_the_e2e_identitys(slot):
    _, _, _, env, _ = slot
    env = {k: v for k, v in env.items() if k != "E2E_SELFTEST_SOFTNET_DIR"}
    r = _sweep(env, '_e2e_slot && printf "%s" "$E2E_SOFTNET_DIR"')
    assert r.returncode == 0, r.stderr
    assert r.stdout == f"/tmp/devm-e2e-softnet-{os.getuid()}"


def test_the_slot_is_the_e2e_identitys_under_home(slot):
    rundir, _, _, env, _ = slot
    r = _sweep(env, '_e2e_slot && printf "%s" "$E2E_RUNDIR"')
    assert r.returncode == 0, r.stderr
    assert r.stdout == str(rundir)


def test_ambient_slot_values_do_not_stand_in_for_the_tool(slot):
    rundir, _, _, env, _ = slot
    stray = "RUNTIME_DIR=/nowhere/devm-e2e\nSOFTNET_SOCK_DIR=/nowhere/devm-e2e-softnet-0"
    r = _sweep({**env, "E2E_SLOT_VALUES": stray}, '_e2e_slot && printf "%s" "$E2E_RUNDIR"')
    assert r.returncode == 0, r.stderr
    assert r.stdout == str(rundir)


def test_a_slot_that_cannot_be_read_fails_the_sweep(slot):
    _, _, _, env, _ = slot
    # No go on PATH: tools/e2e-slot cannot run.
    r = _sweep({**env, "PATH": "/usr/bin:/bin"}, "purge_e2e_slot_leftovers")
    assert r.returncode != 0
    assert "tools/e2e-slot failed" in r.stderr


def test_slot_leftovers_are_recorded_as_leaked(slot):
    _, _, tmpdir, env, _ = slot
    ws = tmpdir / "devm-e2e-left-0000"
    ws.mkdir()
    r = _sweep(env, "purge_e2e_slot_leftovers || exit 9; e2e_report_leaks")
    assert r.returncode == 1, r.stderr
    assert f"tmp\t{ws}" in r.stderr.split("run leaked", 1)[1]


_SOFTNET_STANDIN = r'''
import os, signal, socket, sys, time
def unlink_and_exit(*_):
    # A softnet built before it checked its path on the way out.
    os.unlink(sys.argv[1])
    sys.exit(0)
signal.signal(signal.SIGTERM, {"ignore": signal.SIG_IGN, "default": signal.SIG_DFL,
                               "unlink": unlink_and_exit}[sys.argv[2]])
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(sys.argv[1])
s.listen()
print("ready", flush=True)
time.sleep(300)
'''


def _softnet_standin(sock: Path, on_term: str) -> int:
    """Start the stand-in as an orphan, as leftover softnets are: once a
    child of this test exited it would stay a zombie, never gone."""
    ready = sock.with_suffix(".ready")
    pid = int(subprocess.run(
        ["bash", "-c", '"$0" -c "$1" "$2" "$3" >"$4" 2>&1 </dev/null & echo $!',
         sys.executable, _SOFTNET_STANDIN, str(sock), on_term, str(ready)],
        capture_output=True, text=True, check=True).stdout)
    assert _wait(lambda: ready.exists() and ready.read_text() == "ready\n"), "stand-in never bound"
    return pid


def _pid_gone(pid: int) -> bool:
    return subprocess.run(["ps", "-p", str(pid)], capture_output=True).returncode != 0


@pytest.fixture
def orphans():
    pids: list[int] = []
    yield pids
    for pid in pids:
        if not _pid_gone(pid):
            os.kill(pid, signal.SIGKILL)


def test_a_process_that_exits_on_term_is_not_killed(slot, orphans):
    _, softnet, _, env, _ = slot
    pid = _softnet_standin(softnet / "term.sock", "default")
    orphans.append(pid)
    r = _sweep({**env, "E2E_TERM_WAIT": "5"}, f"_e2e_stop_procs {pid}")
    assert r.returncode == 0, r.stderr
    assert _pid_gone(pid)
    assert "SIGKILL" not in r.stderr


def test_stopping_only_processes_that_are_already_gone_succeeds_under_bash_3(slot):
    # macOS's /bin/bash 3.2 treats expanding an empty array as an unbound
    # variable under set -u; every pid here is gone, so nothing is left to stop.
    _, _, _, env, _ = slot
    gone = subprocess.Popen(["true"])
    gone.wait()
    r = subprocess.run(
        ["/bin/bash", "-c", f'set -u; source "{SWEEP}"; _e2e_stop_procs {gone.pid} {gone.pid}'],
        env=env, capture_output=True, text=True, timeout=60)
    assert r.returncode == 0, r.stderr
    assert "unbound variable" not in r.stderr


def test_a_softnet_that_needs_sigkill_has_its_socket_removed(slot, orphans):
    _, softnet, _, env, _ = slot
    sock = softnet / "wedged.sock"
    pid = _softnet_standin(sock, "ignore")
    orphans.append(pid)
    r = _sweep({**env, "E2E_TERM_WAIT": "1"}, f"_e2e_stop_procs {pid}")
    assert r.returncode == 0, r.stderr
    assert "SIGKILL" in r.stderr
    assert _pid_gone(pid)
    assert not sock.exists(), r.stderr


def test_a_softnet_whose_path_is_bound_again_is_killed_not_termed(slot, orphans):
    _, softnet, _, env, _ = slot
    sock = softnet / "rebound.sock"
    pid = _softnet_standin(sock, "unlink")
    orphans.append(pid)
    # A new softnet for the project takes the path over.
    sock.unlink()
    live = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    live.bind(str(sock))
    live.listen()
    try:
        r = _sweep({**env, "E2E_TERM_WAIT": "5"}, f"_e2e_stop_procs {pid}")
        assert r.returncode == 0, r.stderr
        assert _pid_gone(pid)
        assert sock.exists(), "the old softnet's exit unlinked the live socket"
    finally:
        live.close()


def test_a_process_that_survives_sigkill_fails_the_sweep(slot):
    _, _, _, env, _ = slot
    # A zombie: its parent never reaps it, so no signal makes it go.
    parent = subprocess.Popen(
        ["perl", "-e", '$| = 1; my $c = fork(); if ($c == 0) { exit 0 } print "$c\\n"; sleep 300'],
        stdout=subprocess.PIPE, text=True)
    try:
        zombie = int(parent.stdout.readline())
        assert _wait(lambda: "Z" in subprocess.run(["ps", "-o", "stat=", "-p", str(zombie)],
                                                   capture_output=True, text=True).stdout)
        r = _sweep({**env, "E2E_TERM_WAIT": "1"}, f"_e2e_stop_procs {zombie}")
        assert r.returncode != 0
        assert "survived SIGKILL" in r.stderr
    finally:
        parent.kill()
        parent.wait()


def test_the_live_socket_dir_is_never_a_temp_leftover(tmp_path):
    parent = Path(tempfile.mkdtemp(prefix="sw-", dir="/tmp")).resolve()
    try:
        softnet = parent / "devm-e2e-softnet-1"
        softnet.mkdir()
        env = {**sandbox_home_env(tmp_path.resolve()), "E2E_SELFTEST_SOFTNET_DIR": str(softnet),
               "TMPDIR": str(parent)}
        r = _sweep(env, "_e2e_slot_leftovers")
        assert r.returncode == 0, r.stderr
        assert str(softnet) not in r.stdout
    finally:
        shutil.rmtree(parent)


def test_a_daemon_creating_the_lock_during_the_check_is_not_a_stray(slot):
    rundir, _, _, env, procs = slot
    daemon_dir = rundir / "mutagen" / "data" / "daemon"
    daemon_dir.mkdir(parents=True)
    lock, trigger, ready = daemon_dir / "daemon.lock", rundir / "trigger", rundir / "ready"
    # The slot's first daemon: it creates and opens the lock only once
    # the check has listed it.
    p = subprocess.Popen(["perl", "-e", r'''
        $0 = "mutagen daemon run";
        sleep 0.05 until -e $ARGV[1];
        open(my $held, ">>", $ARGV[0]) or die;
        open(my $r, ">", $ARGV[2]); close $r;
        sleep 1 while 1;
    ''', str(lock), str(trigger), str(ready)])
    procs.append(p)
    assert _wait(lambda: subprocess.run(["ps", "-o", "command=", "-p", str(p.pid)],
                                        capture_output=True, text=True).stdout.startswith("mutagen daemon run"))
    script = (f'pgrep() {{ command pgrep "$@"; local rc=$?; touch "{trigger}"; '
              f'while [ ! -e "{ready}" ]; do sleep 0.05; done; return $rc; }}; _e2e_slot_leftovers')
    r = _sweep(env, script)
    assert r.returncode == 0, r.stderr
    assert "mutagen" not in r.stdout, r.stdout


def test_kept_files_of_e2e_projects_go_and_are_recorded_as_leaked(slot):
    rundir, _, _, env, _ = slot
    (rundir / "secrets").mkdir()
    (rundir / "ssh").mkdir()
    kept = [
        rundir / "e2e-peer-1a2b-peer",
        rundir / "secrets" / "e2e-peer-1a2b",
        rundir / "ssh" / "e2e-peer-1a2b.jump.priv",
        rundir / "ssh" / "e2e-peer-1a2b.jump.pub",
    ]
    (kept[0] / "Hello-World").mkdir(parents=True)
    (kept[1]).mkdir()
    (kept[1] / "TOKEN").write_text("x")
    kept[2].write_text("priv")
    kept[3].write_text("pub")
    # Not an e2e project's: the daemon's test-hook dir, the slot's own
    # dirs and files, and another project's files.
    stays = [
        rundir / "e2e-test-hooks",
        rundir / "state",
        rundir / "myproj",
        rundir / "secrets" / "myproj",
        rundir / "ssh" / "jump-host-key",
        rundir / "ssh" / "myproj.jump.priv",
    ]
    for p in stays:
        if p.parent == rundir:
            p.mkdir()
        else:
            p.write_text("x")
    r = _sweep(env, "purge_e2e_slot_leftovers || exit 9; e2e_report_leaks")
    assert r.returncode == 1, r.stderr
    leaked = r.stderr.split("run leaked", 1)[1]
    for p in kept:
        assert f"kept\t{p}" in leaked, r.stderr
        assert not p.exists(), p
    for p in stays:
        assert p.exists(), p
        assert str(p) not in r.stderr


def _record(folders: Path, key: str, project: str) -> Path:
    p = folders / f"{key}.json"
    p.write_text(f'{{"project":"{project}","mac_cwd":"/x","released":true}}')
    return p


def test_this_runs_project_logs_and_folder_records_are_leaked(slot):
    rundir, _, tmpdir, env, _ = slot
    stores = Path(env["HOME"]) / "Library" / "Logs" / "devm-e2e" / "store"
    folders = rundir / "state" / "folders"
    folders.mkdir(parents=True)
    (folders / ".lock").touch()
    scope = tmpdir / "devm-e2e-scope.XXXX"
    scope.touch()
    reg = tmpdir / "devm-e2e-reg.XXXX"
    # e2e-a-1a2b's and e2e-b-3c4d-peer's tests failed; e2e-a-1a2b-peer
    # and e2e-b-3c4d share a prefix with them.
    reg.write_text("evidence\te2e-a-1a2b\nevidence\te2e-b-3c4d-peer\n")
    t = scope.stat().st_mtime

    def log(name: str, delta: float, segment_delta: float | None = None) -> Path:
        p = stores / name
        p.mkdir(parents=True)
        seg = p / "00000001.jsonl"
        seg.write_text("{}\n")
        sd = delta if segment_delta is None else segment_delta
        os.utime(seg, (t + sd, t + sd))
        os.utime(p, (t + delta, t + delta))
        return p

    def record(key: str, project: str, delta: float) -> Path:
        p = _record(folders, key, project)
        os.utime(p, (t + delta, t + delta))
        return p

    leaked = [
        record("1-2", "e2e-a-1a2b-peer", 5),
        log("e2e-a-1a2b-peer-proxy", 5),
        log("e2e-b-3c4d-proxy", 5),
        # Created before the run, written to during it.
        log("e2e-c-5e6f-proxy", -5, segment_delta=5),
    ]
    stays = [
        # The failed test's evidence.
        log("e2e-a-1a2b-proxy", 5),
        # Earlier runs' store and record.
        log("e2e-old-0000-proxy", -5),
        record("1-3", "e2e-old-0000", -5),
        # Not an e2e project's.
        record("1-4", "myproj", 5),
        log("daemon", 5),
        log("myproj-proxy", 5),
        folders / ".lock",
    ]

    renv = {**env, "E2E_REGISTRY": str(reg), "E2E_RUN_SCOPE": str(scope)}
    r = _sweep(renv, "purge_e2e_slot_leftovers || exit 9; e2e_report_leaks")
    assert r.returncode == 1, r.stderr
    found = r.stderr.split("run leaked", 1)[1]
    assert f"folder\t{leaked[0]}" in found, r.stderr
    for p in leaked[1:]:
        assert f"log\t{p}" in found, r.stderr
    for p in leaked:
        assert not p.exists(), p
    for p in stays:
        assert p.exists(), p
        assert f"\t{p}\n" not in r.stderr + "\n", r.stderr


def test_without_a_run_scope_logs_and_folder_records_are_not_looked_for(slot):
    rundir, _, _, env, _ = slot
    stores = Path(env["HOME"]) / "Library" / "Logs" / "devm-e2e" / "store"
    folders = rundir / "state" / "folders"
    folders.mkdir(parents=True)
    rec = _record(folders, "1-2", "e2e-a-1a2b")
    log = stores / "e2e-a-1a2b-proxy"
    log.mkdir(parents=True)
    (log / "00000001.jsonl").write_text("{}\n")
    r = _sweep(env, "_e2e_slot_leftovers")
    assert r.returncode == 0, r.stderr
    assert r.stdout == "", r.stdout
    assert rec.exists() and log.exists()
