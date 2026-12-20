"""Pin: `tart exec -i NAME bash -s` reads stdin; without `-i`, it doesn't.

The daemon's guest commands rely on both halves. With stdin, they pass
`-i` and stream it to the guest command: the guest exec
(internal/sandbox/tart/guestexec.go, which adds `-i` exactly when a
command has stdin), `Tart.ExecStdin` and `Tart.ExecBinary` (internal/
sandbox/tart/tart.go), the image builder's
`tart exec -i sudo bash -s < provision-base.sh` (internal/image/
builder.go tartExecStdin) and tart-mutagen-ssh's agent transport.
Without stdin, the guest exec leaves `-i` out and counts on the command
getting none, so it never waits on the daemon's stdin. If `-i` ever
stops forwarding stdin, those break silently (bash starts with no
script to read).
"""
import subprocess

import pytest


@pytest.mark.contract
def test_tart_exec_dash_i_forwards_stdin(inspector_vm):
    r = subprocess.run(
        ["tart", "exec", "-i", inspector_vm.name, "bash", "-s"],
        input=b"echo from-stdin\n",
        capture_output=True, timeout=30,
    )
    assert r.returncode == 0, f"exec failed: {r.stderr.decode()}"
    assert "from-stdin" in r.stdout.decode(), \
        f"stdin not forwarded; stdout={r.stdout.decode()!r}"


@pytest.mark.contract
def test_tart_exec_without_dash_i_drops_stdin(inspector_vm):
    # Without -i, stdin is closed: bash -s reads nothing and exits 0
    # with no output.
    r = subprocess.run(
        ["tart", "exec", inspector_vm.name, "bash", "-s"],
        input=b"echo from-stdin\n",
        capture_output=True, timeout=30,
    )
    assert r.returncode == 0
    assert "from-stdin" not in r.stdout.decode(), \
        "stdin WAS forwarded without -i (contract changed?)"
