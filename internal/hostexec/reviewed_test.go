package hostexec

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reviewedSite is one function that starts processes: how many process
// starts it holds, and why none of them runs a git binary with a
// guest-writable tree (a repo's or volume's Mac mirror, under devm's
// data directory) as its working directory.
type reviewedSite struct {
	starts int
	why    string
}

// The git sites run in the Mac project folder, which the folder check
// refuses inside devm's data directory, or in the guest; the rest run a
// fixed binary that is not git (tart, mutagen, launchctl, ...), or a
// binary named by devm's own code, never by a path or config the guest
// writes.
var reviewed = map[string]reviewedSite{
	// git
	"cmd/devm/propose.go:gitBranchMac":                        {1, "git in the Mac project folder (macCwd), never inside devm's data directory"},
	"internal/provision/provision.go:Provisioner.gitIdentity": {2, "git config reads in the Mac project folder (MacCwd)"},
	"internal/repohelpers/repohelpers.go:DeriveRepoURL":       {1, "git remote get-url in the Mac project folder (macCwd)"},
	"cmd/gdevm/propose.go:gitBranch":                          {1, "devm runs in the guest; its git acts on the guest's own repo"},
	"internal/gittest/gittest.go:Command":                     {2, "test helper; imported only by tests"},

	// tart: the VM CLI; `tart exec` runs its argv in the guest.
	"cmd/tart-mutagen-ssh/main.go:main":                {1, "tart exec carrying mutagen's agent into the guest"},
	"internal/image/builder.go:baseImageExistsCtx":     {1, "tart list"},
	"internal/image/builder.go:init":                   {1, "the tart run handle's *exec.Cmd field"},
	"internal/image/builder.go:runTart":                {1, "tart with devm's own argv"},
	"internal/image/builder.go:startTartRun":           {1, "tart run of the base image"},
	"internal/image/builder.go:tartExecCleanup":        {1, "tart exec in the image builder VM"},
	"internal/image/builder.go:tartExecIdentity":       {1, "tart exec in the image builder VM"},
	"internal/image/builder.go:tartExecStdin":          {1, "tart exec in the image builder VM"},
	"internal/image/builder.go:waitForIP":              {1, "tart ip"},
	"internal/image/builder.go:waitForReachable":       {1, "tart exec true"},
	"internal/sandbox/tart/guestexec.go:guestExec.Run": {1, "tart exec in the guest"},
	"internal/sandbox/tart/tart.go:Tart.ExecBinary":    {1, "tart exec in the guest"},
	"internal/sandbox/tart/tart.go:Tart.execBuffered":  {1, "tart exec in the guest"},
	"internal/sandbox/tart/tart.go:Tart.Run":           {2, "tart run of the project VM"},
	"internal/sandbox/tart/tart.go:Tart.run":           {1, "tart with devm's own argv"},

	// mutagen, iron-proxy and the daemon's supervised children
	"internal/mutagen/cli.go:OSExec":                               {1, "the binary its caller names; every caller is listed under the wrapper sites below"},
	"internal/host/mutagen_monitor.go:subscribeMutagenMonitor":     {2, "mutagen sync monitor, run with the env of a NewMutagenCLI built with the binary mutagen.Ensure extracted"},
	"internal/host/ironproxy.go:SpawnIronProxy":                    {1, "the setsid shim running iron-proxy"},
	"internal/host/ironproxy.go:init":                              {1, "the spawn seam's *exec.Cmd parameter type"},
	"internal/host/mutagen.go:mutagenShimStart":                    {1, "the setsid shim running mutagen daemon run, with no working directory set"},
	"internal/host/mutagen.go:startDetached":                       {1, "starts the caller-built *exec.Cmd (the setsid shim running mutagen daemon run)"},
	"internal/supervisor/supervisor.go:Supervisor.Spawn":           {1, "the caller-built *exec.Cmd (tart run) it passes to spawn"},
	"internal/supervisor/supervisor.go:Supervisor.SpawnBehindShim": {2, "the caller-built *exec.Cmd (the setsid shim running iron-proxy), and the copy of it with the shim's log-store flags it passes to spawn"},
	"internal/supervisor/supervisor.go:Supervisor.spawn":           {2, "hands a caller-built *exec.Cmd (tart run, iron-proxy) to pexec as a pexec.ProcessConfig"},
	"internal/supervisor/supervisor.go:shimChildren":               {1, "pgrep, listing the setsid shim's children"},
	"internal/supervisor/supervisor.go:Supervisor.startRun":        {1, "starts a managed process from the pexec.ProcessConfig Spawn built"},
	"internal/supervisor/supervisor.go:init":                       {1, "managedRun's pexec.ProcessConfig field: the config Spawn built"},
	"cmd/devm-setsid-shim/main.go:main":                            {1, "runs the argv it was given: iron-proxy, or mutagen daemon run"},

	// macOS tools
	"cmd/devm-helper/main.go:provisionAliases":                            {1, "/sbin/ifconfig lo0 alias"},
	"internal/installer/service.go:aliasesNeedInstall":                    {1, "ifconfig lo0"},
	"internal/installer/service.go:groupExists":                           {1, "dscl"},
	"internal/installer/service.go:launchdBootout":                        {1, "launchctl"},
	"internal/installer/service.go:runKardianosUnderSudo":                 {1, "sudo of devm's own executable"},
	"internal/installer/service.go:runLaunchctl":                          {1, "launchctl"},
	"internal/installer/service.go:runPrivilegedInstall":                  {1, "sudo bash of the install script devm builds"},
	"internal/installer/service.go:runPrivilegedUninstall":                {2, "sudo bash of the uninstall script devm builds; tart delete of the base image"},
	"cmd/devm/cp.go:init":                                                 {1, "cpSSH's *exec.Cmd: the ssh command runCp builds"},
	"cmd/devm/cp.go:runCp":                                                {2, "runs ssh on the Mac to the attached project; never git in a guest-writable tree"},
	"cmd/devm/ssh_attach.go:captureHostTerminfo":                          {1, "infocmp"},
	"cmd/devm/ssh_attach.go:init":                                         {1, "runs ssh on the Mac; never git in a guest-writable tree"},
	"internal/installer/upgrade.go:runInstallReexec":                      {1, "devm's own executable, install"},
	"internal/installer/upgrade.go:runRecipesSyncReexec":                  {1, "devm's own executable, recipes sync"},
	"internal/orchestrator/daemon_probe.go:daemonBinaryPathFromLaunchctl": {1, "launchctl print"},
	"internal/orchestrator/daemon_probe.go:readFingerprintFromBinary":     {1, "the installed devm binary, version"},
	"internal/release/install_source.go:DefaultBrewLister":                {1, "brew list"},
	"internal/schema/sshtargets.go:init":                                  {1, "ssh -G / ssh-keygen -F with a validated alias"},
	"internal/maccheck/cert_trust.go:CheckCATrusted":                      {1, "security find-certificate"},
	"internal/host/ironproxy_discover.go:DiscoverIronProxies":             {1, "ps"},
	"internal/operator/pop.go:init":                                       {1, "open of an https URL devm builds"},
	"internal/host/softnet_reap.go:ReapOrphanSoftnets":                    {1, "ps"},
	"internal/host/softnet_reap.go:softnetControlSockOf":                  {1, "lsof"},
	"internal/host/softnet_reap.go:unixSocketHolders":                     {1, "lsof"},

	// calls through devm's wrappers that take the binary to run
	"internal/mutagen/cli.go:CLI.execFn":                                {1, "mutagen.OSExec as a CLI's default exec: runs the CLI's Binary (mutagen) and lsof"},
	"internal/host/mutagen.go:init":                                     {3, "mutagen.OSExec: lsof on the daemon lock (mutagenLockExec), and the stop seam's CLI, built by NewMutagenCLI with the binary mutagen.Ensure extracted"},
	"internal/host/reconcile.go:realApplyLiver.ApplyLive":               {2, "NewMutagenCLI with the binary mutagen.Ensure extracted, and mutagen.OSExec as its exec"},
	"internal/host/watchdog_ground_truth.go:RealGroundTruth.mutagenCLI": {1, "NewMutagenCLI with the binary mutagen.Ensure extracted (mutagen sync list, pause, terminate)"},
	"internal/host/project_ops.go:ProjectOps.volumeSync":                {1, "NewMutagenCLI with the binary mutagen.Ensure extracted"},
	"internal/host/project_ops.go:ProjectOps.repoClone":                 {1, "NewMutagenCLI with the binary mutagen.Ensure extracted"},
	"internal/host/project_ops.go:ProjectOps.terminateSessions":         {1, "NewMutagenCLI with the binary mutagen.Ensure extracted"},
	"internal/host/sshjump_bundle.go:applySSHJumpBind":                  {2, "schema.DefaultExec handed to ResolveSSHTargets and CheckKnownHosts, which run ssh -G and ssh-keygen -F"},
	"internal/host/sshjump_bundle.go:computeSSHBundleFields":            {2, "schema.DefaultExec: ssh -G via ResolveSSHTargets, and ssh-keygen -F on the user's known_hosts"},

	// devm's types that hold the binary they run, and NewMutagenCLI
	"internal/host/mutagen.go:NewMutagenCLI": {1, "the mutagen.CLI literal; every caller passes the binary mutagen.Ensure extracted"},
	"internal/host/mutagen.go:SpawnMutagen":  {1, "NewMutagenCLI with the binary mutagen.Ensure extracted"},
	"internal/sandbox/tart/tart.go:New":      {1, "the Tart literal with the fixed name tart"},
	"internal/host/flush.go:init":            {2, "flushCLIFn: mutagen.OSExec on the CLI NewMutagenCLI builds with the binary mutagen.Ensure extracted"},
	// The scan matches a binary field by name in every file: these
	// assign a Path field of another type.
	"internal/host/reconcile.go:mergeLiveApplied":             {1, "schema.Config.Path, the guest PATH entries; not a binary"},
	"internal/host/snapshot_handler.go:captureConfig":         {1, "the snapshot capture config's guest path; not a binary"},
	"internal/host/snapshot_handler.go:snapshotCalls.restore": {1, "the snapshot restore config's guest path; not a binary"},
	"internal/host/pop.go:popTargetURL":                       {3, "the URL path of the page pop opens; not a binary"},
	"internal/config/merge.go:Merge":                          {1, "schema.Config.Path, the guest PATH entries; not a binary"},
	"internal/schema/env.go:ResolveEnv":                       {1, "schema.Config.Path, the guest PATH entries; not a binary"},
	"internal/schema/repo.go:Volume.UnmarshalYAML":            {2, "a volume's guest mount path; not a binary"},
	"cmd/devm-testproxy/main.go:newProxy":                     {1, "a proxied request's URL path; not a binary"},

	// the user's approved code on the Mac
	"cmd/devm/run.go:runBash": {1, "bash sourcing the approved devm.sh and devm.me.sh from a private temp dir, with the Mac project folder as its working directory"},

	// guest-side binaries
	"cmd/devm-docker-shim/main.go:execDocker":               {1, "in the guest: execs the real docker"},
	"cmd/devm-docker-shim/main.go:realVerifyBuilderHealthy": {1, "in the guest: docker buildx inspect"},
	"cmd/devm-runc-shim/main.go:execRunc":                   {1, "in the guest: execs the real runc"},
	"cmd/gdevm/serve_run.go:handleRun":                      {2, "in the guest: /bin/bash for devm run, set as the command and as its Path field"},
	"cmd/gdevm/serve_run.go:init":                           {1, "in the guest: the run's *exec.Cmd field"},
}

// Every place devm's code starts a process is reviewed: a new one, or
// another start in a reviewed function, fails until it is listed with
// why it cannot run git in a guest-writable tree.
func TestEveryProcessStartIsReviewed(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	require.NoError(t, err)
	got, err := processStarts(root, "cmd", "internal")
	require.NoError(t, err)
	for site, n := range got {
		want, ok := reviewed[site]
		if !ok {
			t.Errorf("%s starts a process (%d) and is not reviewed: add it to reviewed, saying why it cannot run git with a guest-writable working directory", site, n)
			continue
		}
		assert.Equal(t, want.starts, n, "%s: process starts changed; review the new one", site)
	}
	for site, r := range reviewed {
		assert.NotEmpty(t, r.why, site)
		assert.NotZero(t, got[site], "%s is reviewed but starts no process; drop it", site)
	}
}

// The scanner sees each way a process start can be written, so none of
// them gets past TestEveryProcessStartIsReviewed.
func TestProcessStartsSeesEveryShape(t *testing.T) {
	for name, tc := range map[string]struct {
		// src is x.go's body, then, after a "-- y.go --" line, a second
		// file of the package.
		src  string
		want map[string]int
	}{
		"literal git": {`import "os/exec"
func probe(m string) { exec.Command("git", "-C", m, "status").Run() }`, map[string]int{"p/x.go:probe": 1}},
		"git from a constant": {`import "os/exec"
const gitBin = "git"
func probe(m string) { exec.Command(gitBin, "-C", m, "status").Run() }`, map[string]int{"p/x.go:probe": 1}},
		"absolute path": {`import "os/exec"
func probe(m string) { c := exec.Command("/usr/bin/git", "status"); c.Dir = m; c.Run() }`, map[string]int{"p/x.go:probe": 1}},
		"sh -c": {`import "os/exec"
func probe(m string) { exec.Command("sh", "-c", "cd "+m+" && git status").Run() }`, map[string]int{"p/x.go:probe": 1}},
		"xcrun": {`import "os/exec"
func probe(m string) { exec.Command("xcrun", "git", "-C", m, "status").Run() }`, map[string]int{"p/x.go:probe": 1}},
		"a second start in one function": {`import "os/exec"
func probe(m string) { exec.Command("git", "-C", "x").Run(); cwd := m; exec.Command("git", "-C", cwd).Run() }`, map[string]int{"p/x.go:probe": 2}},
		"an aliased import": {`import osexec "os/exec"
func probe(m string) { osexec.CommandContext(nil, "git").Run() }`, map[string]int{"p/x.go:probe": 1}},
		"a function value": {`import "os/exec"
var run = exec.Command`, map[string]int{"p/x.go:init": 1}},
		"a Cmd literal": {`import "os/exec"
func probe(m string) { c := &exec.Cmd{Path: "/usr/bin/git", Dir: m}; c.Run() }`, map[string]int{"p/x.go:probe": 1}},
		"syscall.Exec": {`import "syscall"
func probe() { syscall.Exec("/usr/bin/git", nil, nil) }`, map[string]int{"p/x.go:probe": 1}},
		"os.StartProcess": {`import "os"
func probe() { os.StartProcess("/usr/bin/git", nil, nil) }`, map[string]int{"p/x.go:probe": 1}},
		"a method": {`import "os/exec"
type T struct{}
func (*T) probe() { exec.Command("git").Run() }`, map[string]int{"p/x.go:T.probe": 1}},
		"a reviewed wrapper that takes the binary": {`import (
	"context"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/schema"
)
func probe(m string) {
	schema.DefaultExec("git", "-C", m)
	mutagen.OSExec(context.Background(), "git", []string{"-C", m}, nil)
}
var exec = mutagen.OSExec`, map[string]int{"p/x.go:probe": 2, "p/x.go:init": 1}},
		"a type that holds the binary it runs": {`import (
	"github.com/mdubb86/devm/internal/host"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)
func literals(m string) {
	_ = &mutagen.CLI{Binary: "/usr/bin/git"}
	_ = tart.Tart{Path: "/usr/bin/git"}
	_ = host.NewMutagenCLI(cfg, "/usr/bin/git", nil)
}
func fields(c *mutagen.CLI, tr *tart.Tart) {
	c.Binary = "/usr/bin/git"
	tr.Path = "/usr/bin/git"
}
func uses(c *mutagen.CLI, tr *tart.Tart) { _ = c; _ = tr }`, map[string]int{"p/x.go:literals": 3, "p/x.go:fields": 2}},
		"an element literal that leaves the type out, and a conversion": {`import (
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)
type lookalike struct{ Path string }
func elided() {
	_ = []mutagen.CLI{{Binary: "/usr/bin/git"}}
	_ = map[string]*tart.Tart{"x": {Path: "/usr/bin/git"}}
	_ = [][]tart.Tart{{{Path: "/usr/bin/git"}}}
}
func conversion() { _ = tart.Tart(lookalike{}) }`, map[string]int{"p/x.go:elided": 3, "p/x.go:conversion": 1}},
		"a field assigned in a file that imports neither package": {`
func assign() { t := getTart(); t.Path = "/usr/bin/git" }`, map[string]int{"p/x.go:assign": 1}},
		"a named slice or map type, an alias, and a map key": {`import (
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/sandbox/tart"
)
type clis []mutagen.CLI
type byName map[string]*tart.Tart
type T = tart.Tart
type nested []clis
func named() {
	_ = clis{{Binary: "/usr/bin/git"}}
	_ = byName{"x": {Path: "/usr/bin/git"}}
	_ = nested{{{Binary: "/usr/bin/git"}}}
}
func alias() { _ = T{Path: "/usr/bin/git"}; _ = &T{}; _ = T(lookalike{}) }
func mapkey() { _ = map[tart.Tart]int{{Path: "/usr/bin/git"}: 1} }
type lookalike struct{ Path string }
type defined tart.Tart
func notAHolder() { _ = defined{Path: "/usr/bin/git"} }
-- y.go --
func otherFile() { _ = T{Path: "/bin/sh"}; _ = clis{{}} }`, map[string]int{"p/x.go:named": 3, "p/x.go:alias": 3, "p/x.go:mapkey": 1, "p/y.go:otherFile": 2}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "p"), 0o755))
			x, y, two := strings.Cut(tc.src, "\n-- y.go --\n")
			require.NoError(t, os.WriteFile(filepath.Join(root, "p", "x.go"), []byte("package p\n"+x+"\n"), 0o644))
			if two {
				require.NoError(t, os.WriteFile(filepath.Join(root, "p", "y.go"), []byte("package p\n"+y+"\n"), 0o644))
			}
			got, err := processStarts(root, "p")
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// Test files are not scanned: a process a test starts is not devm's.
func TestProcessStartsSkipsTests(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "p"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "p", "x_test.go"), []byte("package p\nimport \"os/exec\"\nfunc probe() { exec.Command(\"git\").Run() }\n"), 0o644))
	got, err := processStarts(root, "p")
	require.NoError(t, err)
	assert.Empty(t, got)
}
