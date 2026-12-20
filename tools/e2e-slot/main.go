// Command e2e-slot prints, as KEY=value lines, the e2e identity's values
// the e2e harness checks and cleans: where it keeps its files and how
// they are named, and its system-wide names. It is the harness's one
// source for them (e2e/helpers/slot.py, scripts/e2e-slot.sh); each comes
// from the function the product itself uses:
//
//	RUNTIME_DIR                  identity.E2E.RuntimeDir()
//	LOG_DIR                      identity.E2E.LogDir()
//	SECRETS_DIR                  identity.E2E.SecretsDir()
//	RECIPES_CACHE_DIR            identity.E2E.RecipesCacheDir()
//	DAEMON_SOCKET                identity.E2E.SocketPath()
//	FOLDER_RECORDS_DIR           host.FolderRecordsDir
//	ADDRESS_BOOK                 operator.AddressBookPath
//	JUMP_KEY_PRIV, JUMP_KEY_PUB  host.ProjectJumpKeyPaths for project "{project}"
//	SSH_CONFIG                   sshconfig.Path
//	SSH_CONFIG_INCLUDE           sshconfig.IncludeLine
//	DAEMON_OUT_LOG, DAEMON_ERR_LOG  identity.E2E.DaemonLaunchdLogs(home)
//	APPLY_IRON_PROXY_DELAY_HOOK  host.ApplyIronProxyDelayHook
//	SOFTNET_SOCK_DIR             host.SoftnetSockDir
//	LAUNCHD_LABEL_DAEMON, LAUNCHD_LABEL_HELPER    identity.E2E.LaunchdLabel{Daemon,Helper}()
//	LAUNCHD_PLIST_DAEMON, LAUNCHD_PLIST_HELPER    identity.E2E.LaunchdPlist{Daemon,Helper}()
//	LAUNCHD_TARGET_DAEMON, LAUNCHD_TARGET_HELPER  identity.E2E.LaunchdTarget{Daemon,Helper}()
//	RESOLVER_FILE                identity.E2E.ResolverFilePath
//	RESOLVER_CONTENTS            identity.E2E.CanonicalResolverContents(), Go-quoted
//	HELPER_SOCKET                identity.E2E.HelperSocketPath
//	HELPER_LOG_ROOT              identity.E2E.HelperLogRoot()
//	DNS_BIND_ADDR                identity.E2E.DNSBindAddr
//	TLD                          identity.E2E.TLD
//	POOL_IPS                     identity.E2E.PoolIPs(), space-separated
//	GROUP                        identity.E2E.GroupName()
//	BROWSER_CA_NAME              identity.E2E.BrowserCACommonName()
//	SYSTEM_KEYCHAIN              maccheck.SystemKeychain
//	BASE_IMAGE                   identity.E2E.BaseImageName()
//	PROXY_LOG_STORE              host.IronProxyLogStore for project "{project}"
//	WATCHDOG_INTERVAL_SECONDS    daemon.StateWatchdogInterval
//	VM_SHUTDOWN_GRACE_SECONDS    host.ShutdownGraceTimeout
//	VM_SHUTDOWN_FAILED_PROBES    host.RequiredConsecutiveFailures
//
// The per-user paths hang off the home dir, so a run with HOME set
// elsewhere prints that sandbox's paths.
package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mdubb86/devm/internal/daemon"
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/maccheck"
	"github.com/mdubb86/devm/internal/operator"
	"github.com/mdubb86/devm/internal/operator/sshconfig"
)

func main() {
	// RuntimeDir and LogDir panic without a home dir; say so plainly
	// instead.
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "e2e-slot: %v\n", err)
		os.Exit(1)
	}
	cfg := identity.E2E
	jumpPriv, jumpPub := host.ProjectJumpKeyPaths(cfg.RuntimeDir(), "{project}")
	daemonOut, daemonErr := cfg.DaemonLaunchdLogs(home)
	for _, kv := range [][2]string{
		{"RUNTIME_DIR", cfg.RuntimeDir()},
		{"LOG_DIR", cfg.LogDir()},
		{"SECRETS_DIR", cfg.SecretsDir()},
		{"RECIPES_CACHE_DIR", cfg.RecipesCacheDir()},
		{"DAEMON_SOCKET", cfg.SocketPath()},
		{"FOLDER_RECORDS_DIR", host.FolderRecordsDir(cfg)},
		{"ADDRESS_BOOK", operator.AddressBookPath(cfg)},
		{"JUMP_KEY_PRIV", jumpPriv},
		{"JUMP_KEY_PUB", jumpPub},
		{"SSH_CONFIG", sshconfig.Path(cfg)},
		{"SSH_CONFIG_INCLUDE", sshconfig.IncludeLine(cfg)},
		{"DAEMON_OUT_LOG", daemonOut},
		{"DAEMON_ERR_LOG", daemonErr},
		{"APPLY_IRON_PROXY_DELAY_HOOK", host.ApplyIronProxyDelayHook(cfg)},
		{"SOFTNET_SOCK_DIR", host.SoftnetSockDir(cfg)},
		{"LAUNCHD_LABEL_DAEMON", cfg.LaunchdLabelDaemon()},
		{"LAUNCHD_LABEL_HELPER", cfg.LaunchdLabelHelper()},
		{"LAUNCHD_PLIST_DAEMON", cfg.LaunchdPlistDaemon()},
		{"LAUNCHD_PLIST_HELPER", cfg.LaunchdPlistHelper()},
		{"LAUNCHD_TARGET_DAEMON", cfg.LaunchdTargetDaemon()},
		{"LAUNCHD_TARGET_HELPER", cfg.LaunchdTargetHelper()},
		{"RESOLVER_FILE", cfg.ResolverFilePath},
		{"RESOLVER_CONTENTS", strconv.Quote(cfg.CanonicalResolverContents())},
		{"HELPER_SOCKET", cfg.HelperSocketPath},
		{"HELPER_LOG_ROOT", cfg.HelperLogRoot()},
		{"DNS_BIND_ADDR", cfg.DNSBindAddr},
		{"TLD", cfg.TLD},
		{"POOL_IPS", strings.Join(cfg.PoolIPs(), " ")},
		{"GROUP", cfg.GroupName()},
		{"BROWSER_CA_NAME", cfg.BrowserCACommonName()},
		{"SYSTEM_KEYCHAIN", maccheck.SystemKeychain},
		{"BASE_IMAGE", cfg.BaseImageName()},
		{"PROXY_LOG_STORE", host.IronProxyLogStore(cfg, "{project}")},
		{"WATCHDOG_INTERVAL_SECONDS", strconv.Itoa(int(daemon.StateWatchdogInterval / time.Second))},
		{"VM_SHUTDOWN_GRACE_SECONDS", strconv.Itoa(int(host.ShutdownGraceTimeout / time.Second))},
		{"VM_SHUTDOWN_FAILED_PROBES", strconv.Itoa(host.RequiredConsecutiveFailures)},
	} {
		fmt.Printf("%s=%s\n", kv[0], kv[1])
	}
}
