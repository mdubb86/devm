"""165: `devm volume export` writes a volume to a tar file on the Mac and
`devm volume import` fills a volume from a tar file or a Mac folder.

Against one running project with a repo and five volumes, one nested in another:

  A. A volume holding a root:root 0600 file, a devm file and an absolute
     symlink exports, and imports into an empty volume with the same
     owners, modes and link target.
  B. An import into a volume that holds data is refused; --replace
     without --yes from a non-terminal is refused; --replace --yes
     empties the volume and imports.
  C. A Mac folder imports with its files owned by devm:devm, their modes
     kept and a symlink kept as a link.
  D. A repo refuses a folder that is not a git checkout, --replace or
     not; its own export, a checkout, is refused plainly while it holds
     its clone and taken with --replace --yes.
  E. A volume with another mounted inside it refuses an import, even
     with --replace --yes, and the inner volume's files stay.

If A shows root-owned files as devm's: the tar-file import dropped
owners. If B's refusal is missing: the guest script's emptiness check
did not run.
"""
from __future__ import annotations

import os
import subprocess

import pytest

pytestmark = pytest.mark.devm


def _guest(devm, workspace, script: str) -> str:
    r = subprocess.run(
        [devm.path, "exec", "bash", "-c", script],
        cwd=str(workspace.path), capture_output=True, timeout=120,
    )
    assert r.returncode == 0, f"guest script failed:\n{script}\n{r.stderr.decode()}"
    return r.stdout.decode()


def _listing(devm, workspace, path: str) -> list[str]:
    """Every entry below path: relative name, owner:group, mode, type."""
    out = _guest(devm, workspace, f"sudo find {path} -mindepth 1 -printf '%P %u:%g %m %y\\n' | sort")
    return out.splitlines()


def _volume(devm, workspace, *args: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        [devm.path, "volume", *args],
        cwd=str(workspace.path), stdin=subprocess.DEVNULL,
        capture_output=True, timeout=300,
    )


def _ok(r: subprocess.CompletedProcess, what: str) -> None:
    assert r.returncode == 0, f"{what} failed:\n{r.stderr.decode()}"


@pytest.mark.slow
@pytest.mark.timeout(1500)
def test_volume_import_export(devm, workspace, sandbox_name, tmp_path):
    repo_path = f"/home/devm/{workspace.bare_repo_label()}"
    workspace.write_devmyaml(volumes={
        "src": "/home/devm/src", "dst": "/home/devm/dst", "fold": "/home/devm/fold",
        "outer": "/home/devm/outer", "inner": "/home/devm/outer/inner",
    })
    devm.approve()
    r = subprocess.run(
        [devm.path, "start"], cwd=str(workspace.path),
        capture_output=True, timeout=600,
    )
    _ok(r, "start")

    # A. Export a volume with a root-only file, import it into an empty one.
    _guest(devm, workspace,
           "set -e\n"
           "mkdir -p /home/devm/src/sub\n"
           "echo hi > /home/devm/src/sub/mine.txt\n"
           "chmod 0640 /home/devm/src/sub/mine.txt\n"
           "echo secret | sudo tee /home/devm/src/root.txt >/dev/null\n"
           "sudo chown root:root /home/devm/src/root.txt\n"
           "sudo chmod 0600 /home/devm/src/root.txt\n"
           "mkdir -p /home/devm/src/venv/bin\n"
           "ln -s /usr/bin/python3 /home/devm/src/venv/bin/python\n")
    archive = tmp_path / "src.tar"
    _ok(_volume(devm, workspace, "export", "src", str(archive)), "export src")
    assert archive.is_file() and archive.stat().st_size > 0
    assert sorted(p.name for p in tmp_path.iterdir()) == ["src.tar"], "export left its temporary file"

    _ok(_volume(devm, workspace, "import", "dst", str(archive)), "import into empty dst")
    src_listing = _listing(devm, workspace, "/home/devm/src")
    assert "root.txt root:root 600 f" in src_listing, src_listing
    assert "sub/mine.txt devm:devm 640 f" in src_listing, src_listing
    assert "venv/bin/python devm:devm 777 l" in src_listing, src_listing
    assert _listing(devm, workspace, "/home/devm/dst") == src_listing
    assert _guest(devm, workspace, "readlink /home/devm/dst/venv/bin/python").strip() == "/usr/bin/python3"

    # B. A volume holding data refuses; --replace needs --yes off a TTY;
    # --replace --yes empties it first.
    _guest(devm, workspace, "echo stale > /home/devm/dst/stale.txt")
    r = _volume(devm, workspace, "import", "dst", str(archive))
    assert r.returncode != 0, "import into a non-empty volume did not refuse"
    assert "volume dst already holds data; pass --replace to empty it first" in r.stderr.decode(), r.stderr.decode()

    r = _volume(devm, workspace, "import", "dst", str(archive), "--replace")
    assert r.returncode != 0, "--replace without --yes from a non-terminal did not refuse"
    assert "stdin is not a terminal; pass --yes" in r.stderr.decode(), r.stderr.decode()
    assert "stale.txt" in _guest(devm, workspace, "ls /home/devm/dst")

    _ok(_volume(devm, workspace, "import", "dst", str(archive), "--replace", "--yes"), "import --replace --yes")
    assert _listing(devm, workspace, "/home/devm/dst") == src_listing

    # C. A Mac folder: devm-owned, modes kept, symlinks as links.
    folder = tmp_path / "folder"
    (folder / "private").mkdir(parents=True)
    (folder / "run.sh").write_text("#!/bin/sh\n")
    os.chmod(folder / "run.sh", 0o755)
    (folder / "private" / "key").write_text("k")
    os.chmod(folder / "private" / "key", 0o600)
    os.chmod(folder / "private", 0o700)
    os.symlink("run.sh", folder / "link")
    _ok(_volume(devm, workspace, "import", "fold", str(folder)), "folder import")
    assert _listing(devm, workspace, "/home/devm/fold") == [
        "link devm:devm 777 l",
        "private devm:devm 700 d",
        "private/key devm:devm 600 f",
        "run.sh devm:devm 755 f",
    ]
    assert _guest(devm, workspace, "readlink /home/devm/fold/link").strip() == "run.sh"

    # D. A repo's volume must hold a checkout: a folder that is not one is
    # refused on the Mac, --replace or not, and the clone is kept. A tar
    # of the repo, as export writes it, is a checkout: a plain import
    # refuses the volume holding its clone, --replace --yes takes it.
    for args in ([], ["--replace", "--yes"]):
        r = _volume(devm, workspace, "import", "main", str(folder), *args)
        assert r.returncode != 0, f"import of a non-checkout into a repo did not refuse ({args})"
        assert "repo main must hold a git checkout" in r.stderr.decode(), r.stderr.decode()
    repo_listing = _listing(devm, workspace, repo_path)
    repo_archive = tmp_path / "main.tar"
    _ok(_volume(devm, workspace, "export", "main", str(repo_archive)), "export main")
    r = _volume(devm, workspace, "import", "main", str(repo_archive))
    assert r.returncode != 0, "import into a repo holding its clone did not refuse"
    assert "volume main already holds data; pass --replace to empty it first" in r.stderr.decode(), r.stderr.decode()
    _ok(_volume(devm, workspace, "import", "main", str(repo_archive), "--replace", "--yes"), "repo import --replace --yes")
    assert _listing(devm, workspace, repo_path) == repo_listing

    # E. A volume with another mounted inside it refuses, even with
    # --replace --yes, and the inner volume keeps its files.
    _guest(devm, workspace, "echo kept > /home/devm/outer/inner/kept.txt")
    r = _volume(devm, workspace, "import", "outer", str(folder), "--replace", "--yes")
    assert r.returncode != 0, "import into a volume with another mounted inside did not refuse"
    assert ("volume outer has other volumes mounted inside it (/home/devm/outer/inner); "
            "devm volume import can't fill it") in r.stderr.decode(), r.stderr.decode()
    assert _guest(devm, workspace, "cat /home/devm/outer/inner/kept.txt").strip() == "kept"
