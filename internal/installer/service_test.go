package installer

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/shellquote"
)

func TestBuildUninstallScript_ReapsIronProxyChildren(t *testing.T) {
	// The daemon's iron-proxy children survive its death by design
	// (setsid on spawn — see internal/host/ironproxy_discover.go). Uninstall must SIGTERM them
	// itself; without this the e2e harness has to reap orphans, and
	// real users end up with iron-proxy processes sitting on
	// loopback-IP:port bindings that leak across uninstall/reinstall.
	script := buildUninstallScript(identity.Prod, "/usr/local/bin/devm")

	require.True(t, strings.Contains(script, "launchctl bootout system/com.devm.service"),
		"script must SIGTERM the daemon via launchctl bootout")
	// Anchored on the identity's RuntimeDir()+"/iron-proxy/" (not a shared
	// "iron-proxy/*.yaml" glob): prod's pattern matches
	// .../devm/iron-proxy/, e2e's matches .../devm-e2e/iron-proxy/ —
	// disjoint, so `devm-e2e uninstall` can't reap the user's real
	// iron-proxy children.
	pkill := "pkill -TERM -f " + shellquote.Quote(identity.Prod.RuntimeDir()+"/iron-proxy/")
	require.True(t, strings.Contains(script, pkill),
		"script must pkill iron-proxy children anchored on this identity's runtime dir; got:\n%s", script)

	// Ordering: bootout the daemon first, THEN pkill iron-proxies.
	// The other order can race — daemon-supervisor might respawn a
	// SIGTERM'd child before we've killed it.
	bootIdx := strings.Index(script, "launchctl bootout")
	pkillIdx := strings.Index(script, "pkill -TERM -f")
	require.Greater(t, pkillIdx, bootIdx,
		"pkill iron-proxy must come after launchctl bootout; got:\n%s", script)
}

func TestBuildInstallScript_IncludesHelper(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:         "/usr/local/bin/devm",
		HelperExe:       "/tmp/devm-helper.stage-123",
		HelperFinalPath: "/usr/local/libexec/devm-helper",
		InstallUser:     "alice",
		NeedsDaemon:     true,
	})
	assert.Contains(t, script, "dscl . -create /Groups/_devm")
	assert.Contains(t, script, "/Library/LaunchDaemons/com.devm.helper.plist")
	// Bootstrap goes through our own retry-capable `_kardianos
	// bootstrap-helper` (see launchdBootstrapPlist), not a bare
	// `launchctl bootstrap` line — launchd can transiently EIO here
	// right after the bootout above, and a bare shell invocation has
	// no way to retry.
	assert.Contains(t, script, "_kardianos bootstrap-helper")
	assert.NotContains(t, script, "launchctl bootstrap system /Library/LaunchDaemons/com.devm.helper.plist")

	// The tempfile (HelperExe) is installed onto the final on-disk
	// path (HelperFinalPath) and then removed, before the plist is
	// written — the plist must reference the FINAL path, since
	// launchd invokes it long after the tempfile is gone. The
	// .sha256 sidecar is installed too — right after the binary,
	// before the tempfile cleanup — so a fresh install has a sidecar
	// at the destination for Extract's idempotency check on the next
	// run (and for e2e's install-marker assertion).
	installIdx := strings.Index(script, "install -m 0755 '/tmp/devm-helper.stage-123' '/usr/local/libexec/devm-helper'")
	require.GreaterOrEqual(t, installIdx, 0, "script must install the staged tempfile onto HelperFinalPath; got:\n%s", script)
	sidecarInstallIdx := strings.Index(script, "install -m 0644 '/tmp/devm-helper.stage-123.sha256' '/usr/local/libexec/devm-helper.sha256'")
	require.GreaterOrEqual(t, sidecarInstallIdx, 0, "script must install the sha256 sidecar onto HelperFinalPath+.sha256; got:\n%s", script)
	require.Less(t, installIdx, sidecarInstallIdx, "sidecar must be installed after the binary")
	rmIdx := strings.Index(script, "rm -f '/tmp/devm-helper.stage-123' '/tmp/devm-helper.stage-123.sha256'")
	require.GreaterOrEqual(t, rmIdx, 0, "script must remove the staged tempfile + sha256 sidecar; got:\n%s", script)
	require.Less(t, sidecarInstallIdx, rmIdx, "both installs must happen before the tempfile cleanup")
	plistIdx := strings.Index(script, "/Library/LaunchDaemons/com.devm.helper.plist")
	require.Less(t, rmIdx, plistIdx, "helper binary + sidecar must be installed (and tempfiles cleaned) before the plist references the final path")

	assert.Contains(t, script, "/usr/local/libexec/devm-helper")
	assert.NotContains(t, script, "<string>/tmp/devm-helper.stage-123</string>",
		"plist ProgramArguments must reference HelperFinalPath, not the HelperExe tempfile")

	// Regression pin: macOS 26's BSD install(1) rejects /dev/stdin when
	// its stdin is a pipe (bash heredocs) — "Inappropriate file type or
	// format". Fresh installs silently break. The plist must land via
	// an intermediate tempfile, not `install /dev/stdin <<EOF`.
	assert.NotContains(t, script, "install -m 0644 /dev/stdin",
		"BSD install on macOS 26+ refuses /dev/stdin from a pipe — use a tempfile intermediate")

	// The append must be guarded against duplicate GroupMembership
	// entries across repeated install runs (dscl -append has no
	// dedup of its own); TestInstallScript_GroupMembershipGuard runs it.
	assert.Contains(t, script, "dscl . -read '/Groups/_devm' GroupMembership 2>/dev/null | tr ' ' '\\n' | grep -qxF -- 'alice' || dscl . -append '/Groups/_devm' GroupMembership 'alice'\n")
}

// TestInstallScript_GroupMembershipGuard runs the script's membership
// line against a fake dscl printing dscl-shaped output: the user is
// appended exactly when no member has exactly its name, so a member
// alice-x or xalice does not stand in for alice.
func TestInstallScript_GroupMembershipGuard(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:     "/usr/local/bin/devm",
		NeedsGroup:  true,
		InstallUser: "alice",
	})
	var line string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "GroupMembership") {
			require.Empty(t, line, "more than one membership line in:\n%s", script)
			line = l
		}
	}
	require.NotEmpty(t, line, "no membership line in:\n%s", script)

	for name, tc := range map[string]struct {
		read   string
		append bool
	}{
		"no members":            {read: "", append: true},
		"only a longer name":    {read: "GroupMembership: alice-x\n", append: true},
		"names around it":       {read: "GroupMembership: xalice alice-x alice.b\n", append: true},
		"a member":              {read: "GroupMembership: bob alice\n", append: false},
		"first member":          {read: "GroupMembership: alice alice-x\n", append: false},
		"the multi-line format": {read: "GroupMembership:\n alice-x alice\n", append: false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			readOut := filepath.Join(dir, "read")
			appended := filepath.Join(dir, "appended")
			require.NoError(t, os.WriteFile(readOut, []byte(tc.read), 0o644))
			fake := "#!/bin/sh\ncase \"$2\" in\n-read) cat " + shellquote.Quote(readOut) + " ;;\n-append) echo \"$*\" >> " + shellquote.Quote(appended) + " ;;\n*) exit 9 ;;\nesac\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "dscl"), []byte(fake), 0o755))

			cmd := exec.Command("/bin/sh", "-ec", line)
			cmd.Env = append(os.Environ(), "PATH="+dir+":/usr/bin:/bin")
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "output: %s", out)

			got, err := os.ReadFile(appended)
			if tc.append {
				require.NoError(t, err, "alice was not appended")
				assert.Equal(t, ". -append /Groups/_devm GroupMembership alice\n", string(got))
			} else {
				assert.ErrorIs(t, err, os.ErrNotExist, "alice was appended again: %s", got)
			}
		})
	}
}

func TestBuildInstallScript_SkipsHelperWhenExeEmpty(t *testing.T) {
	// Empty HelperExe means "not needed this run" (already
	// installed and daemon in sync) — the block must not appear at
	// all, not even the idempotent group-creation line.
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:     "/usr/local/bin/devm",
		NeedsDaemon: true,
	})
	assert.NotContains(t, script, "_devm")
	assert.NotContains(t, script, "com.devm.helper")
}

// TestBuildInstallScript_NeedsGroupWithoutHelper pins the dedicated
// needsGroup gate: the group can need (re)creating even when the
// helper itself doesn't need reinstalling (e.g. the group was deleted
// externally).
func TestBuildInstallScript_NeedsGroupWithoutHelper(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:    "/usr/local/bin/devm",
		NeedsGroup: true,
	})
	assert.Contains(t, script, "dscl . -create /Groups/_devm")
	assert.NotContains(t, script, "com.devm.helper", "helper block itself must stay skipped")
}

// TestBuildInstallScript_NeedsAliasesAssertsWholePool pins the
// aliases gate: when true, the script (re)asserts every alias in
// cfg's pool, not a diffed subset (ifconfig alias creation is
// idempotent, so re-asserting present aliases is a harmless no-op).
func TestBuildInstallScript_NeedsAliasesAssertsWholePool(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:      "/usr/local/bin/devm",
		NeedsAliases: true,
	})
	// Derived from Prod rather than hardcoded so this doesn't silently
	// stop covering the actual pool if Prod's bounds ever change.
	for n := identity.Prod.PoolStart; n <= identity.Prod.PoolEnd; n++ {
		assert.Contains(t, script, fmt.Sprintf("ifconfig lo0 alias 127.42.0.%d", n))
	}
}

func TestBuildInstallScript_SkipsAliasesWhenNotNeeded(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe: "/usr/local/bin/devm",
	})
	assert.NotContains(t, script, "ifconfig lo0 alias")
}

// TestBuildInstallScript_InstallsMenuAppRootOwned pins that a
// non-empty MenuAppSrcPath emits the rm/ditto/chown block that
// root-owns /Applications/<name>.app. Without root ownership, the
// next `devm upgrade` (also running under sudo) hits permission-denied
// removing _CodeSignature entries — user-visible breakage. The block
// runs regardless of NeedsDaemon: the upgrade path always sets
// MenuAppSrcPath and the sudo prompt already fired for the daemon
// swap anyway.
func TestBuildInstallScript_InstallsMenuAppRootOwned(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:        "/usr/local/bin/devm",
		MenuAppSrcPath: "/var/folders/xyz/devm-app-stage/devm.app",
		MenuAppDstPath: "/Applications/devm.app",
	})
	assert.Contains(t, script, "rm -rf '/Applications/devm.app'")
	assert.Contains(t, script, "ditto '/var/folders/xyz/devm-app-stage/devm.app' '/Applications/devm.app'")
	assert.Contains(t, script, "chown -R root:wheel '/Applications/devm.app'")

	// Ordering: rm before ditto before chown. A chown that ran before
	// ditto would chown an empty destination.
	rmIdx := strings.Index(script, "rm -rf '/Applications/devm.app'")
	dittoIdx := strings.Index(script, "ditto '/var/folders/xyz/devm-app-stage/devm.app'")
	chownIdx := strings.Index(script, "chown -R root:wheel '/Applications/devm.app'")
	require.Less(t, rmIdx, dittoIdx, "rm must come before ditto")
	require.Less(t, dittoIdx, chownIdx, "ditto must come before chown")
}

// TestBuildInstallScript_MenuAppBlock_WritesVersionMarker pins that a
// non-empty MenuAppVersion writes the version marker inside the copied
// bundle and root-owns it, so `devm upgrade` can tell the installed
// bundle is current without fetching the release tarball.
func TestBuildInstallScript_MenuAppBlock_WritesVersionMarker(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:        "/usr/local/bin/devm",
		MenuAppSrcPath: "/tmp/src/devm.app",
		MenuAppDstPath: "/Applications/devm.app",
		MenuAppVersion: "0.35.0",
	})
	assert.Contains(t, script, "echo '0.35.0' > '/Applications/devm.app/.devm-installed-version'")
	assert.Contains(t, script, "chown root:wheel '/Applications/devm.app/.devm-installed-version'")
}

// TestBuildInstallScript_MenuAppBlock_NoMarkerWhenVersionEmpty pins that
// an empty MenuAppVersion skips the marker write.
func TestBuildInstallScript_MenuAppBlock_NoMarkerWhenVersionEmpty(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:        "/usr/local/bin/devm",
		MenuAppSrcPath: "/tmp/src/devm.app",
		MenuAppDstPath: "/Applications/devm.app",
		MenuAppVersion: "",
	})
	assert.NotContains(t, script, ".devm-installed-version")
}

// TestBuildInstallScript_SkipsMenuAppWhenSrcEmpty pins that the dev
// path (no DEVM_INSTALL_APP_SRC) doesn't emit the .app block at all —
// dev keeps the user-space installMenuApp fallback in runInstallFlow,
// avoiding a sudo prompt just to refresh a locally-built .app.
func TestBuildInstallScript_SkipsMenuAppWhenSrcEmpty(t *testing.T) {
	script := buildInstallScript(identity.Prod, installInputs{
		DevmExe:     "/usr/local/bin/devm",
		NeedsDaemon: true,
	})
	assert.NotContains(t, script, "/Applications/devm.app")
	assert.NotContains(t, script, "ditto")
	assert.NotContains(t, script, "chown -R root:wheel")
}

// TestHelperPlistContent_UsesResolvedProgramPathAndIdentity pins the
// plist design: ProgramArguments points at the sibling helper binary
// path (where install extracted it from the embed), and
// Label/GroupName/log paths all derive from the identity, and every
// path root writes for the helper (its log store, launchd's output
// files) is under root-owned /Library/Logs, none in the user's home.
func TestHelperPlistContent_UsesResolvedProgramPathAndIdentity(t *testing.T) {
	for _, tc := range []struct {
		cfg                         identity.Config
		label, group, store, logsAt string
	}{
		{identity.Prod, "com.devm.helper", "_devm", "/Library/Logs/devm/helper", "/Library/Logs/devm/com.devm.helper"},
		{identity.E2E, "com.devm.e2e.helper", "_devm-e2e", "/Library/Logs/devm-e2e/helper", "/Library/Logs/devm-e2e/com.devm.e2e.helper"},
	} {
		content := helperPlistContent(tc.cfg, "/usr/local/bin/devm-helper")
		assert.Contains(t, content, "<string>"+tc.label+"</string>")
		assert.Contains(t, content, "<string>"+tc.group+"</string>")
		assert.Contains(t, content, `    <key>ProgramArguments</key>
    <array>
        <string>/usr/local/bin/devm-helper</string>
        <string>--log-store</string>
        <string>`+tc.store+`</string>
    </array>
`)
		assert.Contains(t, content, `    <key>StandardOutPath</key>
    <string>`+tc.logsAt+`.out.log</string>
    <key>StandardErrorPath</key>
    <string>`+tc.logsAt+`.err.log</string>
`)
		assert.NotContains(t, content, "/Users/")
	}
}

// The helper's log dir is made as root before launchd starts the helper
// and opens its output files there.
func TestBuildInstallScript_CreatesHelperLogRoot(t *testing.T) {
	for _, cfg := range []identity.Config{identity.Prod, identity.E2E} {
		script := buildInstallScript(cfg, installInputs{
			DevmExe:         "/usr/local/bin/devm",
			HelperExe:       "/tmp/devm-helper.stage-123",
			HelperFinalPath: "/usr/local/bin/devm-helper",
			InstallUser:     "alice",
		})
		group := "_" + cfg.Name
		// The group exists before anything is given to it.
		groupIdx := strings.Index(script, "dscl . -create /Groups/"+group+" ")
		require.GreaterOrEqual(t, groupIdx, 0, "script must create the group; got:\n%s", script)
		bootstrapIdx := strings.Index(script, "_kardianos bootstrap-helper")

		mkdir := "install -d -o root -g " + group + " -m 0750 " + shellquote.Quote("/Library/Logs/"+cfg.Name) + "\n"
		mkdirIdx := strings.Index(script, mkdir)
		require.GreaterOrEqual(t, mkdirIdx, 0, "script must create the helper log root for the group only; got:\n%s", script)
		require.Less(t, groupIdx, mkdirIdx)
		require.Less(t, mkdirIdx, bootstrapIdx)

		// launchd's output files, made before launchd opens them.
		label := cfg.LaunchdLabelHelper()
		for _, f := range []string{label + ".out.log", label + ".err.log"} {
			q := shellquote.Quote("/Library/Logs/" + cfg.Name + "/" + f)
			made := "touch " + q + " && chown root:" + group + " " + q + " && chmod 0640 " + q + "\n"
			madeIdx := strings.Index(script, made)
			require.GreaterOrEqual(t, madeIdx, 0, "script must make %s group-readable only; got:\n%s", f, script)
			require.Less(t, mkdirIdx, madeIdx)
			require.Less(t, madeIdx, bootstrapIdx)
		}
	}
}

// The helper's logs are root-owned, so the user cannot delete them:
// uninstall's root script must.
func TestBuildUninstallScript_RemovesHelperLogRoot(t *testing.T) {
	for _, cfg := range []identity.Config{identity.Prod, identity.E2E} {
		script := buildUninstallScript(cfg, "/usr/local/bin/"+cfg.Name)
		rm := "rm -rf " + shellquote.Quote("/Library/Logs/"+cfg.Name) + "\n"
		rmIdx := strings.Index(script, rm)
		require.GreaterOrEqual(t, rmIdx, 0, "script must remove the helper log root; got:\n%s", script)
		// After the helper is booted out, or it recreates its store.
		require.Less(t, strings.Index(script, "launchctl bootout "+cfg.LaunchdTargetHelper()), rmIdx)
	}
}

func TestBuildUninstallScript_RemovesAliases(t *testing.T) {
	script := buildUninstallScript(identity.Prod, "/usr/local/bin/devm")
	assert.Contains(t, script, "launchctl bootout system/com.devm.helper")
	// Alias cleanup for all 20 addresses.
	for n := 1; n <= 20; n++ {
		assert.Contains(t, script, fmt.Sprintf("ifconfig lo0 -alias 127.42.0.%d", n))
	}
	assert.Contains(t, script, "rm -f /Library/LaunchDaemons/com.devm.helper.plist")
	// The helper binary + sha256 sidecar were extracted onto
	// helperSourcePath(exe) (sibling of the devm binary) at install
	// time; uninstall must reap both, not just the plist.
	assert.Contains(t, script, "rm -f '/usr/local/bin/devm-helper' '/usr/local/bin/devm-helper.sha256'")
}

// TestBuildUninstallScript_NoTartDelete regression-pins that tart
// delete never appears in the root-scoped uninstall script. tart
// images live in the invoking user's ~/.tart/, so a `tart delete`
// inside `sudo bash -c "$script"` would look in /var/root/.tart/,
// silently find nothing, and leave the user's base image behind. The
// actual base-image deletion (gated on cfg.DeleteBaseImageOnUninstall,
// spec §8.3) lives in runPrivilegedUninstall, unprivileged, as the
// invoking user. Covered end-to-end by e2e/scripts/assert-e2e-
// uninstalled.sh.
func TestBuildUninstallScript_NoTartDelete(t *testing.T) {
	for _, cfg := range []identity.Config{identity.Prod, identity.E2E} {
		script := buildUninstallScript(cfg, "/usr/local/bin/"+cfg.Name)
		assert.NotContainsf(t, script, "tart delete",
			"buildUninstallScript(%s) must not include `tart delete` — moved to runPrivilegedUninstall", cfg.Name)
	}
}

func TestResolveInstallUser_UsesSudoUserWhenPresent(t *testing.T) {
	t.Setenv("SUDO_USER", "alice")
	t.Setenv("USER", "root")
	name, home, err := resolveInstallUser(func(_ string) (*user.User, error) {
		return &user.User{Username: "alice", HomeDir: "/Users/alice"}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "alice", name)
	assert.Equal(t, "/Users/alice", home)
}

func TestResolveInstallUser_FallsBackToUser(t *testing.T) {
	t.Setenv("SUDO_USER", "")
	t.Setenv("USER", "bob")
	name, home, err := resolveInstallUser(func(_ string) (*user.User, error) {
		return &user.User{Username: "bob", HomeDir: "/Users/bob"}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "bob", name)
	assert.Equal(t, "/Users/bob", home)
}

func TestResolveInstallUser_RefusesRoot(t *testing.T) {
	t.Setenv("SUDO_USER", "")
	t.Setenv("USER", "root")
	_, _, err := resolveInstallUser(nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot install as root")
}

// TestLaunchdTargetIsIdentityAware and TestLaunchdPlistIsIdentityAware lock
// the invariant that launchdBootstrap/launchdBootout compose their
// launchctl arguments from the identity.Config they are given rather
// than a hardcoded prod string. These exist so that a regression back to
// `const launchdTarget = "system/com.devm.service"` (etc.) has a test
// sitting right next to the helpers pinning the identity-driven values.
func TestLaunchdTargetIsIdentityAware(t *testing.T) {
	want := "system/com.devm.service"
	got := identity.Prod.LaunchdTargetDaemon()
	assert.Equal(t, want, got)
}

func TestLaunchdPlistIsIdentityAware(t *testing.T) {
	want := "/Library/LaunchDaemons/com.devm.service.plist"
	got := identity.Prod.LaunchdPlistDaemon()
	assert.Equal(t, want, got)
}

// withNoBootstrapBackoff replaces launchdBootstrapBackoff with an
// all-zero schedule of the same length for the duration of a test, so
// retry tests don't actually sleep. Package tests never run t.Parallel
// (verified: no other test in this package does), so mutating the
// package-level var is safe.
func withNoBootstrapBackoff(t *testing.T) {
	t.Helper()
	orig := launchdBootstrapBackoff
	zeroed := make([]time.Duration, len(orig))
	launchdBootstrapBackoff = zeroed
	t.Cleanup(func() { launchdBootstrapBackoff = orig })
}

// TestLaunchdBootstrapPlist_RetriesTransientEIO pins the fix for the
// intermittent `launchctl bootstrap` failure right after a `bootout` +
// plist rm on the same label: launchd needs a moment to clear its
// internal registration state, and the identical command retried a
// beat later succeeds with no other change. First call returns the
// transient EIO signature; second call succeeds — launchdBootstrapPlist
// must return nil having called run exactly twice.
func TestLaunchdBootstrapPlist_RetriesTransientEIO(t *testing.T) {
	withNoBootstrapBackoff(t)

	var calls int
	run := func(args ...string) (string, error) {
		calls++
		require.Equal(t, []string{"bootstrap", "system", "/Library/LaunchDaemons/com.devm.service.plist"}, args)
		if calls == 1 {
			return "Bootstrap failed: 5: Input/output error", errors.New("exit status 5")
		}
		return "", nil
	}

	err := launchdBootstrapPlist(identity.Prod.LaunchdPlistDaemon(), run)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "must retry exactly once after the transient EIO before succeeding")
}

// TestLaunchdBootstrapPlist_NonTransientErrorFailsFast pins that only
// the known transient-EIO signature is retried — any other launchctl
// failure (e.g. a genuinely malformed plist) must propagate on the
// first attempt, not silently retry and mask a real problem.
func TestLaunchdBootstrapPlist_NonTransientErrorFailsFast(t *testing.T) {
	withNoBootstrapBackoff(t)

	var calls int
	run := func(args ...string) (string, error) {
		calls++
		return "Bootstrap failed: 22: Invalid argument", errors.New("exit status 22")
	}

	err := launchdBootstrapPlist(identity.Prod.LaunchdPlistDaemon(), run)
	require.Error(t, err)
	assert.Equal(t, 1, calls, "non-transient errors must not be retried")
	assert.Contains(t, err.Error(), "Invalid argument")
}

// TestLaunchdBootstrapPlist_ExhaustsRetriesOnPersistentEIO pins the
// "give up eventually" side: if the EIO never clears, the function
// must not retry forever — it stops after len(launchdBootstrapBackoff)
// attempts and surfaces the last error, wrapped.
func TestLaunchdBootstrapPlist_ExhaustsRetriesOnPersistentEIO(t *testing.T) {
	withNoBootstrapBackoff(t)

	var calls int
	run := func(args ...string) (string, error) {
		calls++
		return "Bootstrap failed: 5: Input/output error", errors.New("exit status 5")
	}

	err := launchdBootstrapPlist(identity.Prod.LaunchdPlistDaemon(), run)
	require.Error(t, err)
	assert.Equal(t, len(launchdBootstrapBackoff), calls)
	assert.Contains(t, err.Error(), "failed after retries")
}

// A mutagen daemon left running when uninstall deletes the runtime dir
// keeps its lock on the deleted file, so the next install's daemon
// starts beside it, and the old one's exit later unlinks the new one's
// socket. removeRuntimeDir must stop the lock holder first.
func TestRemoveRuntimeDir_StopsTheMutagenDaemonFirst(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := identity.E2E
	daemonDir := filepath.Join(c.RuntimeDir(), "mutagen", "data", "daemon")
	require.NoError(t, os.MkdirAll(daemonDir, 0o700))
	lock := filepath.Join(daemonDir, "daemon.lock")
	require.NoError(t, os.WriteFile(lock, nil, 0o600))

	// Stands in for `mutagen daemon run`: holds the lock file open.
	holder := exec.Command("sh", "-c", `exec 3<"$0"; exec sleep 60`, lock)
	require.NoError(t, holder.Start())
	exited := make(chan struct{})
	go func() { _ = holder.Wait(); close(exited) }()
	t.Cleanup(func() { _ = holder.Process.Kill() })
	require.Eventually(t, func() bool {
		out, _ := exec.Command("lsof", "-t", lock).Output()
		return strings.TrimSpace(string(out)) == strconv.Itoa(holder.Process.Pid)
	}, 5*time.Second, 50*time.Millisecond, "the stand-in never opened the lock")

	require.NoError(t, removeRuntimeDir(c))

	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("the lock holder is still running after removeRuntimeDir")
	}
	_, err := os.Stat(c.RuntimeDir())
	assert.True(t, os.IsNotExist(err), "runtime dir still present: %v", err)
}

// An lsof killed by a signal says nothing about the daemon lock's
// holder, so the runtime dir, which a running daemon may hold, stays.
func TestRemoveRuntimeDir_KeepsTheDirWhenLsofIsKilled(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c := identity.E2E
	dataDir := filepath.Join(c.RuntimeDir(), "mutagen", "data")
	require.NoError(t, os.MkdirAll(dataDir, 0o700))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "lsof"), []byte("#!/bin/sh\nkill -KILL $$\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))

	err := removeRuntimeDir(c)

	assert.ErrorContains(t, err, "stop mutagen daemon before removing the runtime dir")
	assert.ErrorContains(t, err, "exit -1")
	assert.DirExists(t, dataDir)
}
