"""Pin: the Debian behaviour image/provision-base.sh relies on, observed on
a raw boot of devm-e2e-base (the `base_clone` fixture: no daemon, no
provisioning).

provision-base.sh only writes files; each test here checks that Debian
still acts on the file the way devm expects:

  - cloud-init stays off for the boot: /run is rebuilt every boot, and
    cloud-init's systemd generator writes /run/cloud-init/disabled when it
    leaves cloud-init off and /run/cloud-init/enabled when it turns it on;
    the stages write result.json and status.json there when they run.
    `cloud-init status` alone is not the pin: it reports disabled whenever
    the marker file exists, even on a boot where cloud-init ran.
  - sshd reads devm's drop-in: `sudo sshd -T` contains `allowusers devm`.
  - systemd-timesyncd takes devm's server: `timedatectl show-timesync`
    reports SystemNTPServers=192.0.2.1 (the configured list; ServerName is
    whichever server timesyncd last picked, so it is not the pin).
"""
from __future__ import annotations

import subprocess

import pytest

pytestmark = pytest.mark.contract


def _exec(vm: str, *argv: str) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["tart", "exec", vm, *argv], capture_output=True, text=True, timeout=30,
    )


@pytest.mark.timeout(300)
def test_cloud_init_stays_disabled(base_clone):
    # provision-base.sh: `touch /etc/cloud/cloud-init.disabled`
    vm = base_clone
    marker = _exec(vm, "test", "-f", "/etc/cloud/cloud-init.disabled")
    assert marker.returncode == 0, "/etc/cloud/cloud-init.disabled is missing"

    # The generator's own verdict for this boot. `disabled` being present
    # also proves the absence checks below look in the right directory.
    present = {}
    for f in ("disabled", "enabled", "result.json", "status.json"):
        r = _exec(vm, "test", "-e", f"/run/cloud-init/{f}")
        assert r.returncode in (0, 1), f"test -e {f}: exit={r.returncode} stderr={r.stderr!r}"
        present[f] = r.returncode == 0
    generator_log = _exec(vm, "cat", "/run/cloud-init/cloud-init-generator.log").stdout
    assert present == {
        "disabled": True, "enabled": False, "result.json": False, "status.json": False,
    }, f"/run/cloud-init state: {present}\ngenerator log:\n{generator_log}"

    r = _exec(vm, "cloud-init", "status")
    assert r.returncode == 0, f"cloud-init status exit={r.returncode} stderr={r.stderr!r}"
    assert r.stdout.splitlines() == ["status: disabled"], f"cloud-init status: {r.stdout!r}"


@pytest.mark.timeout(300)
def test_sshd_reads_devm_dropin(base_clone):
    # provision-base.sh: /etc/ssh/sshd_config.d/devm.conf, `AllowUsers devm`
    r = _exec(base_clone, "sudo", "sshd", "-T")
    assert r.returncode == 0, f"sshd -T exit={r.returncode} stderr={r.stderr!r}"
    assert "allowusers devm" in r.stdout.splitlines(), (
        f"sshd -T has no `allowusers devm`; allowusers lines: "
        f"{[l for l in r.stdout.splitlines() if l.startswith('allowusers')]}"
    )


@pytest.mark.timeout(300)
def test_timesyncd_targets_devm_server(base_clone):
    # provision-base.sh: /etc/systemd/timesyncd.conf.d/devm.conf, `NTP=192.0.2.1`
    r = _exec(base_clone, "timedatectl", "show-timesync")
    assert r.returncode == 0, f"timedatectl show-timesync exit={r.returncode} stderr={r.stderr!r}"
    assert "SystemNTPServers=192.0.2.1" in r.stdout.splitlines(), (
        f"timedatectl show-timesync:\n{r.stdout}"
    )
