#!/usr/bin/env bash
# Assert every component of the parallel e2e install is gone. A check whose
# command fails fails the assertion: it cannot tell absent from unknown.
# Every e2e identity value comes from tools/e2e-slot (scripts/e2e-slot.sh),
# so it runs from the source tree; the test-host clean script, which runs it on
# a host without one, passes the tool's output in with
# --slot-values FILE.
set -uo pipefail

fail() { echo "assert-e2e-uninstalled: $1" >&2; exit 1; }

# Set by the justfile, which defines where the e2e binaries are installed.
: "${DEVM_E2E_BIN:?not set; run this through just}"
: "${DEVM_E2E_HELPER_BIN:?not set; run this through just}"

values=()
case "${1:-}" in
    --slot-values) [ -n "${2:-}" ] || fail "--slot-values needs a file"; values=(--values-file "$2") ;;
    "") ;;
    *) fail "unknown argument: $1" ;;
esac

repo="$(cd "$(dirname "$0")/.." && pwd)" || fail "cannot find the source tree"
# shellcheck source=SCRIPTDIR/e2e-slot.sh
source "$repo/scripts/e2e-slot.sh"
e2e_slot_load ${values[@]+"${values[@]}"} "$repo" LAUNCHD_PLIST_DAEMON LAUNCHD_PLIST_HELPER \
    LAUNCHD_TARGET_DAEMON LAUNCHD_TARGET_HELPER RESOLVER_FILE POOL_IPS GROUP \
    BROWSER_CA_NAME SYSTEM_KEYCHAIN BASE_IMAGE RUNTIME_DIR HELPER_SOCKET \
    SSH_CONFIG_INCLUDE || fail "could not read the e2e identity from tools/e2e-slot"

# 1. Plists absent
for plist in "$E2E_SLOT_LAUNCHD_PLIST_DAEMON" "$E2E_SLOT_LAUNCHD_PLIST_HELPER"; do
    [ ! -f "$plist" ] || fail "plist still present: $plist"
done

# 2. Plists not loaded (launchctl print exits 113 for an unknown service)
for target in "$E2E_SLOT_LAUNCHD_TARGET_DAEMON" "$E2E_SLOT_LAUNCHD_TARGET_HELPER"; do
    launchctl print "$target" >/dev/null 2>&1
    case $? in
        0) fail "$target still loaded" ;;
        113) ;;
        *) fail "could not check whether $target is loaded: launchctl print failed" ;;
    esac
done

# 3. Resolver file gone
[ ! -f "$E2E_SLOT_RESOLVER_FILE" ] || \
    fail "$E2E_SLOT_RESOLVER_FILE still present"

# 4. lo0 aliases removed
lo0=$(ifconfig lo0) || fail "could not check lo0 aliases: ifconfig lo0 failed"
for ip in $E2E_SLOT_POOL_IPS; do
    grep -q "inet $ip " <<<"$lo0" && \
        fail "lo0 alias $ip still present"
done

# 5. Group removed (dscl exits 56 for eDSRecordNotFound)
group=$E2E_SLOT_GROUP
dscl . -read "/Groups/$group" >/dev/null 2>&1
case $? in
    0) fail "group $group still present" ;;
    56) ;;
    *) fail "could not check for group $group: dscl failed" ;;
esac

# 6. CA cert removed. find-certificate exits 44 both for no match and for
# a keychain it cannot open, so the keychain must be readable first.
keychain=$E2E_SLOT_SYSTEM_KEYCHAIN
ca=$E2E_SLOT_BROWSER_CA_NAME
[ -r "$keychain" ] || fail "could not check for $ca: cannot read $keychain"
security find-certificate -c "$ca" "$keychain" >/dev/null 2>&1
case $? in
    0) fail "$ca still in keychain" ;;
    44) ;;
    *) fail "could not check for $ca: security find-certificate failed" ;;
esac

# 7. Base image removed. Without tart and ~/.tart there can be no image;
# tart state without tart cannot be checked.
image=$E2E_SLOT_BASE_IMAGE
if command -v tart >/dev/null; then
    vms=$(tart list) || fail "could not check for $image: tart list failed"
    awk 'NR>1 {print $2}' <<<"$vms" | grep -qxF "$image" && \
        fail "$image tart image still present"
elif [ -e "$HOME/.tart" ]; then
    fail "could not check for $image: ~/.tart exists but tart is not installed"
fi

# 8. Runtime dir gone
[ ! -d "$E2E_SLOT_RUNTIME_DIR" ] || \
    fail "runtime dir still present: $E2E_SLOT_RUNTIME_DIR"

# 9. Helper binary + socket gone
[ ! -f "$DEVM_E2E_BIN" ]        || fail "binary still present: $DEVM_E2E_BIN"
[ ! -f "$DEVM_E2E_HELPER_BIN" ] || fail "binary still present: $DEVM_E2E_HELPER_BIN"
[ ! -S "$E2E_SLOT_HELPER_SOCKET" ] || fail "helper socket still present: $E2E_SLOT_HELPER_SOCKET"

# 10. ~/.ssh/config Include line removed
INCLUDE_LINE=$E2E_SLOT_SSH_CONFIG_INCLUDE
if [ -e "$HOME/.ssh/config" ]; then
    grep -qF "$INCLUDE_LINE" "$HOME/.ssh/config"
    case $? in
        0) fail "Include line still present in ~/.ssh/config: $INCLUDE_LINE" ;;
        1) ;;
        *) fail "could not read ~/.ssh/config" ;;
    esac
fi

echo "assert-e2e-uninstalled: ok"
