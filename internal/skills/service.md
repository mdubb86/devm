---
name: service
description: devm daemon — install, manage, and troubleshoot the LaunchDaemon that owns Tart VM lifecycle and iron-proxy. Use when the daemon won't start, won't respond, or when first wiring devm onto a new machine.
---

# devm daemon reference

The devm daemon is a macOS LaunchDaemon (`com.devm.service`) that runs as your user. It owns VM lifecycle (start, stop), drives the iron-proxy on the Mac, and serves DNS for `*.test` names. The daemon is managed via a set of root-level and `devm service` subcommands.

---

## One-time install

```
devm install
```

Registers the daemon with launchd. It:

1. Writes the launchd plist to `/Library/LaunchDaemons/com.devm.service.plist` (via `sudo`).
2. Configures `/etc/resolver/test` so the system resolver forwards `*.test` queries to the daemon's DNS port.
3. Generates the browser CA (if none exists) and trusts it in the System Keychain. It is name-constrained to `.test` names; the guest CA, which the VM trusts, never enters the Keychain (see `devm skills get routing`).
4. Bootstraps the daemon and starts it immediately.
5. Installs the devm menu-bar app to `/Applications` and registers it as a per-user LaunchAgent (RunAtLoad + KeepAlive), so it launches at login and relaunches on crash.

```
devm uninstall
```

Removes the plist, unregisters the daemon, removes `/etc/resolver/test`, removes the browser CA certificate from the System Keychain, and uninstalls the menu-bar app + its LaunchAgent.

---

## Day-to-day management

```
devm service status
```

Prints `running`, `stopped`, or `not installed`.

```
devm service start
devm service stop
devm service restart
```

Start, stop, or restart the running daemon.

While a `devm start` is running, `devm service stop`, `devm service restart` and `devm upgrade` refuse, since stopping or replacing the daemon would interrupt the start: "a start is running for <project>; wait for it to finish or run `devm stop` in that project, then retry".

---

## `devm serve`

The entry point for the daemon process itself. Launchd invokes `devm serve` automatically when the service starts; you do not run this yourself under normal use.

Useful for ad-hoc foreground debugging: running `devm serve` directly in a terminal starts the daemon in the foreground; watch its log with `devm logs -f`.

---

## Daemon log

Read the daemon's log with `devm logs`:

```
devm logs                # the last 100 records
devm logs --since 30m    # the last 30 minutes
devm logs -f             # keep printing new records
```

It merges every source by time: the daemon (`daemon`), each VM (`vm`, and `softnet` for its network), each project's iron-proxy (`iron-proxy`), mutagen (`mutagen`) and the root helper (`helper`). `--source` picks sources and `--project` picks a project, e.g. `devm logs --source iron-proxy --project <name>`.

`~/Library/Logs/com.devm.service.err.log` holds what the daemon cannot put in that log: a crash or panic, a failure from before the log opens, and a line the log failed to take.

Install and uninstall subprocess output is captured separately to `~/Library/Logs/devm/install.log`. On install failure, devm tails the last 30 lines automatically; you can re-read the full file at any time.

---

## Common failures

### Daemon not running

`devm shell` and other commands that call the daemon API fail with `` the devm daemon is not running (nothing answers on <path>); start it with `devm service start` `` if the daemon is down. Check the state first:

```
devm service status
```

If `stopped`, start it:

```
devm service start
```

If the daemon fails to stay up, read `~/Library/Logs/com.devm.service.err.log` first: a crash, a panic or a failure at startup lands there. Then check its log:

```
devm logs --since 30m
```

### Plist points at a stale binary path

After a manual rebuild (e.g., `go build`) that places the binary at a new path, the existing plist still points at the old location. Re-running `devm install` rewrites the plist with the current binary path and restarts the daemon.

### Secret resolution

Secrets live in the on-disk store at `~/Library/Application Support/devm/secrets/<project>/<name>`. At `devm start`/`devm reconcile` time, the CLI process (running as your user) reads each `!secret` ref, resolves it against the store, and passes the resolved values to the daemon as proxy-tokens. The daemon itself also reads the store directly when it needs to rebuild a project's iron-proxy config on its own — respawning after an unexpected iron-proxy death, or converging a live `packages:` change — so secret-injecting projects heal the same as any other. See `devm skills get secrets` for how secrets are declared and handed off.
