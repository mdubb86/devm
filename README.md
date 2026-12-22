# devm

A Mac+VM dev sandbox tool. Single Go binary + Claude Code plugin.

## Install

```bash
# Homebrew (recommended for Mac):
brew install mdubb86/tap/devm

# Curl one-liner:
curl -fsSL https://raw.githubusercontent.com/mdubb86/devm/main/scripts/install.sh | bash
```

Both paths drop devm on your PATH and ship the same binary
(darwin/arm64 + darwin/amd64). To upgrade later:

```bash
brew upgrade mdubb86/tap/devm   # if you installed via brew
devm upgrade                    # if you installed via curl or manually
```

`devm version` prints the installed version + commit + build date.

### Wire into Claude Code

Once devm is on your PATH, install the Claude Code skill stubs:

```bash
npx skills add mdubb86/devm -g --agent claude-code
```

> Note the argument order: `skills add` wants the source *before* the
> flags. Putting the flags first errors with "Missing required argument:
> source".

That drops one skill under `~/.claude/skills/`: a small discovery
stub (`devm`). Claude Code auto-activates it when working with
`devm.yaml`, then the stub
calls `devm skills list` / `devm skills get <name>` to fetch the
workflow content from this binary (so it stays version-locked).

For project-local install drop `-g`; for other agents swap
`--agent claude-code` for `--agent '*'` (or your agent of choice).
The `--agent claude-code` flag is the critical bit — without it the
installer drops to `.agents/skills/…` and Claude Code won't see it.

## Quickstart

```bash
cd ~/your-project
devm validate     # check devm.yaml
devm approve      # review and approve devm.yaml (nothing starts until it is approved)
devm start        # boot and provision the sandbox
devm shell        # drop into the sandbox
devm reconcile    # apply later devm.yaml changes
devm version      # current version + build info
devm upgrade      # self-update (no-op for brew installs)
```

**Your project needs a `repos:` block in `devm.yaml`** — devm clones each
repo into its own disk image at the first start, and the clone survives
`devm teardown`. Simplest form:

```yaml
repos:
  main:
    secret: gh_token      # names a secret in devm's store; iron-proxy substitutes it in the git-clone Authorization header
```

When `url:` is omitted, devm derives it from `git remote get-url origin`
in the project directory. `devm.yaml` is edited on the Mac; a change
applies after `devm approve` and `devm reconcile` there. See `devm skills get schema`
for the full shape (multiple repos, `volumes:`, sizes).

## devm.yaml affordances

A few things devm does so your `devm.yaml` and `devm.sh` don't have to:

* **`apt-get update` already ran.** On first boot devm refreshes the apt indexes
  before `packages:` and `install()`, so `install()` can `apt-get install -y <pkg>`
  directly.
* **Failures surface with captured output.** `install()` and `startup()` run under
  a timeout with their output captured; when one fails, `devm start` names the
  stage and prints what it wrote.
* **The `ncurses-term` package is installed** (modern terminfo for TUIs).

## Hiding devm.yaml from git

devm.yaml lives at the project root. Keep it out of the repo without tracking a `.gitignore` entry:

```bash
echo devm.yaml >> .git/info/exclude
echo devm.me.yaml >> .git/info/exclude
```

`.git/info/exclude` is git's per-clone ignore list — shared across worktrees of the same repo via `git-common-dir`.

## Docker builds and iron-proxy

When you set `docker.enabled: true` in `devm.yaml`, devm installs upstream
`buildkitd` v0.28.1 as a systemd service, points its OCI worker at
`devm-runc-shim`, and registers it with buildx as builder `devm`. The
Docker CLI shim (`/usr/local/bin/docker`, shadowing the real docker at
`/usr/bin/docker`) rewrites `docker build …` to
`docker buildx build --builder devm …`; every other subcommand passes
through unchanged. Because every RUN step's sandbox is then prepared
by `devm-runc-shim` — same as any other container start — build-time
HTTPS is transparent: no CA-install RUN block, no Dockerfile changes
at all.

Runtime containers get the same treatment. `docker run`, `docker create`,
and `docker exec` also route through `devm-runc-shim`, which bind-mounts
`/etc/ssl/certs/ca-certificates.crt` into the container and appends the
caenv CA env vars (`SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, etc.) to the
OCI spec's `process.env`. If your `docker run` invocation or the
Dockerfile's `ENV` already sets one of those vars, your value wins.

See `recipes/service/docker.md` for the full recipe — the two egress
paths, the env-var table, and troubleshooting.
