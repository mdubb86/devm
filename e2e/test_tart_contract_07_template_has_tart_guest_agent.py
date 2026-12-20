"""Pin: cirruslabs/debian template has tart-guest-agent installed and running.

The guest agent is what makes `tart exec`, `tart ip`, and stdin/output
forwarding work. Without it, every other contract test fails. Pinning
its presence and exec-readiness sentinels the whole base.
"""
import re
from pathlib import Path

import pytest

_PROVISION_BASE = Path(__file__).resolve().parents[1] / "image" / "provision-base.sh"


def _rename_unit_paths() -> list[str]:
    """The unit paths provision-base.sh's rename script rewrites, read from
    its `for u in ...; do` loop so this pin checks the same list."""
    loops = re.findall(r"^for u in ([^;]*tart-guest-agent\.service[^;]*); do$",
                       _PROVISION_BASE.read_text(), re.MULTILINE)
    assert len(loops) == 1, f"want one tart-guest-agent unit loop in {_PROVISION_BASE}, found {loops}"
    return loops[0].split()


@pytest.mark.contract
def test_tart_guest_agent_package_present(inspector_vm):
    r = inspector_vm.exec("dpkg-query", "-W", "tart-guest-agent")
    assert r.ok, (
        f"tart-guest-agent not installed in cirruslabs/debian template "
        f"(stderr: {r.stderr!r})"
    )


@pytest.mark.contract
def test_tart_guest_agent_unit_runs_as_admin(inspector_vm):
    """image/provision-base.sh's rename script rewrites the exact line
    `User=admin` to `User=devm` in whichever of these unit paths exists.
    If neither carries that line, the sed silently matches nothing and the
    agent fails to start after the rename (status=217/USER), hanging every
    `tart exec`.
    """
    units = _rename_unit_paths()
    r = inspector_vm.exec("grep", "-lx", "User=admin", *units)
    assert r.stdout.strip(), (
        f"no tart-guest-agent unit in {units} has an exact `User=admin` "
        f"line for provision-base.sh to rewrite (stderr: {r.stderr!r})"
    )


@pytest.mark.contract
def test_tart_guest_agent_service_active(inspector_vm):
    r = inspector_vm.exec("systemctl", "is-active", "tart-guest-agent")
    assert r.stdout.strip() == "active", \
        f"tart-guest-agent service not active: {r.stdout!r}"


@pytest.mark.contract
def test_tart_exec_round_trips_basic_command(inspector_vm):
    r = inspector_vm.exec("echo", "hello-tart")
    assert r.ok, f"echo failed: {r.stderr!r}"
    assert r.stdout.strip() == "hello-tart", \
        f"unexpected echo output: {r.stdout!r}"
