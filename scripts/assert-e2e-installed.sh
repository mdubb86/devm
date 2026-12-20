#!/usr/bin/env bash
# Assert every component of the parallel e2e install is present.
# Used by `just e2e-bootstrap` (post-install check) and `just e2e`
# (preflight before running tests). Every e2e identity value comes from
# tools/e2e-slot (scripts/e2e-slot.sh), so it runs from the source tree.
set -uo pipefail

fail() { echo "assert-e2e-installed: $1" >&2; exit 1; }

# Set by the justfile, which defines where the e2e binaries are installed.
: "${DEVM_E2E_BIN:?not set; run this through just}"
: "${DEVM_E2E_HELPER_BIN:?not set; run this through just}"

repo="$(cd "$(dirname "$0")/.." && pwd)" || fail "cannot find the source tree"
# shellcheck source=SCRIPTDIR/e2e-slot.sh
source "$repo/scripts/e2e-slot.sh"
e2e_slot_load "$repo" LAUNCHD_PLIST_DAEMON LAUNCHD_PLIST_HELPER \
    LAUNCHD_TARGET_DAEMON LAUNCHD_TARGET_HELPER RESOLVER_FILE RESOLVER_CONTENTS \
    POOL_IPS GROUP BROWSER_CA_NAME SYSTEM_KEYCHAIN BASE_IMAGE DAEMON_SOCKET \
    SSH_CONFIG_INCLUDE || fail "could not read the e2e identity from tools/e2e-slot"

# 1. Plists exist
for plist in "$E2E_SLOT_LAUNCHD_PLIST_DAEMON" "$E2E_SLOT_LAUNCHD_PLIST_HELPER"; do
    [ -f "$plist" ] || fail "missing plist: $plist"
done

# 2. Plists loaded
for target in "$E2E_SLOT_LAUNCHD_TARGET_DAEMON" "$E2E_SLOT_LAUNCHD_TARGET_HELPER"; do
    launchctl print "$target" >/dev/null 2>&1 || \
        fail "$target not loaded (launchctl print failed)"
done

# 3. Resolver file, with exactly the contents devm writes. The tool prints
# them Go-quoted; they hold only \n escapes.
resolver=$E2E_SLOT_RESOLVER_FILE
want=$(printf '%b' "${E2E_SLOT_RESOLVER_CONTENTS:1:$((${#E2E_SLOT_RESOLVER_CONTENTS} - 2))}")
[ -f "$resolver" ] || fail "missing $resolver"
[ "$(cat "$resolver")" = "$want" ] || fail "$resolver does not hold what devm writes"

# 4. lo0 aliases
lo0=$(ifconfig lo0) || fail "could not check lo0 aliases: ifconfig lo0 failed"
for ip in $E2E_SLOT_POOL_IPS; do
    grep -q "inet $ip " <<<"$lo0" || fail "missing lo0 alias $ip"
done

# 5. Group
dscl . -read "/Groups/$E2E_SLOT_GROUP" >/dev/null 2>&1 || \
    fail "missing group $E2E_SLOT_GROUP"

# 6. CA cert
security find-certificate -c "$E2E_SLOT_BROWSER_CA_NAME" \
    "$E2E_SLOT_SYSTEM_KEYCHAIN" >/dev/null 2>&1 || \
    fail "$E2E_SLOT_BROWSER_CA_NAME not in system keychain"

# 7. Base image
tart list 2>/dev/null | awk 'NR>1 {print $2}' | grep -qxF "$E2E_SLOT_BASE_IMAGE" || \
    fail "missing tart image $E2E_SLOT_BASE_IMAGE"

# 8. Daemon UDS reachable
#
# The daemon binds its socket only once it has adopted every project and
# run a first full watchdog pass, which on a loaded Mac takes tens of
# seconds. Wait as long as the process launchd started stays up; it
# exiting or being restarted is a failure at once. The ceiling only
# catches a daemon stuck in startup.
SOCK=$E2E_SLOT_DAEMON_SOCKET
daemon_pid() {
    launchctl print "$E2E_SLOT_LAUNCHD_TARGET_DAEMON" 2>/dev/null | awk '$1 == "pid" && $2 == "=" {print $3; exit}'
}
pid=""
deadline=$((SECONDS + 120))
until [ -S "$SOCK" ]; do
    now=$(daemon_pid)
    if [ -n "$pid" ] && [ "$now" != "$pid" ]; then
        fail "daemon (pid $pid) exited before binding $SOCK; see devm-e2e logs"
    fi
    pid=$now
    [ "$SECONDS" -lt "$deadline" ] || fail "daemon socket missing after 120s: $SOCK (daemon pid ${pid:-none})"
    sleep 0.5
done

# 9. Fingerprint match — daemon fingerprint == $DEVM_E2E_BIN's.
# Same startup race: the daemon may accept a `status --json` call and
# report itself running once the socket appears, but poll a few seconds
# in case fingerprint publication trails socket bind.
DEVM_BIN=$DEVM_E2E_BIN
[ -x "$DEVM_BIN" ] || fail "missing $DEVM_BIN"
# plutil (part of macOS) reads the JSON, so the check needs nothing a
# fresh Mac lacks.
daemon_field() { plutil -extract "daemon.$1" raw -o - - <<<"$2" 2>/dev/null; }
daemon_ready() {
    local st
    st=$("$DEVM_BIN" status --json 2>/dev/null) || return 1
    [ "$(daemon_field running "$st")" = true ] && [ "$(daemon_field fingerprint_matches_cli "$st")" = true ]
}
deadline=$((SECONDS + 10))
until daemon_ready; do
    [ "$SECONDS" -lt "$deadline" ] || fail "daemon not reachable or fingerprint mismatch after 10s"
    sleep 0.5
done

# 10. ~/.ssh/config Include line
INCLUDE_LINE=$E2E_SLOT_SSH_CONFIG_INCLUDE
grep -qF "$INCLUDE_LINE" "$HOME/.ssh/config" 2>/dev/null || \
    fail "missing Include line in ~/.ssh/config: $INCLUDE_LINE"

# 11. Embed-profile pin (v0.9.3): the extracted helper binary must carry
# the identity.Profile=e2e ldflag. A wrong-profile helper (Profile=prod
# embedded in devm-e2e — e.g. because just build-e2e didn't chain
# _build-helper-embed "e2e") silently binds prod's socket path and
# collides with a real prod install.
HELPER_STRINGS="$(strings "$DEVM_E2E_HELPER_BIN" 2>/dev/null)"
if ! grep -q 'identity.Profile=e2e' <<<"$HELPER_STRINGS"; then
    fail "$DEVM_E2E_HELPER_BIN does not carry identity.Profile=e2e ldflag — was the embed blob rebuilt with e2e profile?"
fi

echo "assert-e2e-installed: ok"
