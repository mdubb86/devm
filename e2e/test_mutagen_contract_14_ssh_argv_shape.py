"""Pin: the argv mutagen passes to the `ssh` binary in MUTAGEN_SSH_PATH.

devm points MUTAGEN_SSH_PATH at its tart-mutagen-ssh shim, whose
parseSSHArgs (cmd/tart-mutagen-ssh/main.go) skips `-o*` flags, takes the
first positional as `user@host`, and treats the rest as the remote
command. Observed with mutagen v0.18.1 for a `devm@devm-<vm>:<path>` beta:

  - three single-argument `-oKEY=VAL` flags, then `devm@devm-<vm>`;
  - the remote command arrives as ONE argument
    (`.mutagen/agents/0.18.1/mutagen-agent synchronizer --log-level=info`),
    HOME-relative; the shim tokenises it itself;
  - the beta's path is not on the argv at all.

A recording fake `ssh` writes its argv and exits 1, so mutagen gives up
after the one attempt. e2e/fixtures/mutagen_ssh_argv.json is the single
record of that argv: this test compares the live argv to it, and
cmd/tart-mutagen-ssh/argv_fixture_test.go feeds the same file to
parseSSHArgs. The fake's own path (argv[0]) is run-specific and is not
recorded; the host is fixed by the fixture's `beta`.

Hermetic: bin/mutagen on its own temp MUTAGEN_DATA_DIRECTORY, stopped
afterwards; nothing touches the user's mutagen daemon or sessions.
"""
from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

from helpers import mutagen_contract as mc

pytestmark = pytest.mark.contract

FIXTURE = Path(__file__).resolve().parent / "fixtures" / "mutagen_ssh_argv.json"


def test_mutagen_ssh_argv_matches_fixture(tmp_path: Path):
    fixture = json.loads(FIXTURE.read_text())
    record = tmp_path / "argv.jsonl"
    fake_dir = tmp_path / "fake-ssh"
    fake_dir.mkdir()
    fake = fake_dir / "ssh"
    fake.write_text(
        f"#!{sys.executable}\n"
        "import json, sys\n"
        f"with open({str(record)!r}, 'a') as f:\n"
        "    f.write(json.dumps(sys.argv[1:]) + '\\n')\n"
        "sys.exit(1)\n"
    )
    fake.chmod(0o755)
    alpha = tmp_path / "alpha"
    alpha.mkdir()

    with mc.daemon(env={"MUTAGEN_SSH_PATH": str(fake_dir)}) as data_dir:
        r = mc.run(
            ["sync", "create", "--name", "contract14", str(alpha), fixture["beta"]],
            data_dir=data_dir, check=False, timeout=60,
        )
    assert r.returncode != 0, "sync create succeeded against a fake ssh that always exits 1"
    assert record.exists(), (
        f"mutagen never ran the ssh in MUTAGEN_SSH_PATH. stderr={r.stderr!r}"
    )
    calls = [json.loads(line) for line in record.read_text().splitlines()]
    assert calls[0] == fixture["argv"], (
        f"mutagen's ssh argv changed.\n  live:    {calls[0]}\n  fixture: {fixture['argv']}"
    )
