"""Pin: under `--net-softnet`, only `tart ip --resolver=agent` finds the
guest's address.

devm's `Tart.IP` (internal/sandbox/tart/tart.go) always passes
`--resolver=agent`. The default resolver reads the host's vmnet DHCP lease
file, which a softnet guest never appears in, so it fails with "no IP
address found". The agent resolver asks tart-guest-agent over vsock and
returns the lease softnet's own DHCP handed out.

What this pins, on the production-softnet inspector VM:
  - `tart ip <vm> --resolver=agent` prints exactly one IPv4, equal to
    softnet's `GuestLeaseIP` (read from internal/softnet/contract.go).
  - `tart ip <vm>` with the default resolver fails with "no IP address
    found". If it ever starts succeeding, the agent resolver may no
    longer be needed — or the VM is not on softnet at all.
"""
from __future__ import annotations

import ipaddress
import re
import subprocess
from pathlib import Path

import pytest

CONTRACT_GO = (
    Path(__file__).resolve().parent.parent / "internal" / "softnet" / "contract.go"
)


def _guest_lease_ip() -> str:
    m = re.search(r'GuestLeaseIP\s*=\s*"([^"]+)"', CONTRACT_GO.read_text())
    assert m, f"GuestLeaseIP constant not found in {CONTRACT_GO}"
    return m.group(1)


@pytest.mark.contract
def test_ip_resolver_agent_under_softnet(inspector_vm):
    agent = subprocess.run(
        ["tart", "ip", inspector_vm.name, "--resolver=agent"],
        capture_output=True, text=True, timeout=10,
    )
    assert agent.returncode == 0, (
        f"tart ip --resolver=agent failed: rc={agent.returncode} "
        f"stderr={agent.stderr!r}"
    )
    lines = [ln.strip() for ln in agent.stdout.splitlines() if ln.strip()]
    assert len(lines) == 1, f"expected exactly one output line; got {lines!r}"
    addr = ipaddress.ip_address(lines[0])
    assert isinstance(addr, ipaddress.IPv4Address), f"not IPv4: {lines[0]!r}"
    assert lines[0] == _guest_lease_ip(), (
        f"tart ip --resolver=agent returned {lines[0]}, want softnet's "
        f"GuestLeaseIP {_guest_lease_ip()}"
    )

    default = subprocess.run(
        ["tart", "ip", inspector_vm.name],
        capture_output=True, text=True, timeout=10,
    )
    assert default.returncode != 0, (
        f"default-resolver `tart ip` unexpectedly succeeded under softnet: "
        f"stdout={default.stdout!r}"
    )
    assert "no IP address found" in default.stdout + default.stderr, (
        f"default-resolver `tart ip` failed differently than pinned: "
        f"stdout={default.stdout!r} stderr={default.stderr!r}"
    )
