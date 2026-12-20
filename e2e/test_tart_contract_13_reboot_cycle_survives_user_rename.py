"""Pin: after a systemd one-shot (fired during a fresh boot cycle) renames
the guest user + updates tart-guest-agent.service's User= line, the SECOND
`tart run` on the same VM must produce a working guest-agent socket that
`tart exec` can reach.

Devm's Go builder (`internal/image/builder.go`) drives exactly this cycle
to bake the admin -> devm rename into `devm-base`:

  1. tart run --no-graphics devm-base  (as admin)
  2. tart exec -i devm-base sudo bash -s < provision-base.sh
       — installs the rename one-shot + updates tart-guest-agent
         unit's User=admin -> User=devm
  3. tart exec devm-base sudo systemctl poweroff
  4. tart-run child exits (cmd.Wait returns)
  5. tart run --no-graphics devm-base  (fresh; one-shot fires on this boot)
  6. tart exec devm-base id -un        <-- must return "devm"

Empirically, step (6) has been failing with `GRPCConnectionPoolError` even
though the rename itself succeeded when observed via manual `tart run`.
This test isolates the boot cycle from devm's builder — reproduces it
against the raw cirruslabs template with a Mac-side debug mount, so we
can see every step of the rename script AND the post-restart guest state.

Design:
  - Mount `<host tmpdir>:tag=debug` into the guest at /mnt/debug.
  - Install a `detective` bash wrapper that logs {ts, argv, stdout, stderr,
    rc, guest state snapshot} to /mnt/debug/<seq>-<cmd>.log for every
    mutating command in the rename script.
  - Also log guest state BEFORE and AFTER the rename (id, ls /home,
    systemctl status tart-guest-agent, /etc/passwd 1000 entry).
  - Trigger the reboot cycle exactly as the Go builder does.
  - Poll the second boot's guest-agent readiness with a bounded per-attempt
    timeout so a hang surfaces as a failed iteration, not a wall-clock
    timeout.
  - Read /mnt/debug/* on the Mac after the second boot (whether it
    succeeded or not) and assert on the collected evidence.

Failure modes this test can distinguish:
  - Rename script itself failed (a detective log will show non-zero rc).
  - Rename script succeeded but tart-guest-agent didn't restart cleanly
    (systemctl status snapshot will show failed/inactive).
  - tart-guest-agent restarted but tart's outer socket handle is stale
    (guest looks healthy from inside, `tart exec` still fails from outside).
  - Second `tart run` never gets an IP at all (distinct signal from a
    working boot with an unreachable agent).

If the test passes, we've pinned that the boot cycle IS safe under this
scenario, and any failure in devm's own builder is a devm-side bug (not
a tart limit). If it fails, the /mnt/debug logs identify which specific
step of the cycle breaks — no more speculation.
"""
from __future__ import annotations

import contextlib
import secrets
import subprocess
import tempfile
import textwrap
import time
from pathlib import Path

import pytest

from helpers import registry
from helpers.softnet import contract_softnet_env
from helpers.tart import (
    TartSandbox, read_run_log, start_softnet_run, stop_if_running, wait_exec_ready,
)


TEMPLATE = "ghcr.io/cirruslabs/debian:latest"
MOUNTPOINT = "/mnt/debug"


DETECTIVE_WRAPPER = r"""#!/bin/bash
# detective — log every wrapped command's argv, rc, stdout, stderr.
# Called as: detective <label> -- <cmd> [args...]
# Writes to $DETECTIVE_DIR/<NN>-<label>.log and stdout/stderr passthroughs.
set +e
LABEL="$1"; shift
[ "$1" = "--" ] && shift

DIR="${DETECTIVE_DIR:-/mnt/debug}"
# Read current seq (default 1), format as 3-digit padded index for this
# log's filename, then increment for the NEXT call. `10#` forces base-10
# so a padded "008" isn't parsed as invalid octal.
CUR=$(cat "$DIR/.seq" 2>/dev/null || echo 1)
NN=$(printf '%03d' "$CUR")
echo "$(( 10#$CUR + 1 ))" > "$DIR/.seq"

LOG="$DIR/$NN-$LABEL.log"
{
  echo "=== ts: $(date -Iseconds) ==="
  echo "=== argv: $* ==="
  echo "=== id: $(id) ==="
} >> "$LOG" 2>&1

STDOUT=$("$@" 2>>"$LOG")
RC=$?
{
  echo "=== rc: $RC ==="
  echo "=== stdout: ==="
  echo "$STDOUT"
} >> "$LOG"
printf '%s' "$STDOUT"
exit "$RC"
"""

# Same rename script content as image/provision-base.sh's devm-rename-user,
# but wrapped in detective calls. The one-shot unit points at this.
DETECTIVE_RENAME = r"""#!/bin/bash
set -e
export DETECTIVE_DIR=/mnt/debug

detective preflight-id -- /usr/bin/id
detective preflight-passwd -- /bin/bash -c 'grep -E "^(admin|devm):" /etc/passwd'
detective preflight-home -- /bin/ls -la /home
# `systemctl is-active` returns rc=3 when the service is inactive — which
# is the CORRECT state here because our unit is ordered Before=tart-guest-
# agent.service. Wrap in `|| true` so that expected nonzero rc doesn't
# trip `set -e` and abort the rest of the rename.
detective preflight-guest-agent -- /bin/systemctl is-active tart-guest-agent || true

# Idempotent guard — matches provision-base.sh.
if id devm >/dev/null 2>&1; then
    echo "already renamed" > /mnt/debug/000-already-renamed.log
    exit 0
fi
if ! id admin >/dev/null 2>&1; then
    echo "no admin user, nothing to do" > /mnt/debug/000-no-admin.log
    exit 0
fi

detective usermod-login -- /usr/sbin/usermod -l devm admin
detective usermod-home -- /usr/sbin/usermod -d /home/devm -m devm
detective groupmod -- /usr/sbin/groupmod -n devm admin

for u in /usr/lib/systemd/system/tart-guest-agent.service /etc/systemd/system/tart-guest-agent.service; do
    if [ -f "$u" ]; then
        detective sed-guest-agent-unit -- /bin/sed -i 's/^User=admin$/User=devm/' "$u"
    fi
done

# CRITICAL: after modifying the tart-guest-agent unit file, systemd is
# still using its cached (pre-modification) view of it. If we don't
# reload here, systemd tries to start the agent with the old User=admin,
# fails with status=217/USER because admin no longer exists after
# usermod, and the agent never comes up — leaving `tart exec` hanging
# indefinitely from the Mac side.
detective daemon-reload -- /bin/systemctl daemon-reload

for f in /etc/sudoers.d/*; do
    if [ -f "$f" ] && /bin/grep -q '\<admin\>' "$f"; then
        detective sed-sudoers -- /bin/sed -i 's/\<admin\>/devm/g' "$f"
    fi
done

detective postflight-id -- /usr/bin/id
detective postflight-passwd -- /bin/bash -c 'grep -E "^(admin|devm):" /etc/passwd'
detective postflight-home -- /bin/ls -la /home
detective postflight-guest-agent-unit -- /bin/cat /etc/systemd/system/tart-guest-agent.service
"""

DETECTIVE_ONESHOT_UNIT = """[Unit]
Description=Contract-13 detective rename (admin -> devm)
DefaultDependencies=no
Before=tart-guest-agent.service
After=local-fs.target
ConditionPathExists=!/var/lib/devm/user-renamed

[Service]
Type=oneshot
ExecStart=/usr/local/bin/devm-rename-user
ExecStartPost=/bin/sh -c "mkdir -p /var/lib/devm && touch /var/lib/devm/user-renamed"
StandardOutput=append:/mnt/debug/999-oneshot-service.log
StandardError=append:/mnt/debug/999-oneshot-service.log
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
"""

# Runs AFTER multi-user.target (i.e., after tart-guest-agent.service has
# had a chance to start) so we can snapshot its runtime state — status,
# journal, systemd's --failed list — into the virtiofs mount for
# post-hoc reading. This is the load-bearing piece for diagnosing
# "rename succeeded but tart exec can't reach the agent": we can only
# tell if the agent restarted cleanly by looking at systemd's own view.
LATE_BOOT_UNIT = """[Unit]
Description=Contract-13 late-boot inspector (post tart-guest-agent)
After=multi-user.target
Wants=multi-user.target

[Service]
Type=oneshot
ExecStart=/usr/local/bin/late-boot-inspect
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
"""

LATE_BOOT_SCRIPT = r"""#!/bin/bash
# late-boot-inspect — snapshot post-rename tart-guest-agent state.
# Runs After=multi-user.target, so by this point the agent has either
# started, failed, or is still trying. All three are informative.
set +e
LOG=/mnt/debug/998-late-boot.log
{
    echo "=== ts: $(date -Iseconds) ==="
    echo "=== id (this unit runs as root) ==="
    id
    echo "=== systemctl is-active tart-guest-agent ==="
    systemctl is-active tart-guest-agent
    echo "=== systemctl status tart-guest-agent --no-pager ==="
    systemctl status tart-guest-agent --no-pager
    echo "=== systemctl --failed --no-pager ==="
    systemctl --failed --no-pager
    echo "=== journalctl -u tart-guest-agent --no-pager -b ==="
    journalctl -u tart-guest-agent --no-pager -b
    echo "=== ps -ef | grep -i tart ==="
    ps -ef | grep -i tart | grep -v grep
    echo "=== ss -lnp | grep -i tart ==="
    ss -lnp 2>/dev/null | grep -i tart || echo "(ss not available or no tart listener)"
    echo "=== /etc/systemd/system/tart-guest-agent.service (current) ==="
    cat /etc/systemd/system/tart-guest-agent.service 2>/dev/null
    echo "=== /usr/lib/systemd/system/tart-guest-agent.service (current) ==="
    cat /usr/lib/systemd/system/tart-guest-agent.service 2>/dev/null
    echo "=== END late-boot snapshot ==="
} >> "$LOG" 2>&1
"""


@pytest.fixture
def rename_reboot_lab():
    """Set up a raw cirruslabs VM with the detective mount + rename one-shot
    installed, booted on softnet as devm runs every VM. Yields
    (vm, host_debug_dir, first_tart_run_proc, softnet_env, run_log_path);
    the caller drives the reboot cycle and boots the second run with
    softnet_env, which stays valid until the test returns.
    """
    name = f"contract13-{secrets.token_hex(2)}"
    registry.append("sandbox", name)

    debug_ctx = tempfile.TemporaryDirectory(prefix="contract13-debug-")
    host_debug = Path(debug_ctx.name)
    (host_debug / ".seq").write_text("1")

    log_path = host_debug.parent / f"{host_debug.name}-tart-run.log"
    # Closed only after every tart run has exited: softnet_env's PATH dir
    # must outlive them.
    softnet_stack = contextlib.ExitStack()
    first_proc = None
    try:
        softnet_env = softnet_stack.enter_context(contract_softnet_env())
        subprocess.run(["tart", "pull", TEMPLATE], check=True, timeout=300)
        subprocess.run(["tart", "clone", TEMPLATE, name], check=True, timeout=60)

        dir_arg = f"--dir={host_debug}:tag=debug"
        first_proc = start_softnet_run(
            name, env=softnet_env, log_path=log_path, extra_args=(dir_arg,),
        )

        vm = TartSandbox(name=name)
        wait_exec_ready(name, proc=first_proc, timeout=120, log_path=log_path)

        # Mount the debug share, install detective + rename script + unit,
        # enable the unit. Skip chmod — virtiofs rejects perm changes on
        # the mounted share; instead we rely on virtiofs's uid remap
        # (host uid → guest 1000) and on the one-shot running as root
        # inside the guest, which can write to any owner regardless.
        setup = vm.exec_shell(textwrap.dedent(f"""
            set -e
            sudo mkdir -p {MOUNTPOINT}
            sudo mount -t virtiofs debug {MOUNTPOINT}
        """))
        assert setup.ok, f"mount debug share failed: {setup.stderr!r}"

        # Write detective + rename script + unit via heredoc-through-exec.
        install = subprocess.run(
            ["tart", "exec", "-i", name, "sudo", "bash", "-c", "cat > /tmp/install.sh && bash /tmp/install.sh"],
            input=textwrap.dedent(f"""
                set -e
                cat > /usr/local/bin/detective <<'DETSCRIPT'
{DETECTIVE_WRAPPER}
DETSCRIPT
                chmod +x /usr/local/bin/detective

                cat > /usr/local/bin/devm-rename-user <<'RENAMESCRIPT'
{DETECTIVE_RENAME}
RENAMESCRIPT
                chmod +x /usr/local/bin/devm-rename-user

                cat > /etc/systemd/system/devm-rename-user.service <<'UNITSCRIPT'
{DETECTIVE_ONESHOT_UNIT}
UNITSCRIPT

                cat > /usr/local/bin/late-boot-inspect <<'LATESCRIPT'
{LATE_BOOT_SCRIPT}
LATESCRIPT
                chmod +x /usr/local/bin/late-boot-inspect

                cat > /etc/systemd/system/late-boot-inspect.service <<'LATEUNIT'
{LATE_BOOT_UNIT}
LATEUNIT

                systemctl daemon-reload
                systemctl enable devm-rename-user.service
                systemctl enable late-boot-inspect.service

                # Also stamp the unmounted state so we can see what
                # /etc/fstab looks like on next boot (bind our
                # virtiofs mount so it survives the reboot).
                if ! grep -q '^debug ' /etc/fstab; then
                    echo 'debug {MOUNTPOINT} virtiofs defaults 0 0' >> /etc/fstab
                fi
            """).encode(),
            capture_output=True, timeout=60,
        )
        assert install.returncode == 0, (
            f"install failed: stdout={install.stdout.decode()!r} "
            f"stderr={install.stderr.decode()!r}"
        )

        yield vm, host_debug, first_proc, softnet_env, log_path
    finally:
        try:
            if first_proc:
                stop_if_running(name, first_proc)
        finally:
            softnet_stack.close()
            subprocess.run(["tart", "delete", name], capture_output=True, timeout=10)
            registry.remove("sandbox", name)
            debug_ctx.cleanup()
            log_path.unlink(missing_ok=True)


def _read_debug_logs(debug_dir: Path) -> str:
    """Concatenate all detective logs in order for post-hoc reporting."""
    parts = []
    for f in sorted(debug_dir.glob("*.log")):
        parts.append(f"===== {f.name} =====\n{f.read_text()}\n")
    return "".join(parts) or "(no detective logs written)"


@pytest.mark.contract
@pytest.mark.slow
@pytest.mark.timeout(600)
def test_reboot_cycle_after_user_rename(rename_reboot_lab):
    """The full cycle: poweroff, second `tart run`, exec must reach the new
    tart-guest-agent (now running as `devm`).

    First run of this test on a broken cycle produces the failure evidence
    in-tree. Passing runs pin that the mechanism IS safe against the raw
    cirruslabs template.
    """
    vm, host_debug, first_proc, softnet_env, log_path = rename_reboot_lab

    # Step 1: guest poweroff.
    poweroff = vm.exec("sudo", "systemctl", "poweroff", timeout=30)
    # Best-effort — the guest-agent channel often closes mid-shutdown so a
    # nonzero rc here is expected.

    # Step 2: wait for the first tart-run process to exit (this IS the "VM
    # stopped" signal — same design the Go builder uses).
    try:
        first_proc.wait(timeout=60)
    except subprocess.TimeoutExpired:
        first_proc.kill()
        pytest.fail(
            "first tart-run did not exit within 60s of guest poweroff. "
            "This is a distinct failure mode from the guest-agent handshake — "
            "poweroff itself didn't propagate cleanly.\n\n"
            f"debug logs so far:\n{_read_debug_logs(host_debug)}\n\n"
            f"=== tart run output ===\n{read_run_log(log_path)}"
        )

    # Step 3: second tart run, from a fresh cold boot. This is where the
    # one-shot fires and tart-guest-agent restarts as `devm`.
    dir_arg = f"--dir={host_debug}:tag=debug"
    second_proc = start_softnet_run(
        vm.name, env=softnet_env, log_path=log_path, extra_args=(dir_arg,),
    )

    try:
        # Step 4a: wait for the VM to have an IP — this is the "kernel is
        # up, guest-agent has (or is trying to) bind" signal. Different
        # failure mode from "IP present but guest-agent socket
        # unreachable", and we want to distinguish them.
        ip_deadline = time.monotonic() + 60
        got_ip = False
        while time.monotonic() < ip_deadline:
            if vm.ip():
                got_ip = True
                break
            time.sleep(1)

        # Step 4b: bounded readiness — each attempt is its own 3s
        # subprocess. A tart-exec timeout is a failed iteration, not a
        # test failure.
        reachable = False
        deadline = time.monotonic() + 180
        attempt = 0
        last_stderr = ""
        while time.monotonic() < deadline:
            attempt += 1
            try:
                r = subprocess.run(
                    ["tart", "exec", vm.name, "true"],
                    capture_output=True, timeout=3,
                )
                if r.returncode == 0:
                    reachable = True
                    break
                last_stderr = r.stderr.decode(errors="replace").strip()
            except subprocess.TimeoutExpired:
                last_stderr = "(3s per-attempt timeout — tart exec hung)"
            time.sleep(1)

        # Step 5: capture identity (or the failure to capture one) BEFORE
        # tear down.
        try:
            r = subprocess.run(
                ["tart", "exec", vm.name, "id", "-un"],
                capture_output=True, timeout=5,
            )
            if r.returncode == 0:
                identity = r.stdout.decode().strip()
            else:
                identity = f"(unreachable, rc={r.returncode}, stderr={r.stderr.decode(errors='replace').strip()!r})"
        except subprocess.TimeoutExpired:
            identity = "(unreachable, tart exec id -un hung for 5s)"

        # Grab the debug transcript regardless of pass/fail — this is the
        # whole point of the harness. Also grab the current tart list
        # entry for the VM so we can distinguish "VM crashed" from
        # "guest-agent socket unreachable".
        debug_transcript = (
            f"{_read_debug_logs(host_debug)}\n"
            f"=== tart run output (both boots) ===\n{read_run_log(log_path)}"
        )
        tart_state = subprocess.run(
            ["tart", "list", "--format=json"],
            capture_output=True, timeout=5,
        ).stdout.decode()

        preamble = (
            f"got_ip_within_60s={got_ip}, "
            f"reachable_within_180s={reachable}, "
            f"attempts={attempt}, "
            f"last_tart_exec_stderr={last_stderr!r}, "
            f"identity_capture={identity!r}"
        )

        assert got_ip, (
            f"second tart-run's VM never got an IP within 60s.\n\n"
            f"=== preamble ===\n{preamble}\n\n"
            f"=== tart list ===\n{tart_state}\n\n"
            f"=== debug transcript ===\n{debug_transcript}"
        )
        assert reachable, (
            f"second tart-run's guest-agent socket never accepted a `tart exec` "
            f"call within 180s.\n\n"
            f"=== preamble ===\n{preamble}\n\n"
            f"=== tart list ===\n{tart_state}\n\n"
            f"=== debug transcript ===\n{debug_transcript}"
        )
        assert identity == "devm", (
            f"second boot's identity is {identity!r}, expected 'devm'.\n\n"
            f"=== preamble ===\n{preamble}\n\n"
            f"=== debug transcript ===\n{debug_transcript}"
        )
    finally:
        stop_if_running(vm.name, second_proc)
