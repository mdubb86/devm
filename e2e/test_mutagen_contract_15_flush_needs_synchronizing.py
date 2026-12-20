"""Pin: `mutagen sync flush` is refused while a session is not
synchronizing, and accepted once it reports watching.
`mutagen sync resume` on an unpaused, disconnected session reconnects it.

Every devm flush goes through mutagen.CLI.Flush, which resumes the
session and waits for a status mutagen.Status.Synchronizing accepts
before flushing, because mutagen v0.18.1 refuses a flush with "session is
not currently able to synchronize" until its sync loop is running: a
session whose guest was down when it last tried to connect waits out a
15 s reconnect interval in that state, and the resume reconnects it at
once.

The beta is reached through a fake `ssh` in MUTAGEN_SSH_PATH that runs the
command mutagen sends (the agent, HOME-relative) locally, from a fake home
holding the darwin_arm64 agent from bin/mutagen-agents.tar.gz, while a gate
file exists, and fails as an unreachable host does while it does not.

Hermetic: bin/mutagen on its own temp MUTAGEN_DATA_DIRECTORY, stopped
afterwards; nothing touches the user's mutagen daemon or sessions.
"""
from __future__ import annotations

import platform
import sys
import tarfile
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc
from helpers.wait import wait_until

pytestmark = pytest.mark.contract

_NOT_SYNCHRONIZING = "session is not currently able to synchronize"


def _status(data_dir: Path) -> str:
    return mc.sync_list(data_dir)[0]["status"]


def test_flush_needs_a_synchronizing_session(tmp_path: Path):
    if platform.system() != "Darwin" or platform.machine() != "arm64":
        pytest.skip("the fake remote runs the darwin_arm64 agent")
    gate = tmp_path / "reachable"
    home = tmp_path / "home"
    agent = home / ".mutagen" / "agents" / "0.18.1" / "mutagen-agent"
    agent.parent.mkdir(parents=True)
    with tarfile.open(mc.agents_bundle_path()) as tar:
        member = tar.extractfile("darwin_arm64")
        assert member is not None, "the agent bundle has no darwin_arm64 agent"
        agent.write_bytes(member.read())
    agent.chmod(0o755)

    fake_dir = tmp_path / "fake-ssh"
    fake_dir.mkdir()
    fake = fake_dir / "ssh"
    fake.write_text(
        f"#!{sys.executable}\n"
        "import os, sys\n"
        "args = [a for a in sys.argv[1:] if not a.startswith('-o')]\n"
        f"if not os.path.exists({str(gate)!r}):\n"
        "    sys.stderr.write('ssh: connect to host: Connection refused\\n')\n"
        "    sys.exit(255)\n"
        f"os.chdir({str(home)!r})\n"
        f"os.environ['HOME'] = {str(home)!r}\n"
        "os.execvp('sh', ['sh', '-c', args[1]])\n"
    )
    fake.chmod(0o755)
    alpha = tmp_path / "alpha"
    alpha.mkdir()
    (alpha / "f").write_text("x")
    beta = tmp_path / "beta"

    with mc.daemon(env={"MUTAGEN_SSH_PATH": str(fake_dir)}) as data_dir:
        gate.touch()
        mc.run(
            ["sync", "create", "--name", "contract15", str(alpha), f"devm@devm-contract15:{beta}"],
            data_dir=data_dir, timeout=60,
        )
        sid = mc.sync_list(data_dir)[0]["identifier"]

        # Disconnect it, unpaused: the reconnect fails, so mutagen waits
        # out its reconnect interval.
        gate.unlink()
        mc.run(["sync", "pause", sid], data_dir=data_dir, timeout=60)
        r = mc.run(["sync", "resume", sid], data_dir=data_dir, check=False, timeout=60)
        assert r.returncode != 0, "resume connected to an unreachable beta"
        session = mc.sync_list(data_dir)[0]
        assert session["paused"] is False
        assert session["status"] in ("disconnected", "connecting-alpha", "connecting-beta"), session["status"]

        r = mc.run(["sync", "flush", sid], data_dir=data_dir, check=False, timeout=60)
        assert r.returncode != 0, "flush accepted on a session that is not synchronizing"
        assert _NOT_SYNCHRONIZING in r.stderr, r.stderr

        # A resume reconnects it at once; once it reports watching or
        # later, the flush is accepted.
        gate.touch()
        mc.run(["sync", "resume", sid], data_dir=data_dir, timeout=60)
        wait_until(lambda: _status(data_dir) == "watching",
                   "the resumed session reports watching", timeout=10)
        r = mc.run(["sync", "flush", sid], data_dir=data_dir, check=False, timeout=60)
        assert r.returncode == 0, f"flush refused on a synchronizing session: {r.stderr!r}"
        assert (beta / "f").read_text() == "x", "the flush did not sync alpha's file"
        mc.run(["sync", "terminate", sid], data_dir=data_dir, timeout=60)
