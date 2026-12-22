# devm guest

You are inside a devm-managed Tart VM (Debian arm64) whose shape is
controlled from the Mac. `$DEVM_SIDE=guest` confirms it. `tart`, `just`,
`brew`, and `launchctl` are Mac binaries and do not exist here — ask the
Mac user to run them. `devm` here is your side of devm: it shares the
Mac's command name but has its own verbs.

## Changing devm config

`devm.yaml`, `devm.me.yaml`, `devm.sh`, and `devm.me.sh` live at the
project root on the Mac and are edited there; copies inside a repo
checkout here are not read. `devm propose` refuses in the guest. To
change config, tell the Mac user the exact edit and why; they edit the
file, approve it, and run `devm reconcile`. Nothing applies until they
do. Adding, removing or resizing a repo or volume restarts the VM.

## Network

All outbound traffic goes through an allowlist (`network.allow` in
`devm.yaml`) enforced on the Mac. A blocked host shows up as a 502 or
connection refused. Fix it permanently by asking the Mac user to add
the host, or ask for a temporary unrestricted window (1h at most):

    devm passthrough 10m --reason "fetch xyz from an unlisted mirror"

The Mac user runs `devm passthrough approve` or `deny`; nothing opens
until then. Other devm projects listed under `peer_services:` are
reachable by their devm hostnames; adding one is a config change.
`192.168.127.1` is the Mac.

## Filesystem

- Each repo and each `volumes:` entry is its own disk, mounted at its
  guest path. They survive `devm teardown`; everything else on the VM
  disk is wiped. A full one fails writes with "No space left on device";
  its `size:` can be raised on the Mac.
- `$WORKSPACE` is the primary repo checkout under `/home/devm/`.
- `env:` from `devm.yaml` is set in every shell and service.
- `/opt/devm/` is rewritten on every provision — don't edit it.

## devm commands

- `devm run [-d] <name> [args]` — run a function listed under the
  repo's `commands:` (defined in `devm.sh`/`devm.me.sh`). `-d` detaches;
  `devm runs`, `devm logs [-f] <name>`, `devm stop <name>` manage it.
- `devm pop <path>` — open a file on the Mac in the browser.
- `devm snapshot create|restore|list|prune|show` — snapshots declared
  under `snapshots:`.
- `devm recipes list | get <name>` — devm's recipe catalog.
- `devm upgrade` — refresh `devm` and the guest bundle after the Mac
  side updates (e.g. an unknown subcommand).

## When something is wrong

- `sudo systemctl restart <svc>` and `journalctl -u <svc>` are yours.
  `sudo poweroff` stops the VM cleanly.
- Mac-only: `devm start|stop|reconcile|teardown|status`, `devm volume`,
  the allowlist, the proxy. Ask the Mac user for `devm status`, `devm denials` (blocked
  hosts), or `devm logs --source iron-proxy --project <project>`.
