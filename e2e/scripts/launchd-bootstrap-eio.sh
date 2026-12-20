#!/usr/bin/env bash
# Counts how often `launchctl bootstrap system` fails with "5: Input/output
# error" when it runs right after a `launchctl bootout` of the same label.
# internal/installer/service.go retries that bootstrap
# (launchdBootstrapPlistInto); this script measures whether the race still
# happens.
#
# Loads a throwaway LaunchDaemon (/bin/sleep 600) under a random
# local.devmcontract.* label no devm install uses, and removes it on every
# exit path (e2e/scripts/sweep.sh removes it if this script is killed).
# Needs sudo.
#
#   e2e/scripts/launchd-bootstrap-eio.sh [ROUNDS]   (default 20)
set -uo pipefail

rounds="${1:-20}"
label="local.devmcontract.eio.$(openssl rand -hex 4)"
plist="/Library/LaunchDaemons/$label.plist"

sudo -v || exit 1

src=""
cleanup() {
  sudo -n launchctl bootout "system/$label" >/dev/null 2>&1
  sudo -n rm -f "$plist"
  if [ -n "$src" ]; then rm -f "$src"; fi
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

src=$(mktemp) || exit 1
cat >"$src" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$label</string>
  <key>ProgramArguments</key><array><string>/bin/sleep</string><string>600</string></array>
  <key>RunAtLoad</key><true/>
</dict>
</plist>
EOF
sudo -n install -m 644 -o root -g wheel "$src" "$plist" || exit 1

if ! out=$(sudo -n launchctl bootstrap system "$plist" 2>&1); then
  echo "initial bootstrap failed: $out" >&2
  exit 1
fi

# Each round boots the loaded job out and bootstraps it straight back. A
# failed bootstrap leaves the job unloaded, so it is retried after a
# second (as service.go's backoff does) to start the next round loaded.
eio=0 other=0 ok=0
for i in $(seq 1 "$rounds"); do
  if ! out=$(sudo -n launchctl bootout "system/$label" 2>&1); then
    echo "round $i: bootout failed: $out" >&2
    exit 1
  fi
  if out=$(sudo -n launchctl bootstrap system "$plist" 2>&1); then
    ok=$((ok + 1))
    continue
  fi
  if [[ "$out" == *"5: Input/output error"* ]]; then
    eio=$((eio + 1))
    echo "round $i: EIO: $out"
  else
    other=$((other + 1))
    echo "round $i: other failure: $out"
  fi
  sleep 1
  if ! out=$(sudo -n launchctl bootstrap system "$plist" 2>&1); then
    echo "round $i: bootstrap still failing after 1s: $out" >&2
    exit 1
  fi
done

echo "rounds=$rounds ok=$ok eio=$eio other=$other"
