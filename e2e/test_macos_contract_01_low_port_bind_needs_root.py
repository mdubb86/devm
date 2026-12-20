"""Pin: an unprivileged process cannot bind 127.0.0.1:80 on macOS.

softnet runs as the daemon's user, so the ingress opens ports below 1024
through the root helper instead of binding them itself
(internal/softnet/ingress.go:71-83). If this bind ever succeeds, the root
helper may no longer be needed.
"""
from __future__ import annotations

import os
import socket

import pytest

pytestmark = pytest.mark.contract


def test_unprivileged_bind_of_low_port_is_denied():
    assert os.geteuid() != 0, "this pin must run as an unprivileged user"
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        with pytest.raises(PermissionError):
            s.bind(("127.0.0.1", 80))
    finally:
        s.close()
