// Package provision composes and ships the guest provisioning scripts for a
// Tart VM, split into three execs around mutagen sync setup and the
// daemon's softnet OPEN→ENFORCED egress flip: RunBundle (render.
// RenderProvisionBundleScript, with the devm bundle tar on stdin) extracts
// /opt/devm and runs install.sh — including the CA iron-proxy needs to MITM
// a guest git clone — before mutagen sync setup runs; RunUser (render.
// RenderProvisionUserScript) runs packages/install:/docker/templates/
// startup: after mutagen sync has hydrated the workspace, still under OPEN
// egress; and RunEnforced (render.RenderProvisionEnforcedScript, which
// starts user services and activates devm.target) runs after the
// orchestrator has flipped softnet to ENFORCED — so services never come up
// under open egress. Each script's exit code is that phase's provisioning
// result.
package provision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sort"
	"strings"
	"sync"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/devmbundle"
	"github.com/mdubb86/devm/internal/docker"
	"github.com/mdubb86/devm/internal/guestbin"
	"github.com/mdubb86/devm/internal/guestexec"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/scriptfile"
)

// Provisioner ships the composed provisioning script to a Tart VM.
type Provisioner struct {
	Guest  guestexec.GuestExec
	VMName string
	Cfg    schema.Config

	// CARootPEM is the guest CA root (devmca.GuestCertPath).
	// Threaded into devmbundle.Build's BuildInput so install.sh inside the
	// guest installs it into /usr/local/share/ca-certificates/devm.crt and
	// merges it into the trusted bundle via update-ca-certificates.
	CARootPEM []byte

	// SSHAuthorizedPubkey is the ssh-ed25519 pubkey line devm writes into
	// the guest's ~devm/.ssh/authorized_keys.
	SSHAuthorizedPubkey []byte

	// SSHHostPriv/Pub are the guest's own host key material. Persistent
	// across VM recreates via ~/Library/Application Support/devm/ssh/projects/<id>/.
	SSHHostPriv []byte
	SSHHostPub  []byte

	// WorkspaceVMPath is the path inside the VM where the workspace
	// is mounted. Mirrored paths (Ship 4 decision): the same path as
	// on the Mac (e.g., /Users/michael/projects/myproj).
	WorkspaceVMPath string

	// MacCwd is the project's Mac-side working directory — used to read
	// the effective git user.name/user.email (git's own precedence:
	// repo-local > global > system) to mirror into the guest .gitconfig.
	// Empty ⇒ no identity read is attempted (see gitIdentity).
	MacCwd string

	// TLD is the daemon's identity TLD (identity.Config.TLD). Threaded
	// into devmbundle.BuildInput so RenderDevmServeUnit stamps it into
	// the guest's devm-serve.service as Environment=DEVM_TLD=<tld> — the
	// signal the guest-side preview mux reads via os.Getenv to decide
	// whether to enable the preview.<project>.<tld> file-serving route.
	TLD string

	// DaemonRuntimeDir is the daemon's runtime directory (identity.
	// Config.RuntimeDir()), threaded into devmbundle.Build's BuildInput
	// as the root of RenderTemplates' scratch namespace.
	DaemonRuntimeDir string

	// Templates are Cfg's template installers by basename
	// (render.RenderTemplatesByBasename), shipped in the bundle. The
	// start renders them once and records the same map as the
	// baseline's TemplateContents, so the baseline holds exactly what
	// the guest was given.
	Templates map[string]string

	// StepTimeoutSeconds bounds every devm.sh install()/startup() command
	// in the composed script (render.ProvisionScriptInput.StepTimeoutSeconds). The
	// start fills this from DEVM_INSTALL_STEP_TIMEOUT_S; zero means
	// "unset" and RenderProvisionUserScript falls back to its own default.
	StepTimeoutSeconds int

	// PackageAdds / PackageRemoves are the apt package drift to converge
	// on a non-first boot (render.ProvisionScriptInput.PackageAdds/
	// PackageRemoves) — pass-through from the caller, which computes them
	// against the last-applied state snapshot.
	PackageAdds    []string
	PackageRemoves []string

	// MacTimezone is the Mac's IANA zone name, resolved by the CLI
	// and passed through startVM. When non-empty, the bundle script
	// runs `timedatectl set-timezone <MacTimezone>` in the guest so
	// user-visible timestamps match the Mac. Empty leaves the guest
	// at UTC. See internal/hostinfo.ResolveMacTimezone.
	MacTimezone string

	// SSHClientConfig / SSHJumpClientPriv / SSHKnownHostsAppend /
	// SSHAgentBridgeUnit are the four blobs install.sh stages under
	// /opt/devm/ssh-client/ when the project's cfg.SSH is non-empty.
	// The daemon's start fills them once the VM is up, from its single
	// SSH producer (the host's computeSSHBundleFields), which stays the
	// one write path. All four are
	// nil when cfg.SSH is empty; the bundle writers skip each nil entry.
	SSHClientConfig     []byte
	SSHJumpClientPriv   []byte
	SSHKnownHostsAppend []byte
	SSHAgentBridgeUnit  []byte

	// firstBoot is true when /var/lib/devm/provisioned is absent — i.e.
	// this VM has not completed provisioning. Set at the top of Run.
	firstBoot bool
}

// StepFailure carries which provisioning stage the script had reached when
// it failed. Callers use this to decide whether the VM is worth keeping
// (service-phase failure → the user's service definition is broken, debug
// in-place) or should be torn down (install-phase failure → the VM is in a
// bad state and the user's fix belongs in devm.yaml).
type StepFailure struct {
	Step string
	Err  error
}

func (f *StepFailure) Error() string {
	step := f.Step
	if step == "" {
		step = "provision"
	}
	return fmt.Sprintf("provision stage %q: %v", step, f.Err)
}

func (f *StepFailure) Unwrap() error { return f.Err }

// stagesAfterInstall are the composed-script stages at or after which a
// failure is considered post-install: the VM is basically good and the
// user's service definition is what's broken, so `devm shell` should
// surface the error but leave the VM running for `tart exec` inspection.
// Any earlier stage (extract, bundle, open, apt, install:, docker,
// templates, startup:, enforce) is a cold-start-broken state where the VM
// is worth destroying and re-creating.
//
// templates deliberately does NOT keep the VM even though it runs after
// install:/docker: templates run in the composed script's OPEN (unenforced)
// egress window, before the enforce stage installs the real allowlist. A
// VM kept alive on a templates failure would be sitting there unenforced.
// services is the only kept-on-failure stage because it's the one stage
// that runs AFTER enforce.
var stagesAfterInstall = map[string]bool{
	"services": true,
}

// IsPostInstallFailure reports whether err is a StepFailure at a stage
// that leaves the VM in a debuggable state and shouldn't trigger teardown.
func IsPostInstallFailure(err error) bool {
	var sf *StepFailure
	if !errors.As(err, &sf) {
		return false
	}
	return stagesAfterInstall[sf.Step]
}

// RunBundle ships the bundle-extract prerequisites (render.
// RenderProvisionBundleScript) plus the bundle tar on stdin in ONE guest
// command, run while softnet is OPEN, before mutagen sync setup. It sets
// p.firstBoot (read by RunUser's and RunEnforced's scriptInput too) from
// the guest's first-boot marker. Every line the script writes, on either
// stream, goes to onLine (may be nil) as the guest wrote it. The
// script's exit code is the whole result: a non-zero exit returns a
// *StepFailure classified by the last stage the script reached.
func (p *Provisioner) RunBundle(ctx context.Context, onLine func(stream, line string)) error {
	marker, err := p.markerExists(ctx)
	if err != nil {
		return &StepFailure{Step: "extract", Err: err}
	}
	p.firstBoot = !marker

	body, err := p.buildBundle()
	if err != nil {
		return &StepFailure{Step: "extract", Err: err}
	}

	in, err := p.scriptInput(ctx)
	if err != nil {
		return &StepFailure{Step: "extract", Err: err}
	}
	script := render.RenderProvisionBundleScript(in)
	return p.execScript(ctx, script, bytes.NewReader(body), onLine)
}

// RunUser ships the user-declared-work half of provisioning (render.
// RenderProvisionUserScript) in ONE guest command, run while softnet is
// still OPEN, after mutagen sync has hydrated the workspace and before
// the ENFORCED flip. No bundle is sent on stdin — RunBundle already
// extracted /opt/devm. Same StepFailure classification and streaming
// behavior as RunBundle. Callers must call RunBundle first so
// p.firstBoot is set from the guest's marker.
func (p *Provisioner) RunUser(ctx context.Context, onLine func(stream, line string)) error {
	in, err := p.scriptInput(ctx)
	if err != nil {
		return &StepFailure{Step: "install", Err: err}
	}
	script := render.RenderProvisionUserScript(in)
	return p.execScript(ctx, script, nil, onLine)
}

// RunEnforced ships the ENFORCED-egress half of provisioning (render.
// RenderProvisionEnforcedScript) in ONE guest command, run immediately
// after softnet has been flipped to ENFORCED. No bundle is sent on stdin
// — /opt/devm was already extracted by RunBundle. Same StepFailure
// classification and streaming behavior as RunBundle/RunUser. Callers
// must call RunBundle first so p.firstBoot is set from the guest's
// marker.
func (p *Provisioner) RunEnforced(ctx context.Context, onLine func(stream, line string)) error {
	in, err := p.scriptInput(ctx)
	if err != nil {
		return &StepFailure{Step: "enforce", Err: err}
	}
	script := render.RenderProvisionEnforcedScript(in)
	return p.execScript(ctx, script, nil, onLine)
}

// execScript runs script in the guest, passing each output line to
// onLine and classifying a failure by the last stage marker seen. A line
// over guestexec's limit fails the script, after the rest of its output
// has been passed on.
func (p *Provisioner) execScript(ctx context.Context, script []byte, stdin io.Reader, onLine func(stream, line string)) error {
	var st stageTracker
	lines := func(stream string) io.WriteCloser {
		return guestexec.NewLineWriter(func(line string) {
			st.observe(line)
			if onLine != nil {
				onLine(stream, line)
			}
		})
	}
	stdout, stderr := lines("stdout"), lines("stderr")
	exit, err := p.Guest.Run(ctx, p.VMName, guestexec.Command{
		Argv:   []string{"bash", "-c", string(script)},
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err = errors.Join(err, stdout.Close(), stderr.Close()); err != nil {
		return &StepFailure{Step: st.current(), Err: err}
	}
	if exit != 0 {
		return &StepFailure{Step: st.current(), Err: fmt.Errorf("provisioning script exited %d", exit)}
	}
	return nil
}

// scriptInput assembles the ProvisionScriptInput from the project config.
func (p *Provisioner) scriptInput(ctx context.Context) (render.ProvisionScriptInput, error) {
	// Emit the gitconfig when either repo bindings exist OR the git
	// identity resolves — otherwise a bare workspace with an
	// identity-only config gets no /home/devm/.gitconfig at all.
	// .git-credentials still only ships when there are bindings.
	var creds, gitconfig string
	bindings := p.repoBindings(ctx)
	identity := p.gitIdentity()
	if len(bindings) > 0 || identity.UserName != "" || identity.UserEmail != "" {
		creds, gitconfig = render.RenderGitCredentials(bindings, identity)
	}
	installBody, startupBody, err := p.phaseWrapperBodies()
	if err != nil {
		return render.ProvisionScriptInput{}, err
	}
	cronTimers := make([]string, 0, len(p.Cfg.Cron))
	for fn := range p.Cfg.Cron {
		cronTimers = append(cronTimers, fn)
	}
	sort.Strings(cronTimers)
	return render.ProvisionScriptInput{
		FirstBoot:          p.firstBoot,
		Packages:           p.Cfg.Packages,
		InstallWrapperBody: installBody,
		Docker:             p.Cfg.DockerEnabled(),
		InstallTemplates:   p.hasTemplates(),
		StartupWrapperBody: startupBody,
		Services:           p.serviceUnits(),
		CronTimers:         cronTimers,
		StepTimeoutSeconds: p.StepTimeoutSeconds,
		PackageAdds:        p.PackageAdds,
		PackageRemoves:     p.PackageRemoves,
		GitCredentials:     creds,
		GitConfig:          gitconfig,
		MacTimezone:        p.MacTimezone,
	}, nil
}

// phaseWrapperBodies renders the install/startup magic-function wrapper
// bodies (scriptfile.RenderWrapper: source devm.sh + devm.me.sh, export
// WORKSPACE/cfg.Env, prepend cfg.Path, invoke the function) for whichever
// of "install"/"startup" is declared in p.Cfg.Functions. A phase whose
// function isn't declared gets an empty body — RenderProvisionUserScript
// skips that phase entirely.
func (p *Provisioner) phaseWrapperBodies() (install, startup string, err error) {
	funcSet := make(map[string]struct{}, len(p.Cfg.Functions))
	for _, f := range p.Cfg.Functions {
		funcSet[f] = struct{}{}
	}

	// $WORKSPACE mirrors schema.ResolveEnv's own resolution (internal/
	// config/load.go): the primary repo's guest path, or GuestHomeDir
	// for a repo-less project.
	workspace := p.Cfg.PrimaryGuestPath(p.MacCwd)
	if workspace == "" {
		workspace = schema.GuestHomeDir
	}
	env := map[string]string{"WORKSPACE": workspace}
	for k, v := range p.Cfg.Env {
		if v.IsSecret() {
			continue
		}
		env[k] = v.Literal
	}

	if _, ok := funcSet["install"]; ok {
		install, err = scriptfile.RenderWrapper(scriptfile.WrapperInput{
			FunctionName: "install",
			Env:          env,
			PathPrepend:  p.Cfg.Path,
		})
		if err != nil {
			return "", "", fmt.Errorf("render install wrapper: %w", err)
		}
	}
	if _, ok := funcSet["startup"]; ok {
		startup, err = scriptfile.RenderWrapper(scriptfile.WrapperInput{
			FunctionName: "startup",
			Env:          env,
			PathPrepend:  p.Cfg.Path,
		})
		if err != nil {
			return "", "", fmt.Errorf("render startup wrapper: %w", err)
		}
	}
	return install, startup, nil
}

// gitIdentity reads the Mac-side effective git user.name/user.email for
// MacCwd via git's own config precedence (repo-local .git/config >
// ~/.gitconfig > /etc/gitconfig) — whatever git would use for a commit
// in that directory. p.MacCwd empty (unset in tests, or no project cwd
// known) skips the read entirely rather than falling back to this
// process's own cwd. Either lookup failing (not a repo, no identity
// configured anywhere) yields an empty string for that field — that's a
// normal, silent "unset", not an error.
func (p *Provisioner) gitIdentity() render.GitIdentity {
	if p.MacCwd == "" {
		return render.GitIdentity{}
	}
	name, _ := exec.Command("git", "-C", p.MacCwd, "config", "user.name").Output()
	email, _ := exec.Command("git", "-C", p.MacCwd, "config", "user.email").Output()
	return render.GitIdentity{
		UserName:  strings.TrimSpace(string(name)),
		UserEmail: strings.TrimSpace(string(email)),
	}
}

// repoBindings flattens p.Cfg.Repos (sorted by key for deterministic
// output) into the slice RenderGitCredentials consumes. An entry's URL
// is used verbatim when set; a nil URL (the primary, per schema
// validation) is the git origin approved with the config
// (p.Cfg.Files.Origin), never the folder's live one. An entry with no
// secret needs no injected credential and is skipped, as is an entry
// with no approved origin (logged, not fatal — the rest of provisioning
// should still proceed).
func (p *Provisioner) repoBindings(ctx context.Context) []render.RepoBinding {
	names := make([]string, 0, len(p.Cfg.Repos))
	for name := range p.Cfg.Repos {
		names = append(names, name)
	}
	sort.Strings(names)

	var bindings []render.RepoBinding
	for _, name := range names {
		r := p.Cfg.Repos[name]
		if r.Secret == "" {
			continue
		}
		url := ""
		if r.URL != nil {
			url = *r.URL
		} else {
			approved, err := repohelpers.ApprovedRepoURL(name, p.Cfg.Files.Origin)
			if err != nil {
				daemonlog.Infof(ctx, "provision: %v", err)
				continue
			}
			url = approved
		}
		bindings = append(bindings, render.RepoBinding{URL: url, Secret: r.Secret})
	}
	return bindings
}

// buildBundle builds the devm-owned artifact bundle tar (env file,
// with-devm-env wrapper, install-templates.sh dispatcher, per-template
// installers, systemd units, ssh material, CA, docker shims when declared,
// install.sh). The guest's install.sh extracts it to /opt/devm.
func (p *Provisioner) buildBundle() ([]byte, error) {
	commandsManifest, err := render.RenderCommandsManifest(p.Cfg, p.MacCwd)
	if err != nil {
		return nil, fmt.Errorf("render commands manifest: %w", err)
	}
	mutagenAgent, err := mutagen.LinuxArm64Agent()
	if err != nil {
		return nil, fmt.Errorf("extract mutagen agent: %w", err)
	}
	in := devmbundle.BuildInput{
		Cfg:                    p.Cfg,
		Templates:              p.Templates,
		TLD:                    p.TLD,
		CARootPEM:              p.CARootPEM,
		SSHAuthorizedPubkey:    p.SSHAuthorizedPubkey,
		SSHHostPriv:            p.SSHHostPriv,
		SSHHostPub:             p.SSHHostPub,
		GuestDevm:              guestbin.Devm(),
		CommandsManifest:       commandsManifest,
		MutagenAgentLinuxArm64: mutagenAgent,
		MutagenVersion:         strings.TrimPrefix(mutagen.EmbeddedVersion(), "v"),
		SizingConf:             render.RenderSizingConf(p.Cfg),
		DevmSh:                 p.Cfg.Files.DevmSH,
		DevmMeSh:               p.Cfg.Files.DevmMeSH,
	}
	if p.Cfg.DockerEnabled() {
		in.DockerRuncShim = docker.Shim()
		in.DockerCLIShim = docker.DockerShim()
	}
	if p.Cfg.SSH != nil && len(*p.Cfg.SSH) > 0 {
		if p.SSHClientConfig == nil {
			return nil, fmt.Errorf("ssh bundle fields: cfg.SSH is non-empty but SSHClientConfig is nil — the start must fill the Provisioner's SSH fields from computeSSHBundleFields")
		}
		in.SSHClientConfig = p.SSHClientConfig
		in.SSHJumpClientPriv = p.SSHJumpClientPriv
		in.SSHKnownHostsAppend = p.SSHKnownHostsAppend
		in.SSHAgentBridgeUnit = p.SSHAgentBridgeUnit
	}
	body, err := devmbundle.Build(in)
	if err != nil {
		return nil, fmt.Errorf("build devm bundle: %w", err)
	}
	return body, nil
}

// serviceUnits returns the sorted unit names of services with an actual
// in-VM process (Exec or Systemd). Routing-only declarations (proxy
// hostnames with no process) are skipped — there's no unit to start.
func (p *Provisioner) serviceUnits() []string {
	var names []string
	for name, svc := range p.Cfg.Services.Entries {
		if svc.Systemd == "" && svc.ExecFunc == "" && len(svc.ExecArgv) == 0 {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// hasTemplates reports whether any service declares templates, so the
// script runs the /opt/devm/scripts/install-templates.sh dispatcher.
func (p *Provisioner) hasTemplates() bool {
	for _, svc := range p.Cfg.Services.Entries {
		if len(svc.Templates) > 0 {
			return true
		}
	}
	return false
}

// provisionedMarker is the guest path whose presence indicates this VM has
// already completed first-boot provisioning. The composed script writes it
// on a successful first boot; markerExists reads it to set firstBoot.
const provisionedMarker = "/var/lib/devm/provisioned"

// markerExists reports whether the first-boot marker is present in the guest.
//
// Retried on a transport error: this is the first guest call after boot,
// and a transient guest-agent transport drop here would misclassify a
// restart as a first boot — re-running the apt/install:/docker steps,
// where they fail and tear down a healthy VM. A genuine "marker absent" is
// a clean exit 1, not a transport error, so it is not retried.
func (p *Provisioner) markerExists(ctx context.Context) (bool, error) {
	code, err := guestexec.RunRetryTransport(ctx, p.Guest, p.VMName, guestexec.Command{
		Argv: []string{"test", "-f", provisionedMarker},
	})
	if err != nil {
		return false, fmt.Errorf("check the first-boot marker: %w", err)
	}
	switch code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("check the first-boot marker: test -f %s exited %d", provisionedMarker, code)
}

// stageTracker records the most recent `::devm:stage:<name>::` marker seen
// on the streamed output, so a script failure can be classified by the
// stage it had reached. observe is called concurrently from the stdout and
// stderr copy goroutines, so it locks.
type stageTracker struct {
	mu    sync.Mutex
	stage string
}

func (s *stageTracker) observe(line string) {
	const prefix = "::devm:stage:"
	t := strings.TrimSpace(line)
	if !strings.HasPrefix(t, prefix) || !strings.HasSuffix(t, "::") {
		return
	}
	name := strings.TrimSuffix(strings.TrimPrefix(t, prefix), "::")
	s.mu.Lock()
	s.stage = name
	s.mu.Unlock()
}

func (s *stageTracker) current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stage
}
