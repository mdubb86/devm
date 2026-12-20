package identity

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadProd(t *testing.T) {
	origProfile := Profile
	defer func() { Profile = origProfile }()

	Profile = "prod"
	c := Load()
	if c.Name != "devm" {
		t.Errorf("prod Name = %q, want devm", c.Name)
	}
	if c.TLD != "test" {
		t.Errorf("prod TLD = %q, want test", c.TLD)
	}
	if c.DNSBindAddr != "127.0.0.1:51153" {
		t.Errorf("prod DNSBindAddr = %q", c.DNSBindAddr)
	}
	if c.PoolStart != 1 || c.PoolEnd != 20 {
		t.Errorf("prod pool = %d..%d", c.PoolStart, c.PoolEnd)
	}
}

func TestLoadE2E(t *testing.T) {
	origProfile := Profile
	defer func() { Profile = origProfile }()

	Profile = "e2e"
	c := Load()
	if c.Name != "devm-e2e" {
		t.Errorf("e2e Name = %q, want devm-e2e", c.Name)
	}
	if c.TLD != "e2e.test" {
		t.Errorf("e2e TLD = %q, want e2e.test", c.TLD)
	}
	if c.DNSBindAddr != "127.0.0.1:51154" {
		t.Errorf("e2e DNSBindAddr = %q", c.DNSBindAddr)
	}
	if c.PoolStart != 21 || c.PoolEnd != 40 {
		t.Errorf("e2e pool = %d..%d", c.PoolStart, c.PoolEnd)
	}
}

func TestLoadUnknownProfilePanics(t *testing.T) {
	origProfile := Profile
	defer func() { Profile = origProfile }()

	Profile = "bogus"
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected panic on unknown profile")
		}
	}()
	_ = Load()
}

func TestDerivations(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
		want map[string]string
	}{
		{"prod", Prod, map[string]string{
			"HelperSocketPath":    "/var/run/devm-helper.sock",
			"GroupName":           "_devm",
			"BrowserCACommonName": "devm Browser CA",
			"GuestCACommonName":   "devm Guest CA",
			"BaseImageName":       "devm-base",
			"LaunchdLabelDaemon":  "com.devm.service",
			"LaunchdLabelHelper":  "com.devm.helper",
			"LaunchdPlistDaemon":  "/Library/LaunchDaemons/com.devm.service.plist",
			"LaunchdPlistHelper":  "/Library/LaunchDaemons/com.devm.helper.plist",
			"LaunchdTargetDaemon": "system/com.devm.service",
			"LaunchdTargetHelper": "system/com.devm.helper",
		}},
		{"e2e", E2E, map[string]string{
			"HelperSocketPath":    "/var/run/devm-e2e-helper.sock",
			"GroupName":           "_devm-e2e",
			"BrowserCACommonName": "devm-e2e Browser CA",
			"GuestCACommonName":   "devm-e2e Guest CA",
			"BaseImageName":       "devm-e2e-base",
			"LaunchdLabelDaemon":  "com.devm.e2e.service",
			"LaunchdLabelHelper":  "com.devm.e2e.helper",
			"LaunchdPlistDaemon":  "/Library/LaunchDaemons/com.devm.e2e.service.plist",
			"LaunchdPlistHelper":  "/Library/LaunchDaemons/com.devm.e2e.helper.plist",
			"LaunchdTargetDaemon": "system/com.devm.e2e.service",
			"LaunchdTargetHelper": "system/com.devm.e2e.helper",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := tt.cfg
			got := map[string]string{
				"HelperSocketPath":    c.HelperSocketPath,
				"GroupName":           c.GroupName(),
				"BrowserCACommonName": c.BrowserCACommonName(),
				"GuestCACommonName":   c.GuestCACommonName(),
				"BaseImageName":       c.BaseImageName(),
				"LaunchdLabelDaemon":  c.LaunchdLabelDaemon(),
				"LaunchdLabelHelper":  c.LaunchdLabelHelper(),
				"LaunchdPlistDaemon":  c.LaunchdPlistDaemon(),
				"LaunchdPlistHelper":  c.LaunchdPlistHelper(),
				"LaunchdTargetDaemon": c.LaunchdTargetDaemon(),
				"LaunchdTargetHelper": c.LaunchdTargetHelper(),
			}
			for k, want := range tt.want {
				if got[k] != want {
					t.Errorf("%s: %s = %q, want %q", tt.name, k, got[k], want)
				}
			}
		})
	}
}

// TestDeleteBaseImageOnUninstall pins the prod/e2e split for spec
// §8.3: e2e's uninstall deletes its base image (its base-lifecycle
// tests want a clean slate); prod's does not (a user's base image is
// expensive to rebuild and shouldn't vanish on uninstall).
func TestDeleteBaseImageOnUninstall(t *testing.T) {
	if Prod.DeleteBaseImageOnUninstall {
		t.Errorf("prod DeleteBaseImageOnUninstall = true, want false")
	}
	if !E2E.DeleteBaseImageOnUninstall {
		t.Errorf("e2e DeleteBaseImageOnUninstall = false, want true")
	}
}

// TestGroupGID_Distinct pins that Prod and E2E use different GIDs.
// dscl -create won't let two Groups share a PrimaryGroupID — the
// second install collides with eDSRecordAlreadyExists on the GID
// attribute (leaving a partial group record). Both values are in the
// system-reserved 1..999 range; the exact values here (802, 803) are
// arbitrary but must be distinct.
func TestGroupGID_Distinct(t *testing.T) {
	if Prod.GroupGID == E2E.GroupGID {
		t.Errorf("Prod and E2E must not share GroupGID (both = %d) — dscl -create will collide", Prod.GroupGID)
	}
	if Prod.GroupGID == 0 || E2E.GroupGID == 0 {
		t.Errorf("GroupGID must be non-zero: Prod=%d, E2E=%d", Prod.GroupGID, E2E.GroupGID)
	}
}

func TestIsE2E(t *testing.T) {
	if Prod.IsE2E() {
		t.Errorf("Prod.IsE2E() = true, want false")
	}
	if !E2E.IsE2E() {
		t.Errorf("E2E.IsE2E() = false, want true")
	}
}

func TestRuntimeDir(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := Prod.RuntimeDir(); got != filepath.Join(home, "Library", "Application Support", "devm") {
		t.Errorf("prod RuntimeDir = %q", got)
	}
	if got := E2E.RuntimeDir(); got != filepath.Join(home, "Library", "Application Support", "devm-e2e") {
		t.Errorf("e2e RuntimeDir = %q", got)
	}
}

func TestEnsureRuntimeDir_CreatesWithMode0700(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if err := Prod.EnsureRuntimeDir(); err != nil {
		t.Fatalf("EnsureRuntimeDir: %v", err)
	}
	info, err := os.Stat(Prod.RuntimeDir())
	if err != nil {
		t.Fatalf("stat the runtime dir: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("runtime dir mode = %v, want a directory with 0700", info.Mode())
	}
	if err := Prod.EnsureRuntimeDir(); err != nil {
		t.Errorf("second EnsureRuntimeDir: %v", err)
	}
}

func TestLogDir(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := Prod.LogDir(); got != filepath.Join(home, "Library", "Logs", "devm") {
		t.Errorf("prod LogDir = %q", got)
	}
	if got := E2E.LogDir(); got != filepath.Join(home, "Library", "Logs", "devm-e2e") {
		t.Errorf("e2e LogDir = %q", got)
	}
}

func TestLogStoreRoot(t *testing.T) {
	prod, e2e := Prod.LogStoreRoot(), E2E.LogStoreRoot()
	if want := filepath.Join("Library", "Logs", "devm", "store"); !strings.HasSuffix(prod, string(filepath.Separator)+want) {
		t.Errorf("prod LogStoreRoot = %q, want suffix %q", prod, want)
	}
	if want := filepath.Join("Library", "Logs", "devm-e2e", "store"); !strings.HasSuffix(e2e, string(filepath.Separator)+want) {
		t.Errorf("e2e LogStoreRoot = %q, want suffix %q", e2e, want)
	}
	if got, want := Prod.LogStoreDir(), filepath.Join(prod, "daemon"); got != want {
		t.Errorf("LogStoreDir = %q, not the daemon store under LogStoreRoot %q", got, want)
	}
}

// Everything root writes for the helper is under root-owned
// /Library/Logs, never in the user's home.
func TestHelperLogPaths(t *testing.T) {
	for _, tc := range []struct {
		cfg                                 Config
		root, store, launchdOut, launchdErr string
	}{
		{Prod, "/Library/Logs/devm", "/Library/Logs/devm/helper",
			"/Library/Logs/devm/com.devm.helper.out.log", "/Library/Logs/devm/com.devm.helper.err.log"},
		{E2E, "/Library/Logs/devm-e2e", "/Library/Logs/devm-e2e/helper",
			"/Library/Logs/devm-e2e/com.devm.e2e.helper.out.log", "/Library/Logs/devm-e2e/com.devm.e2e.helper.err.log"},
	} {
		if got := tc.cfg.HelperLogRoot(); got != tc.root {
			t.Errorf("%s HelperLogRoot = %q, want %q", tc.cfg.Name, got, tc.root)
		}
		if got := tc.cfg.HelperLogStoreDir(); got != tc.store {
			t.Errorf("%s HelperLogStoreDir = %q, want %q", tc.cfg.Name, got, tc.store)
		}
		out, errLog := tc.cfg.HelperLaunchdLogs()
		if out != tc.launchdOut || errLog != tc.launchdErr {
			t.Errorf("%s HelperLaunchdLogs = %q, %q, want %q, %q", tc.cfg.Name, out, errLog, tc.launchdOut, tc.launchdErr)
		}
	}
}

func TestLogStoreDir(t *testing.T) {
	prod, e2e := Prod.LogStoreDir(), E2E.LogStoreDir()
	if want := filepath.Join("Library", "Logs", "devm", "store", "daemon"); !strings.HasSuffix(prod, string(filepath.Separator)+want) {
		t.Errorf("prod LogStoreDir = %q, want suffix %q", prod, want)
	}
	if want := filepath.Join("Library", "Logs", "devm-e2e", "store", "daemon"); !strings.HasSuffix(e2e, string(filepath.Separator)+want) {
		t.Errorf("e2e LogStoreDir = %q, want suffix %q", e2e, want)
	}
	if prod == e2e {
		t.Errorf("prod and e2e share a log store: %q", prod)
	}
}

func TestRecipesCacheDir(t *testing.T) {
	home, _ := os.UserHomeDir()
	if got := Prod.RecipesCacheDir(); got != filepath.Join(home, "Library", "Application Support", "devm", "recipes") {
		t.Errorf("prod RecipesCacheDir = %q", got)
	}
	if got := E2E.RecipesCacheDir(); got != filepath.Join(home, "Library", "Application Support", "devm-e2e", "recipes") {
		t.Errorf("e2e RecipesCacheDir = %q", got)
	}
}

func TestSocketPath(t *testing.T) {
	if !strings.HasSuffix(Prod.SocketPath(), "/devm/devm.sock") {
		t.Errorf("prod SocketPath suffix wrong: %q", Prod.SocketPath())
	}
	if !strings.HasSuffix(E2E.SocketPath(), "/devm-e2e/devm.sock") {
		t.Errorf("e2e SocketPath suffix wrong: %q", E2E.SocketPath())
	}
}

func TestCanonicalResolverContents(t *testing.T) {
	if got := Prod.CanonicalResolverContents(); got != "nameserver 127.0.0.1\nport 51153\n" {
		t.Errorf("prod resolver:\n%q", got)
	}
	if got := E2E.CanonicalResolverContents(); got != "nameserver 127.0.0.1\nport 51154\n" {
		t.Errorf("e2e resolver:\n%q", got)
	}
}

func TestPoolIPs(t *testing.T) {
	for _, tc := range []struct {
		cfg         Config
		first, last string
	}{
		{Prod, "127.42.0.1", "127.42.0.20"},
		{E2E, "127.42.0.21", "127.42.0.40"},
	} {
		ips := tc.cfg.PoolIPs()
		if len(ips) != tc.cfg.PoolEnd-tc.cfg.PoolStart+1 || ips[0] != tc.first || ips[len(ips)-1] != tc.last {
			t.Fatalf("%s PoolIPs() = %v, want %s..%s", tc.cfg.Name, ips, tc.first, tc.last)
		}
	}
}

// Without a home directory there is nowhere for state: the paths built
// from it panic rather than come out relative to the working directory.
func TestRuntimeDirAndLogDir_PanicWithoutAHome(t *testing.T) {
	t.Setenv("HOME", "")
	for name, path := range map[string]func() string{"RuntimeDir": Prod.RuntimeDir, "LogDir": E2E.LogDir} {
		func() {
			defer func() {
				if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "no home directory") {
					t.Errorf("%s: want a no-home panic, got %v", name, r)
				}
			}()
			got := path()
			t.Errorf("%s returned %q", name, got)
		}()
	}
}
