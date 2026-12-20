---
name: lifecycle
description: devm VM lifecycle commands — shell, start, reconcile, stop, teardown, status, validate. Use when you need to bring a VM up, apply config changes, or take it down.
---

# VM lifecycle command reference

## Command cheat-sheet

| Command | What it does |
|---|---|
| `devm install` | Installs the daemon (LaunchDaemon) + menu-bar app (LaunchAgent). One sudo prompt for the daemon; the app install is non-sudo. |
| `devm uninstall` | Removes both. |
| `devm shell [-- COMMAND]` | Attach a shell (or run COMMAND) inside a fully started sandbox. Errors if the project is not started, or while its start is running. |
| `devm start` | Cold-start (or adopt-in-place) the sandbox. Reads the approved `devm.yaml` and drives every provisioning stage; refuses with "run `devm approve`" when the config files differ from the approval. |
| `devm approve` | Review the changes to `devm.yaml`, `devm.me.yaml`, `devm.sh` and `devm.me.sh` since they were last approved and advance the snapshot. Interactive-only; no `--yes` flag ever. |
| `devm run <fn>` | Run a function from the approved `devm.sh` / `devm.me.sh` on the Mac. Refuses with "run `devm approve`" when the config files differ from the approval. |
| `devm reconcile` | Diff the current config against the in-VM snapshot, apply live-bucket changes, and, on approval, restart or recreate the VM for restart- or recreate-bucket changes. |
| `devm stop` | Stop the VM (preserves disk). Use to free resources without losing installed state. |
| `devm teardown` | Destroy the VM and delete its disk image. Needed to re-run an edited `install()`; recreate-bucket `devm.yaml` changes are applied by `devm reconcile` on approval. |
| `devm status` | Show VM state, active sessions, approved changes not yet applied, which config files differ from the approval, routing, DNS, CA trust, and proxy health. |
| `devm validate` | Lint `devm.yaml` (and `devm.me.yaml` if present) without touching the VM. |
| `devm pop <path>` | Guest-only. Open `<path>` on the Mac as a browser tab on the project's bundled filestash service (`https://files.<project>.<tld>`). On the Mac itself use `open <path>` directly — `pop` only exists on the guest. |
| `devm resolve <path>` | Guest-only. Print the Mac-side mirror path for a guest path (read-only registry lookup). Exits 2 if `<path>` is not inside any known workspace. |
| `devm init <name>` | Register the current directory as a devm project. Creates the per-project state directory and seed devm.yaml. |
| `devm propose` | Signal that devm.yaml, devm.me.yaml, devm.sh, or devm.me.sh has been edited and is ready for review. The daemon compares all four against the last-approved snapshot and records every one that changed. |
| `devm propose` (guest) | Guest-side signal-only endpoint. Same signal as the Mac's `devm propose` — bytes reach the Mac via sync. |

---

## `devm shell`

Attach only — never starts, provisions, or adopts a VM. `devm exec` behaves the same.

- **A start is running** → prints `a start is running for <project>; `devm status` shows it` and exits non-zero.
- **Not started** (the VM is not running, never finished provisioning — the daemon has no baseline for it, whatever its guest reports — or `devm.target` is not active) → prints `not started — run `devm start`` and exits non-zero.
- **Started** → becomes `ssh` to the VM (`devm-<project>` in devm's own `ssh_config`), interactive, or running `[-- COMMAND]` if given. The exit code is the command's, or 255 when ssh itself fails. The shell exits but the VM keeps running.

## `devm start`

The sole command that cold-starts or adopts the sandbox. It refuses when the config files differ from the approval (see **The approve gate** below). The daemon checks the VM's state, then does one of three things: **warm no-op** (already provisioned and running), **adopt-in-place** (provisioned before, now running outside devm), or **cold start** (stopped/absent, or recreating a VM that never finished provisioning or whose provisioning was interrupted). Returns once `devm.target` is active — it never attaches a shell itself; run `devm shell` afterward for that.

The daemon runs the start; `devm start` shows its steps and the guest's output as they happen, and exits with its result. Closing the terminal or killing `devm start` does not stop the start: it runs on in the daemon, and `devm status` shows the step it is on and, once it ends, how it ended. Only a cancel stops it:

- **Ctrl-C** prints `cancelling the start of <project>; cleaning up (Ctrl-C again to stop waiting)`, waits while the daemon cleans up as it does after a failed start, and exits 130. A second Ctrl-C prints `stopped waiting; the host is still cleaning up <project>; `devm status` shows when it is done` and exits 130; the cleanup goes on.
- **`devm stop`** cancels it too (see `devm stop`). A `devm start` still showing that start prints `the start of <project> was cancelled` and exits 130.

A second `devm start` while one runs refuses: `a start is already running for <project>; `devm status` shows its progress, `devm stop` cancels it`. A start cut off by the daemon itself stopping (a crash, a reboot) is cleaned up when the daemon comes back, as a failed start is, and `devm status` shows `last start: failed at <step>: daemon restarted`.

If provisioning succeeds but devm cannot record the applied config (the baseline), `devm start` exits non-zero saying so, and the VM is kept running. What devm holds next depends on whether the VM had a baseline before this start. With none, devm treats the VM as never provisioned, and the next `devm start` recreates it. With one, the failed write leaves it in place: devm treats the config applied before this start as the applied one until a cold start records the new one, so fix the cause, then run `devm stop`, then `devm start`. If a baseline exists but does not parse, `devm start`, `devm shell`, `devm reconcile` and `devm status` refuse, naming the file and the parse error; devm never deletes or recreates a VM because of it.

### Never finished provisioning

The daemon records a baseline (the applied config) only when a start finishes provisioning. A VM that exists without one — a first `devm start` that failed, a VM started outside devm before any start finished — is recreated whatever it is doing and whatever its guest reports: `devm start` stops and deletes it, then cold-starts a fresh one from the approved config. A cold start on its disk would keep the disk size and base image, and could skip `install()` and `docker:` if the guest wrote the first-boot marker itself. This recreate takes no lifecycle snapshots: a VM that never finished provisioning has no applied config to back up. A VM torn down to start a fresh one loses its baseline with it.

### Warm no-op

If the VM has a baseline, is running (`Running=true`) and `devm.target` is active, the VM is already fully provisioned: `devm start` skips provisioning entirely and returns 0 immediately. It also clears any record of a config being applied that an earlier start could not clear when it ended (see `devm reconcile`).

### Adopt-in-place

If the VM has a baseline and is running but `devm.target` is **not** active, it was started outside devm — most commonly a bare `tart run` after `devm stop`. `devm start` checks for `/run/devm/provisioning` (written before the composed provisioning script starts, removed when it finishes successfully):

- **Absent** → the VM is running unprovisioned this boot, and (per the boot-integrity gate below) still inert and egress-locked. `devm start` adopts it in place: the daemon checks the approve gate, revives the project's iron-proxy under the approved config's allow-list, and the same provisioning tail as a cold start then runs against the already-running VM with the approved config, skipping `StartVM` and the exec-ready poll.
- **Present** → a previous provisioning run was interrupted (daemon crash, host sleep, killed exec) and left the guest in an unknown intermediate state. `devm start` never provisions onto a dirty slate: it stops and deletes the VM, then falls through to a fresh cold start.

### Cold start

If the VM is stopped or absent (or was just torn down above), `devm start`:

1. Sends a `StartVM` request to the daemon, which checks the approve gate, parses the approved config, resolves its `!secret` references from the on-disk secret store, starts the VM and applies the approved network allow-list. Everything after this step provisions that approved config.
2. Polls `tart exec <vmName> true` until exit 0, or up to 60 seconds.
3. Runs the provisioning tail described below (shared with adopt-in-place).
4. Returns 0 once `devm.target` is active. The VM keeps running; attach with `devm shell`, or use `devm stop` to stop it.

### The boot-integrity gate

The base image boots **locked and inert**. Egress is locked from the moment the VM comes up; `devm.target` — the unit that gates access to services and the shell — is installed but not enabled. Nothing user-facing starts on a bare boot. A VM the daemon didn't drive through provisioning (direct `tart run`, or a crash before provisioning began) therefore stays inert and locked: no ssh, no reachable services, no egress.

Provisioning is the daemon's job, not the guest's own boot sequence. It walks the guest and the Mac side through these stages, in this order:

| Stage | Side | When | What it does |
|---|---|---|---|
| `bundle` | guest | every run | Extract `/opt/devm` into the guest and run `install.sh` (guest CA install, PATH symlinks, mutagen-agent, systemd setup). Also flushes the base image's boot-time nftables lock — softnet is the egress boundary now. |
| `volume-sync` | Mac | every run, if `volumes:` or `repos:` is set | Establish a mutagen sync session for every volume and repo entity and wait for the initial sync to converge, so later stages see hydrated workspace + volume state. |
| `repo-clone` | guest | every run, per repo | Clone the repo into the guest through iron-proxy. Repos with existing mirror content adopt in place instead: once the sync has filled the guest, the guest's git checks that HEAD names a commit that is there, and a corrupt repo fails the start, naming the mirror and git's message and saying how to inspect it (the mirror may hold commits that exist nowhere else, so devm never suggests deleting it). The host bounds both waits with its own deadlines: a sync fails when it makes no progress for 10 minutes, or at 2 hours however much it reports, and the guest's git gets a minute. A check that could not run says so and judges nothing. A repo that already has a checkout, including one restored from the kept Mac mirror, gets its `origin` set to the approved `url` in the guest, once the sync has filled it, when devm has not applied that `url` there: on a sandbox devm has never finished provisioning (new or recreated), for a repo added since the last start, or when the repo's `url` changed since the last start. Otherwise it keeps the `origin` it has. |
| `open` | guest | first boot, `startup()` defined in devm.sh, any service declares `templates:`, or a pending `packages:` diff | Egress opens fully for this window so `apt-get`, `curl … \| bash`, and friends work. |
| `packages` | guest | first boot (full list), or any later boot with a pending `packages:` diff | `apt-get update` + `apt-get install -y <packages>` on first boot; a targeted apt add/remove converge on a later boot. Both flow through the `apt_run` helper (per-file `Acquire::Retries=3` plus an outer three-attempt retry-with-backoff loop) so a transient mirror stall no longer tears the VM down. |
| `install` | guest | first boot only, if `install()` is defined in devm.sh | Run the `install()` function's body, open network. |
| `docker` | guest | first boot only, if `docker.enabled: true` | Install the Docker engine + runc shim; gate docker with everything else so it only starts after enforcement. |
| `templates` | guest | every boot, if any service declares `templates:` | Render every declared template file into its output path. |
| `startup` | guest | every boot, if `startup()` is defined in devm.sh | Run the `startup()` function's body, open network. |
| `enforce` | Mac | every run | Flip softnet's egress policy authority back to restricted. No in-guest work — this is the Mac-side boundary that marks the classifier's teardown/debuggable split. A failure at or before this point is devm's own enforcement being broken, not a user service. |
| `services` | guest | every run | `daemon-reload` + `unmask ssh`; enable + start each declared service unit; health-poll each (bounded, tolerates `Type=oneshot`) until active/healthy or timeout — **before** `devm.target` starts. |
| _(finish)_ | guest | every run | `systemctl start devm.target` — brings up the gated services (ssh, docker, and your service units), all under enforcement. **Access is granted only now.** |

"Side" names where the stage marker is emitted from: `guest` stages come from the composed provisioning script; `Mac` stages come from the Mac-side orchestrator between guest scripts.

Any failing command aborts the whole provisioning run before `devm.target` starts, so a failure never grants access. `services` is the only stage that leaves the VM running for in-place debugging — a failure there is the user's service definition being broken *after* everything else worked. A failure at any earlier stage (from `bundle` through `enforce`) tears the VM down — `devm start` promises loud failure, never a half-created VM left behind. `templates` deliberately does not keep the VM even though it runs after `install()`/`docker:` (it runs under open egress, before `enforce` installs the real allowlist — a VM kept alive on a `templates` failure would be sitting there unenforced).

`install`/`docker` are gated by the `/var/lib/devm/provisioned` marker and only run once, on first boot; they're skipped on a later cold start (`devm stop` + `devm start` reuses the same disk, so installed tools and built artifacts are still there). `packages` runs its full list on first boot like the others, but also converges a pending `packages:` diff on a later cold start (a running VM instead converges the same diff live, via `devm reconcile`, under the project's current `network.allow` — see `packages` in the schema reference). `startup()` and `templates` run on every boot that opens the window. Restart-time workload otherwise comes back via systemd — enabled units auto-start when `devm.target` activates, and `devm stop` powers the guest off cleanly (`systemctl poweroff`) so docker containers with a restart policy are recorded as running-on-boot and come back up.

---

## `devm reconcile`

**VM never created, or never finished provisioning:** exits 0 without applying anything or prompting, printing:

```
Sandbox stopped; config changes will apply on next `devm start`.
```

A VM devm never finished provisioning (a first `devm start` that failed, a VM started outside devm) has no applied config, whatever its guest reports. The next `devm start` recreates it from the approved config, so every change applies, `disk`, the base image and `docker` included.

**VM stopped:** applies nothing to it: no iron-proxy, project IP, route or baseline change. Changes the next `devm start` cold start applies (live, egress and restart changes) are listed under "will apply on next `devm start`". If that is all, reconcile prints the line above and exits 0. A teardown change (e.g. `docker.enabled`, `disk`, the base image) is not applied by a start, which keeps the disk, so reconcile prompts to recreate the sandbox, as for a running VM: in a terminal it asks, `--yes` skips the question, and with no terminal and no `--yes` it refuses with "stdin is not a terminal; pass --yes". On approval it deletes the VM and starts a fresh one. If the applied config has an `on_teardown: true` snapshot (or `on_stop: true`, for a restart), reconcile refuses before asking: a snapshot can't be taken from a stopped VM (see `devm stop`).

**VM running but never provisioned:** refuses, since devm has no applied config to diff against; run `devm start`, which recreates it from the approved config.

Reconcile applies the approved config: the daemon parses it from the approved snapshot, never from the working copy (see **The approve gate**).

While a `devm start` is running, `devm reconcile` refuses with "a start is running for <project>"; so does `devm snapshot restore` on the Mac, and `devm purge` skips that project. If an earlier start could not clear its record of the config it was applying when it ended, `devm reconcile` refuses with "a start of <project> is in progress or was interrupted; run `devm start` to finish it, then reconcile". Running `devm start` clears it.

**VM running:** reads the in-VM snapshot (last-applied `schema.Config`), diffs the approved config against it via `ComputeAllChanges`, and splits changes by bucket:

- **BucketLive changes** are passed to `ApplyLive` and reported as applied. These kinds are actively wired today:
  - Per-service `env` add / remove / change — daemon pipes an updated bundle into the guest, rewriting `/etc/environment`.
  - `template` add / change / remove — re-runs the installer dispatcher script inside the VM via `tart exec`.
  - A secondary repo added — cloned into the guest when nothing is there. A checkout already there (its kept Mac mirror, or the guest's own) is kept, and its `origin` is set to the approved `url` in the guest, once the sync has filled it, as `repo-clone` does on a start.
  
  All other BucketLive kinds (ports, path, service unit fields) have no apply path in `ApplyLive` and take effect at the next cold start, even though reconcile reports them as applied.

- **Package add / remove** is also BucketLive, but converges through a separate path, not `ApplyLive`: the daemon runs the apt diff inside the VM under the project's current `network.allow` — no allowlist widening, no restore, no teardown, no restart. `deb.debian.org` and `security.debian.org` (plus `download.docker.com` when `docker.enabled: true`) need to already be in `network.allow` for the diff to succeed.

- **BucketRestartVM changes** (e.g. `memory`/`cpu` overrides, `repos.<name>.url`/`secret`, or any change to the primary repo) are surfaced as pending under a distinct "restart" section, separate from recreate. On approval `devm reconcile` stops the VM (preserving its disk — no teardown) and cold-starts it again in the same call to pick up the change. This is deterministic — the applying restart runs the freshly-composed provisioning script, so the change takes effect on that restart, not on some later boot.

- **BucketTeardownVM changes** are surfaced as pending under the "recreate" section. `devm reconcile` prompts the user (or refuses with "stdin is not a terminal" when there is no terminal and no `--yes`); on approval it tears down the VM and cold-starts it again in the same call. The stop or teardown runs as `devm stop` or `devm teardown` does, keeping the project's routes; one that fails prints `recreate (<flavor>): ` and the daemon's error, one interrupted lists the steps that ran, and either way ``run `devm reconcile` again to finish`` follows.

**Flags:** `--yes` / `-y` (skip the restart/recreate confirmation), `--json`, `--skip-snapshot` (skip lifecycle snapshots for this run).

`--json` reports `next_action`, one of:

- `applied`: changes were applied to the running VM.
- `nothing_to_do`: nothing changed; or the VM was never created, or never finished provisioning (it may be stopped), and its next `devm start` creates it fresh from the approved config.
- `start_required`: the VM is stopped, devm provisioned it before, and its next `devm start` applies the pending changes.
- `needs_approval`: a restart or recreate waits for confirmation (or `--yes`).

---

## `devm stop`

The daemon runs the stop; the command shows its steps. If the project's start is running, the daemon cancels it first and waits for it to clean up (as a failed start does) before anything else; the start never finished, so no `on_stop` snapshot is taken, and `devm stop` says so. A start on a VM that was never provisioned deletes the VM when cancelled, and `devm stop` then says `The cancelled start of <project> left no VM.` Then the VM is stopped, without prompting. The VM disk is preserved; installed packages and service state survive. The next `devm start` performs a cold start (which is fast because the disk and packages are already in place).

Ctrl-C prints `stopping the stop of <project> after the step it is on (Ctrl-C again to stop waiting)`; the daemon finishes the step it is on (or stops waiting for a cancelled start, stopping nothing), and `devm stop` lists the steps that ran, prints ``run `devm stop` again to finish`` and exits 130. Every step is safe to run again. A second Ctrl-C prints ``stopped waiting; the host is still finishing stop of <project>; `devm status` shows its state`` and exits 130. The command's connection ending any other way does not stop it. A stop that fails prints the daemon's error and the same ``run `devm stop` again to finish``, and exits 1. A stop or teardown while another runs for the project is refused: `a stop is running for <project>; wait for it to finish, then retry`.

Before the VM stops, each of the project's mutagen sessions is flushed and paused; the next `devm start` resumes them. devm finds a project's sessions by their `devm-project` label, never by session name.

`on_stop: true` snapshots are taken first, from the running VM. On a VM that is already stopped they can't be, so `devm stop` refuses: `the sandbox is stopped, so the <entry> snapshot can't be taken; run `devm start` first, or pass --skip-snapshot`. `devm teardown` does the same for `on_teardown: true` snapshots, before it asks for confirmation. A VM that no longer exists has nothing to snapshot, so a stop or teardown of one goes ahead without snapshots, saying so; that is how a teardown that deleted the VM but could not remove its baseline finishes when run again.

---

## `devm teardown`

Refuses first if an `on_teardown: true` snapshot can't be taken (see `devm stop`), then prompts for confirmation (skip with `--yes` / `-y`), then cancels a running start as `devm stop` does. With an `on_teardown: true` snapshot it instead refuses while a start runs, deleting nothing: `a start is running for <project>; wait for it to finish so teardown can take its snapshot, or pass --skip-snapshot`. A start that began during the prompt is cancelled first, and teardown then refuses with `the start of <project> was cancelled, so the on_teardown snapshot can't be taken; nothing was deleted. Run `devm start`, or pass --skip-snapshot`. Teardown also forgets the project's last start, so it leaves `devm status --all`. Before stopping, the daemon removes this project's routes; then it stops the VM, terminates its sessions, deletes the VM disk image, and removes the baseline, the last start, the folder's binding, the ssh keys and leftover files, in that order. A step that fails fails the teardown; Ctrl-C and a second Ctrl-C work as for `devm stop`; either way, running `devm teardown` again finishes it. All installed state is lost; the next `devm start` performs a full cold start from scratch.

The project's mutagen sessions (those labelled `devm-project=<name>`) are terminated before the VM is deleted; volume data on the Mac stays.

Required after any **teardown-bucket** change (see Bucket semantics below).

---

## Mutagen sessions the daemon cleans up

The daemon's watchdog checks every project's mutagen sessions against `tart list` each pass, one project at a time, and leaves a project alone while a command holds it:

- **VM gone** (deleted outside `devm teardown`): its sessions are terminated.
- **VM stopped and nothing will start it again** (it stopped after a daemon restart, or the host rebooted): its unpaused sessions are paused, unflushed. A VM the daemon supervises is started again after a crash, a bare `tart stop` or an in-guest poweroff, so its sessions are left as they are.
- **A volume or repo no longer in the applied config**: its session is terminated. A project whose applied config the daemon cannot read keeps such sessions, and the daemon logs why.

## Sessions made before session labels

A project that was running when devm was upgraded keeps the sessions an older devm made, which carry no `devm-project` label, until its next start. They still sync, but devm cannot tell them apart by label, so `devm status` shows them as `made by an older devm, without labels` and suggests `devm stop && devm start`. devm finds them by their guest instead:

- `devm stop` flushes and pauses them, as it does the project's other sessions, and leaves a paused one as it is; none is terminated, so the next start can resume each with its sync history. A failed flush is logged, and the session is still paused.
- `devm teardown` terminates them with the project's other sessions.
- `devm start` (or a live reconcile of that entry) terminates each and creates it again with labels. It flushes each first, resuming a paused one whose volume or repo is still configured; a paused one whose entry was removed is terminated as it is. If a flush fails, the start stops and names the session.
- The watchdog applies its VM-gone and VM-stopped rules to them too.

---

## `devm status`

Reports (text or `--json`):

| Field | What it shows |
|---|---|
| Sandbox name | VM name from `project.name` |
| State | `absent` / `stopped` / `running` |
| Active sessions | TTY, command, PID, owner (running VMs only; probed via `tart exec`) |
| Pending changes | Running VMs: how many of the approved config's changes the VM does not have yet, live and recreate (the daemon compares the approval with the applied config; the working copy plays no part), pointing at `devm reconcile` |
| Approve gate | Which of `devm.yaml`, `devm.me.yaml`, `devm.sh`, `devm.me.sh` differ from the last approval (a hash compare; nothing in them is parsed or rendered), pointing at `devm approve`; and an approved `devm.yaml` that does not parse, which `devm start` and `devm reconcile` refuse |
| Routing | Proxy mode, per-hostname route table, proxy reachability |
| DNS health | Whether the system resolver can reach the daemon's DNS for `*.test` names |
| CA trust | Whether devm's browser CA root is trusted in the System Keychain (see `devm skills get routing`, The devm CAs) |
| Proxy health | Whether something is listening on `:443` (500ms TCP dial) |
| Start | While a start runs: `start: running: <step> (since HH:MM:SS)`. After a failed start: `last start: failed at <step>: <error>`; after a cancelled one: `last start: cancelled`. Nothing after a start that succeeded. |

`devm status --all` shows one row per project the daemon knows about. A project whose start is running shows `(starting)` after its VM state; one whose last start failed shows `(start failed)`.

---

## `devm validate`

The devm daemon validates `devm.yaml` and `devm.me.yaml` (if present) against the schema with `config.Load`, without touching the VM, so `devm validate` needs the daemon running. On success, prints `OK — N service(s) configured` and exits 0.

<!-- migration-note-start -->
`config.Load` runs `CheckUnknownKeys` before the typed parse. Any key that isn't part of the current schema — a typo, or a field removed in a newer devm — hard-fails with an `unknown field "<key>" at <scope>` error listing the valid keys, rather than being silently dropped. There is no per-key migration pointer; removed keys (e.g. `project.id`, `project.vm_name`, `network.allowed_domains`, `project.hostname_apex`) simply surface as unknown fields.
<!-- migration-note-end -->

---

## The approve gate

The daemon persists a byte-level snapshot of the last-approved
`devm.yaml`, `devm.me.yaml`, `devm.sh`, and `devm.me.sh` (each if
present) per project under
`<RuntimeDir>/<projectID>/approved-snapshot/`. Gated commands
(`devm start`, `devm reconcile`, `devm run`) refuse when the current
file bytes differ from the snapshot. When they match, what the command
applies is the config parsed from the snapshot's bytes, and `devm run`
sources the snapshot's `devm.sh` and `devm.me.sh`, so a file edited
after the check changes nothing until it is approved. `devm run` takes
its functions, `env:` and `path:` from the approved files too. On refusal the error
points at `devm approve`, an interactive-only verb that prints the
diff and prompts y/N. **No `--yes` flag.** The human must be present
at the terminal to answer; scripts cannot approve. What is approved is
exactly the files shown: if any of them changed while the prompt
waited, approve refuses and asks you to re-run it. The diff shows every
byte: each character outside printable ASCII and newline (a carriage
return, an escape sequence, a bidi override, an invisible or look-alike
character) is shown as `<U+XXXX>`, each tab as `\t` and each space
that ends a line as `<SP>`, all in reverse video, and a file's last
line without a final newline is followed by `\ No newline at end of
file`. A warning names each
file and line that holds such a character, and each added or changed
line that holds a tab or trailing whitespace (bash reads both: they can
move where a heredoc ends), above the diff and again before the prompt. Approving a `devm.yaml` that does not parse succeeds, followed by a warning that `devm start` and `devm reconcile` refuse it until a fixed one is approved. The menu-bar app
shows that a project's config has diverged, but approving is done with
`devm approve`.

Nothing is approved without `devm approve`. A project with no
approval — a fresh clone, or the first `devm start` in a folder — is
refused until you run `devm approve`, which shows the whole of
devm.yaml and devm.sh (and devm.me.yaml, devm.me.sh, if present) to
approve.

devm remembers every project folder it has seen, identified by the
folder itself (a symlink or another case of its path is the same
folder):

- Once a project is approved or set up there, the folder belongs to
  that `project.name`. Every command that acts on the project there
  (`devm start`, `shell`, `exec`, `stop`, `teardown`, `reconcile`,
  `status`, `run`, `cp`, `volume`, `snapshot`, `secret`, `passthrough`,
  `denials`, `route`, `propose`, and `devm approve`) is refused under
  another name ("this folder belongs to project A; devm.yaml now says
  B"), and a project is not started, reconciled or approved from
  another folder (a second checkout of it) while its own still exists.
  `devm volume` takes the project's repos and volumes from the approved
  config, and refuses with "run `devm approve`" when the working copy
  differs from it.
- `devm teardown` releases the folder but keeps what was last approved
  there. Nothing is approved again without `devm approve`: if
  devm.yaml, devm.me.yaml, devm.sh or devm.me.sh changed — a new
  `project.name` included — `devm start` refuses with "run
  `devm approve`", and `devm approve` shows the diff against that last
  approval. Until then, the other commands there refuse a new name
  ("this folder last held project A; devm.yaml now says B").
- devm refuses to run from a folder inside its own data directory
  (`~/Library/Application Support/devm/…`), where the VM's repos and
  volumes are mirrored.

To rename a project: with the old name still in devm.yaml, run
`devm teardown`; change `project.name`; run `devm approve` (it shows
the rename and any other change); then `devm start`.

`devm status` shows the approve state as an informational line
("Approve gate: up to date." or "Approve gate: devm.yaml has changed
since last approval — review and approve it with `devm approve`."). Status never blocks.

---

## Bucket semantics

Every change kind is assigned to exactly one bucket in the `changeBucket` map (`internal/reconcile/diff.go`). The bucket determines what action is needed.

### BucketLive

`devm reconcile` handles these without stopping or destroying the VM. `network.allow` and secret value changes also fall here: the daemon regenerates iron-proxy's config and respawns it in place — no VM restart, no prompt.

Currently wired in `ApplyLive` (changes take effect immediately):

| Kind | Mechanism |
|---|---|
| Per-service env add / remove / change, top-level env add / remove / change, `path` change | Daemon pipes an updated bundle into the guest, rewriting `/etc/environment` (all three share the bundle-rebuild path) |
| Template add / change / remove | Runs installer dispatcher script in the VM via `tart exec` |
| `cron` add / remove / change | Daemon pipes an updated bundle into the guest and re-runs the installer, which reconciles the cron timers (see `cron` in the schema reference) |
| `devm.sh` / `devm.me.sh` add / remove / change | Daemon pipes an updated bundle carrying the approved files into the guest; the installer removes a deleted one (see **`devm.sh` and `devm.me.sh` edits** below) |

Also live, but converged outside `ApplyLive` (the reconcile handler applies it first, via a dedicated packages applier, before calling `ApplyLive`):

| Kind | Mechanism |
|---|---|
| `packages` add / remove | Top-level `packages:` list differs (set semantics — reordering is a no-op). Daemon runs the apt diff inside the VM under the project's current `network.allow` (`deb.debian.org`, `security.debian.org`, plus `download.docker.com` when `docker.enabled: true` need to be allowed already). A stopped VM converges the same diff on its next boot's open window instead. |

Classified BucketLive but no apply path in `ApplyLive` (take effect at next cold start):

| Kind | Note |
|---|---|
| Port add / remove / change | Softnet ingress reconciles port publishing off the merged snapshot elsewhere — no in-guest action needed for the port itself |
| Service `exec`, `restart`, `after`, `workdir`, `user`, `systemd` override, `hostname` | No apply code in `ApplyLive` |

### BucketTeardownVM

The VM must be fully deleted and recreated. `devm reconcile` surfaces these as pending and, on confirmation, tears the VM down and rebuilds it from scratch in the same call.

| Kind | Trigger |
|---|---|
| Image change | `base_image:` field differs. Note: `BaseImage` is an empty struct with no fields; structural equality is always true, so `KindImageChange` cannot fire from a `devm.yaml` edit. |
| Identity change | `project:` identity fields differ |
| Docker enabled change | `docker.enabled` differs |
| Disk change | Effective disk size differs (unset means the base default; see `disk` in the schema reference) |

### BucketRestartVM

VM stop + cold start — no teardown, no data loss. `devm reconcile` surfaces these under a "restart" section, distinct from recreate.

| Kind | Trigger |
|---|---|
| Memory / CPU change | `memory:`/`cpu:` differ. Applied via `tart set` on the stopped VM. |
| Repo URL / Secret change | `repos.<name>.url` or `repos.<name>.secret` differs — iron-proxy clones the repo at VM boot using these values. |

### `devm.sh` and `devm.me.sh` edits

An approved edit to `devm.sh` or `devm.me.sh` is a live change, even
one that changes only a function body. Until `devm reconcile` applies
it, `devm status` counts it as pending, and `devm reconcile` lists it
as `~ script devm.sh` (`+` when the file is new, `-` when it was
deleted). Applying it copies the approved files into the running VM at
`/opt/devm`, where the snapshot hooks read them; an approved deletion of
`devm.me.sh` removes it there. It does not restart the VM and does not
re-run `install()` or `startup()`. Services, cron jobs and
`devm run` source the synced copies in `/home/devm`, so they see a new
function body the next time they start.

`install()` and `startup()` run only at the lifecycle events that run
them: after editing `install()`, only a `devm teardown` + `devm start`
re-runs it (it's gated by the first-boot marker, so a plain restart
won't pick it up). After editing `startup()`, a `devm stop` +
`devm start` is enough — it runs on every boot that opens the
provisioning window.
