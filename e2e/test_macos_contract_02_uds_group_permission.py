"""Pin: a root-owned Unix socket with mode 0660 admits exactly the members
of its group.

devm's root helper listens on a socket it chmods 0660 and chgrps to devm's
group (cmd/devm-helper/main.go:112-121); that is the helper's whole access
control. A user outside the group must get EACCES on connect, and the same
user must get through once the socket's group is one they belong to.

The server is a root Python process the test starts with `sudo -n`; the
socket lives in a fresh devmcontract-* temp directory the test owns.
"""
from __future__ import annotations

import grp
import os
import pwd
import select
import shutil
import socket
import subprocess
import sys
from pathlib import Path

import pytest

from helpers.macos_system import make_workdir, require_sudo, stop_sudo, sudo

pytestmark = pytest.mark.contract_system

_SERVER = r"""
import grp, os, socket, sys
path, group = sys.argv[1], sys.argv[2]
s = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
s.bind(path)
os.chmod(path, 0o660)
os.chown(path, 0, grp.getgrnam(group).gr_gid)
s.listen(4)
print("READY", flush=True)
while True:
    c, _ = s.accept()
    c.sendall(b"ok")
    c.close()
"""


def _groups() -> tuple[str, str]:
    """(a group that lists the test user as a member, a group they are not in).

    The member group is an explicitly listed membership, the way
    `devm install` adds the user to devm's group."""
    user = pwd.getpwuid(os.getuid()).pw_name
    mine = set(os.getgroups())
    member = next(
        (g.gr_name for g in grp.getgrall()
         if user in g.gr_mem and g.gr_gid != os.getgid()
         and not g.gr_name.startswith("_devm")),
        None,
    )
    outsider = next(
        (g.gr_name for g in grp.getgrall()
         if g.gr_gid not in mine and g.gr_name.startswith("_")
         and not g.gr_name.startswith("_devm")),
        None,
    )
    if member is None:
        pytest.fail(f"no group (other than the primary and _devm*) lists {user!r} as a member")
    if outsider is None:
        pytest.fail(f"no _-prefixed group (other than _devm*) that {user!r} is outside of")
    return member, outsider


def _connect(path: Path) -> bytes:
    c = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        c.settimeout(5)
        c.connect(str(path))
        return c.recv(16)
    finally:
        c.close()


def test_uds_0660_admits_only_its_group():
    require_sudo()
    member, outsider = _groups()
    workdir = make_workdir()
    path = workdir / "s.sock"
    server = None
    try:
        server = subprocess.Popen(
            ["sudo", "-n", sys.executable, "-I", "-c", _SERVER, str(path), outsider],
            stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True,
            stdin=subprocess.DEVNULL,
        )
        # A server that never starts must not hang the test on readline.
        if not select.select([server.stdout], [], [], 30)[0]:
            stop_sudo(server)
            pytest.fail(f"socket server printed nothing within 30s: {server.stderr.read()!r}")
        ready = server.stdout.readline()
        if ready != "READY\n":
            server.wait(timeout=10)
            pytest.fail(f"socket server did not start: {server.stderr.read()!r}")
        st = path.stat()
        assert st.st_uid == 0 and grp.getgrgid(st.st_gid).gr_name == outsider
        assert st.st_mode & 0o777 == 0o660

        with pytest.raises(PermissionError):
            _connect(path)

        chgrp = sudo("chgrp", member, str(path))
        assert chgrp.returncode == 0, chgrp.stderr
        assert _connect(path) == b"ok"
    finally:
        try:
            if server is not None:
                stop_sudo(server)
        finally:
            # The directory is the test user's, so the root-owned socket
            # entry in it can be unlinked without sudo.
            shutil.rmtree(workdir)
