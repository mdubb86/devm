package installer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/daemon/daemontest"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/release"
	"github.com/mdubb86/devm/internal/route"
	"github.com/mdubb86/devm/internal/wire"
)

type upgradeHarness struct {
	out, errOut  bytes.Buffer
	fetchCalls   int
	installCalls int
	installEnv   []string
	markerPath   string
	// syncsAfterInstall is, for each recipes sync, how many install
	// re-execs had run before it.
	syncsAfterInstall []int
}

// newUpgradeHarness stubs every upgrade seam: latest release latest, a
// marker file in a temp dir holding marker (nil means no file), and
// recording fetch/install stubs.
func newUpgradeHarness(t *testing.T, latest string, marker *string) *upgradeHarness {
	t.Helper()
	h := &upgradeHarness{markerPath: filepath.Join(t.TempDir(), menuAppVersionMarker)}
	noDaemonHome(t)
	if marker != nil {
		if err := os.WriteFile(h.markerPath, []byte(*marker), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	oldClassify, oldDetect, oldUpdate := classifyFn, detectLatestFn, selfUpdateFn
	oldSync, oldFetch, oldInstall, oldMarker := syncRecipesFn, fetchAppFn, installExecFn, markerPathFn
	oldFetchTimeout, oldRecipesTimeout := appFetchTimeout, recipesSyncTimeout
	t.Cleanup(func() {
		classifyFn, detectLatestFn, selfUpdateFn = oldClassify, oldDetect, oldUpdate
		syncRecipesFn, fetchAppFn, installExecFn, markerPathFn = oldSync, oldFetch, oldInstall, oldMarker
		appFetchTimeout, recipesSyncTimeout = oldFetchTimeout, oldRecipesTimeout
	})

	classifyFn = func(context.Context, string, release.BrewLister) release.Source { return release.SourceManual }
	detectLatestFn = func(context.Context) (*latestRelease, bool, error) {
		return &latestRelease{Version: latest, AssetURL: "https://example.invalid/devm.tar.gz"}, true, nil
	}
	selfUpdateFn = func(context.Context, *latestRelease, string) error { return nil }
	syncRecipesFn = func(context.Context, identity.Config, string) error {
		h.syncsAfterInstall = append(h.syncsAfterInstall, h.installCalls)
		return nil
	}
	fetchAppFn = func(context.Context, string) (string, func(), error) {
		h.fetchCalls++
		return "/tmp/fake/devm.app", func() {}, nil
	}
	installExecFn = func(_ context.Context, _ string, env []string) error {
		h.installCalls++
		h.installEnv = env
		return nil
	}
	markerPathFn = func(identity.Config) string { return h.markerPath }
	return h
}

// run upgrades identity.Prod from running version 0.35.0.
func (h *upgradeHarness) run() error {
	return runUpgrade(context.Background(), identity.Prod, "0.35.0", "/usr/local/bin/devm", &h.out, &h.errOut)
}

func (h *upgradeHarness) envHas(kv string) bool {
	for _, e := range h.installEnv {
		if e == kv {
			return true
		}
	}
	return false
}

func strp(s string) *string { return &s }

func TestUpgrade_AllCurrent_NoNetworkNoSudo(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", strp("0.35.0"))
	if err := h.run(); err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	out := h.out.String()
	i1 := strings.Index(out, "CLI: already at 0.35.0")
	i2 := strings.Index(out, "menu-bar app: already at 0.35.0")
	i3 := strings.Index(out, "recipes:")
	if i1 < 0 || i2 < i1 || i3 < i2 {
		t.Fatalf("stage lines missing or out of order:\n%s", out)
	}
	if h.fetchCalls != 0 {
		t.Errorf("fetchAppFn called %d times, want 0", h.fetchCalls)
	}
	if h.installCalls != 1 {
		t.Errorf("install re-exec called %d times, want 1", h.installCalls)
	}
	if h.envHas("DEVM_INSTALL_APP_SRC=/tmp/fake/devm.app") {
		t.Error("DEVM_INSTALL_APP_SRC set although no app was fetched")
	}
}

func TestUpgrade_CLICurrentAppStale_RunsStage2(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", strp("0.34.0"))
	assertStage2Ran(t, h)
}

func TestUpgrade_MarkerMissing_RunsStage2(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", nil)
	assertStage2Ran(t, h)
}

func TestUpgrade_MarkerCorrupt_RunsStage2(t *testing.T) {
	for name, content := range map[string]string{
		"empty":      "",
		"garbage":    "\xff\xfe\x00\x80not-a-version",
		"whitespace": " \n\t\n",
	} {
		t.Run(name, func(t *testing.T) {
			h := newUpgradeHarness(t, "0.35.0", strp(content))
			assertStage2Ran(t, h)
		})
	}
}

func assertStage2Ran(t *testing.T, h *upgradeHarness) {
	t.Helper()
	if err := h.run(); err != nil {
		t.Fatalf("runUpgrade: %v", err)
	}
	out := h.out.String()
	for _, want := range []string{"CLI: already at 0.35.0", "menu-bar app: installing 0.35.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout missing %q:\n%s", want, out)
		}
	}
	if h.fetchCalls != 1 {
		t.Errorf("fetchAppFn called %d times, want 1", h.fetchCalls)
	}
	if h.installCalls != 1 {
		t.Fatalf("install re-exec called %d times, want 1", h.installCalls)
	}
	for _, kv := range []string{"DEVM_INSTALL_APP_SRC=/tmp/fake/devm.app", "DEVM_INSTALL_VERSION=0.35.0"} {
		if !h.envHas(kv) {
			t.Errorf("install env missing %q", kv)
		}
	}
}

func TestUpgrade_MarkerTrailingNewlineIsCurrent(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", strp("0.35.0\n"))
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if h.fetchCalls != 0 {
		t.Error("marker with trailing newline treated as stale")
	}
}

func TestUpgrade_CLIStale_UpdatesBinary(t *testing.T) {
	h := newUpgradeHarness(t, "0.36.0", strp("0.36.0"))
	updated := false
	selfUpdateFn = func(context.Context, *latestRelease, string) error { updated = true; return nil }
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if !updated {
		t.Error("selfUpdateFn not called")
	}
	if !strings.Contains(h.out.String(), "CLI: upgraded to 0.36.0") {
		t.Errorf("missing upgrade line:\n%s", h.out.String())
	}
}

// The recipes cache is the daemon's, so recipes sync once the upgraded
// daemon is installed, and only then.
func TestUpgrade_RecipesSyncAfterTheDaemonInstall(t *testing.T) {
	h := newUpgradeHarness(t, "0.36.0", strp("0.34.0"))
	if err := h.run(); err != nil {
		t.Fatal(err)
	}
	if len(h.syncsAfterInstall) != 1 || h.syncsAfterInstall[0] != 1 {
		t.Errorf("recipes synced after %v install re-execs, want once after 1", h.syncsAfterInstall)
	}

	h = newUpgradeHarness(t, "0.36.0", strp("0.34.0"))
	installExecFn = func(context.Context, string, []string) error { return errors.New("sudo refused") }
	if err := h.run(); err == nil {
		t.Fatal("upgrade succeeded with a failed install")
	}
	if len(h.syncsAfterInstall) != 0 {
		t.Error("recipes synced although the daemon install failed")
	}
}

// The sync runs the upgraded binary's `recipes sync`, which is in sync
// with the daemon just installed, once that daemon answers.
func TestSyncRecipes_RunsTheUpgradedBinary(t *testing.T) {
	serveInstalledDaemon(t)
	dir := t.TempDir()
	args := filepath.Join(dir, "args")
	bin := filepath.Join(dir, "devm")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho \"$@\" > "+args+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syncRecipes(context.Background(), identity.Prod, bin); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(args)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "recipes sync\n" {
		t.Errorf("ran %q, want `recipes sync`", got)
	}

	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'releases endpoint returned 503' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	err = syncRecipes(context.Background(), identity.Prod, bin)
	if err == nil || !strings.Contains(err.Error(), "releases endpoint returned 503") {
		t.Errorf("err = %v, want the sync's own message", err)
	}
}

// serveInstalledDaemon serves a test daemon on identity.Prod's socket
// under a fresh HOME, standing in for the daemon the upgrade installed.
func serveInstalledDaemon(t *testing.T) {
	t.Helper()
	noDaemonHome(t)
	srv, _ := daemontest.New(t, identity.Prod, wire.Build{}, host.NewStateCache(), route.New(identity.Prod.TLD))
	ln, err := srv.Listen()
	if err != nil {
		t.Fatal(err)
	}
	srv.ServeForTest(t, ln)
}

func TestUpgrade_RecipesSyncFails_WarnsAndContinues(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", strp("0.35.0"))
	syncRecipesFn = func(context.Context, identity.Config, string) error { return errors.New("network down") }
	if err := h.run(); err != nil {
		t.Fatalf("recipes failure should warn not fail: %v", err)
	}
	if !strings.Contains(h.errOut.String(), "warning: recipes sync failed (network down)") {
		t.Errorf("stderr missing warning:\n%s", h.errOut.String())
	}
}

func TestUpgrade_FetchTimeout_ReturnsActionableError(t *testing.T) {
	h := newUpgradeHarness(t, "0.35.0", strp("0.34.0"))
	appFetchTimeout = 20 * time.Millisecond
	fetchAppFn = func(ctx context.Context, _ string) (string, func(), error) {
		select {
		case <-ctx.Done():
			return "", nil, ctx.Err()
		case <-time.After(5 * time.Second):
			return "/tmp/fake/devm.app", func() {}, nil
		}
	}
	err := h.run()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want wrapping DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "re-run `devm upgrade`") {
		t.Errorf("error lacks recovery hint: %v", err)
	}
	if h.installCalls != 0 {
		t.Error("install re-exec reached after fetch failure")
	}
	if b, _ := os.ReadFile(h.markerPath); string(b) != "0.34.0" {
		t.Errorf("marker changed to %q", b)
	}
}

func TestUpgrade_BrewSourced_RefusesBeforeStages(t *testing.T) {
	h := newUpgradeHarness(t, "0.36.0", strp("0.34.0"))
	classifyFn = func(context.Context, string, release.BrewLister) release.Source { return release.SourceBrew }
	detectLatestFn = func(context.Context) (*latestRelease, bool, error) {
		t.Error("detectLatestFn called")
		return nil, false, nil
	}
	selfUpdateFn = func(context.Context, *latestRelease, string) error {
		t.Error("selfUpdateFn called")
		return nil
	}
	err := h.run()
	var ee exitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("err = %v, want exitError{1}", err)
	}
	if !strings.Contains(h.errOut.String(), "brew upgrade mdubb86/tap/devm") {
		t.Errorf("stderr lacks brew hint:\n%s", h.errOut.String())
	}
	if h.fetchCalls != 0 || h.installCalls != 0 {
		t.Errorf("stages ran: fetch=%d install=%d", h.fetchCalls, h.installCalls)
	}
}

// A stop running in the daemon stops the upgrade before anything,
// since the upgrade ends by restarting the daemon.
func TestUpgrade_RefusesWhileAStopRuns(t *testing.T) {
	h := newUpgradeHarness(t, "0.36.0", strp("0.34.0"))
	serveBusy(t, busyHandler(t, nil, []string{"p"}))
	classifyFn = func(context.Context, string, release.BrewLister) release.Source {
		panic("upgrade went past the busy check")
	}
	err := h.run()
	if err == nil || err.Error() != "a stop or teardown is running for p; wait for it to finish, then retry" {
		t.Fatalf("err = %v", err)
	}
}

// A start running in the daemon stops the upgrade before anything,
// since the upgrade ends by restarting the daemon.
func TestUpgrade_RefusesWhileAStartRuns(t *testing.T) {
	h := newUpgradeHarness(t, "0.36.0", strp("0.34.0"))
	serveBusy(t, busyHandler(t, []string{"p"}, nil))
	classifyFn = func(context.Context, string, release.BrewLister) release.Source {
		panic("upgrade went past the start check")
	}
	err := h.run()
	if err == nil || err.Error() != "a start is running for p; wait for it to finish or run `devm stop` in that project, then retry" {
		t.Fatalf("err = %v", err)
	}
}
