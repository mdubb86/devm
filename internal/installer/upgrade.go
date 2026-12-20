package installer

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	selfupdate "github.com/creativeprojects/go-selfupdate"
	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/release"
	"github.com/mdubb86/devm/internal/wire"
	"github.com/spf13/cobra"
)

// Test seams; production uses the real implementations.
var (
	classifyFn     = release.Classify
	detectLatestFn = detectLatest
	selfUpdateFn   = selfUpdate
	syncRecipesFn  = syncRecipes
	fetchAppFn     = fetchAppFromRelease
	installExecFn  = runInstallReexec
	markerPathFn   = menuAppMarkerPath

	recipesSyncTimeout = 2 * time.Minute
	appFetchTimeout    = 10 * time.Minute
)

// latestRelease is the newest published devm release. raw is what the
// updater needs to swap the CLI binary.
type latestRelease struct {
	Version  string
	AssetURL string
	raw      *selfupdate.Release
}

// exitError asks the caller to exit with Code after the message has
// already been printed.
type exitError struct{ Code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

func newUpgradeCmd(cfg identity.Config, build wire.Build) *cobra.Command {
	return &cobra.Command{
		Use:   "upgrade",
		Short: "Upgrade devm to the latest release",
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true

			execPath, err := os.Executable()
			if err != nil {
				return fmt.Errorf("resolving executable path: %w", err)
			}
			execPath, err = filepath.EvalSymlinks(execPath)
			if err != nil {
				return fmt.Errorf("resolving symlinks: %w", err)
			}

			err = runUpgrade(cmd.Context(), cfg, build.Version, execPath, os.Stdout, os.Stderr)
			var ee exitError
			if errors.As(err, &ee) {
				os.Exit(ee.Code)
			}
			return err
		},
	}
}

// runUpgrade runs four independently gated stages so that re-running
// `devm upgrade` after any partial failure finishes the job: CLI
// binary, menu-bar app, daemon install, recipes. It refuses first
// while a start or a stop runs: the daemon install restarts the daemon,
// and a Homebrew upgrade's install does too. cfg is the install to
// upgrade; version is the running binary's.
func runUpgrade(ctx context.Context, cfg identity.Config, version, execPath string, out, errOut io.Writer) error {
	if err := refuseIfBusy(ctx, cfg); err != nil {
		return err
	}
	if classifyFn(ctx, execPath, release.DefaultBrewLister()) == release.SourceBrew {
		fmt.Fprintf(errOut, "devm is installed via Homebrew:\n  %s\n\nTo upgrade, run:\n  brew upgrade mdubb86/tap/devm\n\n(Refusing to self-update — would create a brew/binary version mismatch.)\n", execPath)
		return exitError{Code: 1}
	}

	rel, found, err := detectLatestFn(ctx)
	if err != nil {
		return fmt.Errorf("detecting latest release: %w", err)
	}
	if !found {
		fmt.Fprintln(out, "no release found")
		return nil
	}

	if err := stage1CLI(ctx, rel, version, execPath, out); err != nil {
		return err
	}
	appSrc, cleanup, err := stage2App(ctx, cfg, rel, out)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := stage3DaemonInstall(ctx, execPath, rel.Version, appSrc); err != nil {
		return err
	}
	stage4Recipes(ctx, cfg, execPath, out, errOut)
	return nil
}

// stage1CLI swaps the CLI binary when upstream is newer than version,
// this build's.
func stage1CLI(ctx context.Context, rel *latestRelease, version, execPath string, out io.Writer) error {
	latest, err := semver.NewVersion(rel.Version)
	if err != nil {
		return fmt.Errorf("parsing latest version %q: %w", rel.Version, err)
	}
	current, err := semver.NewVersion(version)
	if err != nil {
		return fmt.Errorf("parsing running version %q: %w", version, err)
	}
	if !latest.GreaterThan(current) {
		fmt.Fprintf(out, "CLI: already at %s\n", version)
		return nil
	}
	if err := selfUpdateFn(ctx, rel, execPath); err != nil {
		return fmt.Errorf("updating binary: %w", err)
	}
	fmt.Fprintf(out, "CLI: upgraded to %s\n", rel.Version)
	return nil
}

// stage2App fetches the release's menu-bar app unless the installed
// bundle's version marker already matches. The returned cleanup is
// non-nil whenever err is nil.
func stage2App(ctx context.Context, cfg identity.Config, rel *latestRelease, out io.Writer) (string, func(), error) {
	if readMenuAppMarker(cfg) == rel.Version {
		fmt.Fprintf(out, "menu-bar app: already at %s\n", rel.Version)
		return "", func() {}, nil
	}
	fmt.Fprintf(out, "menu-bar app: installing %s\n", rel.Version)
	ctx, cancel := context.WithTimeout(ctx, appFetchTimeout)
	defer cancel()
	appSrc, cleanup, err := fetchAppFn(ctx, rel.AssetURL)
	if err != nil {
		return "", nil, fmt.Errorf("menu-bar app fetch: %w — re-run `devm upgrade` to retry", err)
	}
	return appSrc, cleanup, nil
}

// stage3DaemonInstall re-execs the newly written binary's `devm
// install`. It can't run in-process: this process was compiled from the
// old version, whose fingerprint matches the still-running daemon, so
// install would see no drift and never restart the daemon onto the new
// bytes. It runs unconditionally; install's own per-step detection skips
// whatever is already current.
func stage3DaemonInstall(ctx context.Context, execPath, version, appSrc string) error {
	env := append(os.Environ(), "DEVM_INSTALL_VERSION="+version)
	if appSrc != "" {
		env = append(env, "DEVM_INSTALL_APP_SRC="+appSrc)
	}
	if err := installExecFn(ctx, execPath, env); err != nil {
		return fmt.Errorf("post-upgrade install: %w — re-run `devm upgrade` to retry", err)
	}
	return nil
}

// stage4Recipes refreshes recipes, which release on their own cadence.
// The cache is the daemon's, so it runs once the upgraded daemon is
// installed. Best-effort: a failure here warns and never fails the
// upgrade.
func stage4Recipes(ctx context.Context, cfg identity.Config, execPath string, out, errOut io.Writer) {
	ctx, cancel := context.WithTimeout(ctx, recipesSyncTimeout)
	defer cancel()
	if err := syncRecipesFn(ctx, cfg, execPath); err != nil {
		fmt.Fprintf(errOut, "warning: recipes sync failed (%v). Run `devm recipes sync` to retry.\n", err)
		return
	}
	fmt.Fprintln(out, "recipes: synced ok")
}

func runInstallReexec(ctx context.Context, execPath string, env []string) error {
	c := exec.CommandContext(ctx, execPath, "install")
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	c.Stdin = os.Stdin
	c.Env = env
	return c.Run()
}

func menuAppMarkerPath(cfg identity.Config) string {
	return filepath.Join("/Applications", menuAppBundleName(cfg)+".app", menuAppVersionMarker)
}

// readMenuAppMarker returns cfg's installed menu-bar app's recorded
// version, or "" when the marker is missing or unreadable, which makes
// the app count as stale.
func readMenuAppMarker(cfg identity.Config) string {
	b, err := os.ReadFile(markerPathFn(cfg))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func detectLatest(ctx context.Context) (*latestRelease, bool, error) {
	updater, err := release.NewUpdater()
	if err != nil {
		return nil, false, fmt.Errorf("creating updater: %w", err)
	}
	rel, found, err := updater.DetectLatest(ctx, selfupdate.ParseSlug("mdubb86/devm"))
	if err != nil || !found {
		return nil, found, err
	}
	return &latestRelease{Version: rel.Version(), AssetURL: rel.AssetURL, raw: rel}, true, nil
}

func selfUpdate(ctx context.Context, rel *latestRelease, execPath string) error {
	updater, err := release.NewUpdater()
	if err != nil {
		return fmt.Errorf("creating updater: %w", err)
	}
	return updater.UpdateTo(ctx, rel.raw, execPath)
}

// syncRecipes has the daemon sync its recipes cache, once it answers,
// through the upgraded binary's `recipes sync`. Not in-process: this
// process may be the old binary, out of sync with the daemon just
// installed.
func syncRecipes(ctx context.Context, cfg identity.Config, execPath string) error {
	if err := waitDaemonServing(ctx, cfg, client.New(cfg), restartServeTimeout, 100*time.Millisecond); err != nil {
		return err
	}
	return runRecipesSyncReexec(ctx, execPath)
}

func runRecipesSyncReexec(ctx context.Context, execPath string) error {
	out, err := exec.CommandContext(ctx, execPath, "recipes", "sync").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// fetchAppFromRelease downloads the release tarball at assetURL,
// extracts just its devm.app/ subtree to a temp dir, and returns the
// path to the extracted .app plus a cleanup function to remove the
// temp dir. Called by `devm upgrade` to feed the new .app bundle into
// the re-exec'd `devm install` via DEVM_INSTALL_APP_SRC.
//
// The tarball also contains the CLI binary and image assets; those
// are ignored — go-selfupdate has already swapped the CLI, and image
// assets are already inside the CLI's own bundle. Only devm.app/**
// is extracted.
//
// Errors are surfaced to the caller: the upgrade fails so the user
// runs into the recovery path rather than getting a half-upgraded
// install with a stale menu-bar app.
func fetchAppFromRelease(ctx context.Context, assetURL string) (string, func(), error) {
	tmpDir, err := os.MkdirTemp("", "devm-upgrade-app-")
	if err != nil {
		return "", func() {}, fmt.Errorf("mkdir temp: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("build request: %w", err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		cleanup()
		return "", func() {}, fmt.Errorf("download %s: HTTP %d", assetURL, resp.StatusCode)
	}

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		cleanup()
		return "", func() {}, fmt.Errorf("gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	extracted := false
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			cleanup()
			return "", func() {}, fmt.Errorf("tar next: %w", err)
		}
		if !strings.HasPrefix(hdr.Name, "devm.app/") {
			continue
		}
		outPath := filepath.Join(tmpDir, hdr.Name)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(outPath, os.FileMode(hdr.Mode)&0o777|0o700); err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("mkdir %s: %w", outPath, err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("mkdir parent %s: %w", outPath, err)
			}
			f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o777)
			if err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("open %s: %w", outPath, err)
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				cleanup()
				return "", func() {}, fmt.Errorf("write %s: %w", outPath, err)
			}
			if err := f.Close(); err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("close %s: %w", outPath, err)
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("mkdir parent %s: %w", outPath, err)
			}
			if err := os.Symlink(hdr.Linkname, outPath); err != nil {
				cleanup()
				return "", func() {}, fmt.Errorf("symlink %s: %w", outPath, err)
			}
		}
		extracted = true
	}
	if !extracted {
		cleanup()
		return "", func() {}, fmt.Errorf("release tarball at %s contained no devm.app/ entries", assetURL)
	}
	return filepath.Join(tmpDir, "devm.app"), cleanup, nil
}
