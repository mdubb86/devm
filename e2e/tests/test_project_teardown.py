"""Offline tests for e2e/helpers/project_teardown.py: which files an e2e
project's teardown removes, that it removes none of them while the
project left residue, and that its log store follows the test's
outcome."""
from __future__ import annotations

import subprocess
from pathlib import Path

import pytest

from helpers import project_teardown, slot
from helpers.project_teardown import ProjectTeardownError
from helpers.selftest_stubs import point_slot_at

pytestmark = pytest.mark.selftest

PROJECT = "e2e-proj-1a2b"


@pytest.fixture
def rundir(tmp_path: Path, monkeypatch) -> Path:
    point_slot_at(monkeypatch, tmp_path)
    d = slot.RUNTIME_DIR
    (slot.project_secrets_dir(PROJECT)).mkdir(parents=True)
    (slot.project_secrets_dir(PROJECT) / "TOKEN").write_text("x")
    (d / PROJECT / "Hello-World").mkdir(parents=True)
    priv, pub = slot.jump_key_paths(PROJECT)
    priv.parent.mkdir(parents=True)
    priv.write_text("priv")
    pub.write_text("pub")
    # Another project's files, which must stay.
    (d / "e2e-other-3c4d").mkdir()
    slot.project_secrets_dir("e2e-other-3c4d").mkdir()
    slot.jump_key_paths("e2e-other-3c4d")[0].write_text("priv")
    folders = slot.FOLDER_RECORDS_DIR
    folders.mkdir(parents=True)
    (folders / ".lock").touch()
    (folders / "1-2.json").write_text(f'{{"project":"{PROJECT}","released":true}}')
    (folders / "1-3.json").write_text('{"project":"e2e-other-3c4d"}')
    # The peer's name has PROJECT as a prefix.
    for project in (PROJECT, f"{PROJECT}-peer", "e2e-other-3c4d"):
        store = slot.project_log_store(project)
        store.mkdir(parents=True)
        (store / "00000001.jsonl").write_text("{}\n")
    monkeypatch.setattr(project_teardown, "_logs_awaiting_outcome", [])
    monkeypatch.setattr(project_teardown, "_registered_this_test", [])
    reg = tmp_path / "reg"
    reg.touch()
    monkeypatch.setenv("E2E_REGISTRY", str(reg))
    return d


def _others(d: Path) -> list[Path]:
    return [d / "e2e-other-3c4d", slot.project_secrets_dir("e2e-other-3c4d"),
            slot.jump_key_paths("e2e-other-3c4d")[0],
            slot.FOLDER_RECORDS_DIR / "1-3.json", slot.FOLDER_RECORDS_DIR / ".lock",
            slot.project_log_store(f"{PROJECT}-peer"),
            slot.project_log_store("e2e-other-3c4d")]


def _project_logs() -> list[Path]:
    return [slot.project_log_store(PROJECT)]


def _evidence() -> list[str]:
    reg = Path(project_teardown.registry._path())
    lines = reg.read_text().splitlines()
    return [line for line in lines if line.startswith("evidence\t")]


def _fake_teardown(monkeypatch, residue: list[str] | Exception) -> None:
    done = subprocess.CompletedProcess(args=[], returncode=0, stdout="", stderr="")
    monkeypatch.setattr(project_teardown.subprocess, "run", lambda *a, **k: done)

    def fake_residue(project_id: str) -> list[str]:
        if isinstance(residue, Exception):
            raise residue
        return residue

    monkeypatch.setattr(project_teardown, "project_residue", fake_residue)


def test_a_clean_teardown_removes_the_kept_files(rundir, monkeypatch):
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    for p in project_teardown.kept_paths(PROJECT):
        assert not p.exists(), p
    assert not (slot.FOLDER_RECORDS_DIR / "1-2.json").exists()
    # The logs wait for the test's outcome, as evidence until then.
    for p in _project_logs():
        assert p.exists(), p
    assert _evidence() == [f"evidence\t{PROJECT}"]
    for p in _others(rundir):
        assert p.exists(), p


def test_a_passing_tests_project_logs_go(rundir, monkeypatch):
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    project_teardown.settle_project_logs(test_passed=True)
    for p in _project_logs():
        assert not p.exists(), p
    for p in _others(rundir):
        assert p.exists(), p
    assert _evidence() == []


def test_a_failing_tests_project_logs_stay_as_evidence(rundir, monkeypatch):
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    project_teardown.settle_project_logs(test_passed=False)
    for p in _project_logs():
        assert p.exists(), p
    assert _evidence() == [f"evidence\t{PROJECT}"]


@pytest.mark.parametrize("residue", [
    ["tart VM e2e-proj-1a2b"],
    RuntimeError("pgrep failed"),
])
def test_residue_keeps_every_file_and_raises(rundir, monkeypatch, residue):
    _fake_teardown(monkeypatch, residue)
    with pytest.raises(ProjectTeardownError) as e:
        project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    assert PROJECT in str(e.value)
    for p in project_teardown.kept_paths(PROJECT) + _project_logs():
        assert p.exists(), p
    assert (slot.FOLDER_RECORDS_DIR / "1-2.json").exists()
    assert _evidence() == [f"evidence\t{PROJECT}"]
    project_teardown.settle_project_logs(test_passed=True)
    for p in _project_logs():
        assert p.exists(), p


def test_a_project_with_no_kept_files_is_fine(rundir, monkeypatch):
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project(
        "devm", rundir, "e2e-never-started-0000", timeout=1,
    )
    for p in project_teardown.kept_paths(PROJECT):
        assert p.exists(), p


@pytest.mark.parametrize("project_id", [
    "myproj", "e2e-", "e2e-X-1a2b", "e2e-x/../../devm", "e2e-x/..", "../e2e-x",
    "e2e-x_1", "e2e-x\n",
])
def test_refuses_a_non_e2e_project_id(rundir, project_id):
    (rundir / "myproj").mkdir()
    (rundir / "e2e-x").mkdir()
    for call in (project_teardown.remove_kept_paths, project_teardown.register_project):
        with pytest.raises(ValueError, match="non-e2e project id"):
            call(project_id)
    assert (rundir / "myproj").exists() and (rundir / "e2e-x").exists()
    assert _evidence() == []


def test_refuses_a_project_whose_path_leaves_the_slot(rundir, tmp_path):
    # A secrets dir that is a symlink out of the slot.
    outside = tmp_path / "elsewhere"
    (outside / PROJECT).mkdir(parents=True)
    slot.SECRETS_DIR.rename(tmp_path / "old-secrets")
    slot.SECRETS_DIR.symlink_to(outside)
    with pytest.raises(ValueError, match="outside"):
        project_teardown.remove_kept_paths(PROJECT)
    assert (outside / PROJECT).exists()


def test_a_read_only_mirror_is_opened_up_and_removed(rundir, monkeypatch):
    # A Go module cache: read-only dirs, one not even listable.
    mod = rundir / PROJECT / "Hello-World" / "go" / "pkg" / "mod"
    (mod / "m@v1").mkdir(parents=True)
    (mod / "m@v1" / "f.go").write_text("package m")
    (mod / "sealed").mkdir()
    (mod / "sealed" / "g").touch()
    (mod / "m@v1").chmod(0o555)
    (mod / "sealed").chmod(0o000)
    mod.chmod(0o555)
    _fake_teardown(monkeypatch, [])
    try:
        project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
        assert not (rundir / PROJECT).exists()
    finally:
        if (rundir / PROJECT).exists():
            subprocess.run(["chmod", "-R", "u+rwX", str(rundir / PROJECT)])


def test_an_interrupted_tests_project_logs_stay_as_evidence(rundir, monkeypatch):
    # A Ctrl-C or SIGTERM ends the session with fixtures torn down from
    # pytest_sessionfinish: the project is torn down, but nothing settles
    # its logs.
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    for p in _project_logs():
        assert p.exists(), p
    assert _evidence() == [f"evidence\t{PROJECT}"]


# A failed teardown fails the test, which keeps the logs as evidence.
# Should the test pass anyway, the logs, never queued, stay for the
# end-of-run sweep to report.
_OUTCOMES = pytest.mark.parametrize("test_passed", [False, True])


@_OUTCOMES
def test_a_timed_out_teardown_keeps_every_file(rundir, monkeypatch, test_passed):
    def timeout(*a, **k):
        raise subprocess.TimeoutExpired(a[0], 1)

    monkeypatch.setattr(project_teardown.subprocess, "run", timeout)
    with pytest.raises(subprocess.TimeoutExpired):
        project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    assert _evidence() == [f"evidence\t{PROJECT}"]
    project_teardown.settle_project_logs(test_passed=test_passed)
    for p in project_teardown.kept_paths(PROJECT) + _project_logs():
        assert p.exists(), p
    assert _evidence() == ([] if test_passed else [f"evidence\t{PROJECT}"])


@_OUTCOMES
def test_a_removal_error_keeps_the_logs(rundir, monkeypatch, test_passed):
    # A folder record that is not one fails the removal.
    (slot.FOLDER_RECORDS_DIR / "9-9.json").write_text("{}")
    _fake_teardown(monkeypatch, [])
    with pytest.raises(KeyError):
        project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    assert _evidence() == [f"evidence\t{PROJECT}"]
    project_teardown.settle_project_logs(test_passed=test_passed)
    for p in _project_logs():
        assert p.exists(), p
    assert _evidence() == ([] if test_passed else [f"evidence\t{PROJECT}"])


def test_a_log_that_cannot_be_removed_keeps_its_evidence(rundir, monkeypatch):
    _fake_teardown(monkeypatch, [])
    project_teardown.teardown_project("devm", rundir, PROJECT, timeout=1)
    slot.LOG_STORE_ROOT.chmod(0o500)
    try:
        with pytest.raises(PermissionError):
            project_teardown.settle_project_logs(test_passed=True)
    finally:
        slot.LOG_STORE_ROOT.chmod(0o700)
    assert _evidence() == [f"evidence\t{PROJECT}"]
    # Nothing is left for the next test's outcome to settle.
    project_teardown.settle_project_logs(test_passed=True)
    assert _evidence() == [f"evidence\t{PROJECT}"]


def test_a_passing_test_that_bypassed_the_helper_leaves_its_logs_unclaimed(rundir):
    # Registered when it was created, then torn down without the helper.
    project_teardown.register_project(PROJECT)
    project_teardown.settle_project_logs(test_passed=True)
    assert _evidence() == []
    # Left for the end-of-run sweep to report as leaked.
    for p in _project_logs():
        assert p.exists(), p


# A daemon stuck holding the folder records' lock fails the teardown,
# bounded, naming the lock, instead of hanging the fixture.
def test_a_held_folder_records_lock_fails_bounded(rundir, monkeypatch):
    import fcntl

    monkeypatch.setattr(project_teardown, "RECORDS_LOCK_TIMEOUT", 0.5)
    with open(slot.FOLDER_RECORDS_DIR / ".lock", "a") as held:
        fcntl.flock(held, fcntl.LOCK_EX)
        with pytest.raises(project_teardown.FolderRecordsLockError, match="folder records' lock"):
            project_teardown.remove_kept_paths(PROJECT)
    assert (slot.FOLDER_RECORDS_DIR / "1-2.json").exists(), "nothing removed under a lock it did not get"
