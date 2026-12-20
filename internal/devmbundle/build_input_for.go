package devmbundle

import (
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/docker"
	"github.com/mdubb86/devm/internal/guestbin"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/schema"
)

// BuildInputFor assembles the BuildInput for a project. Single
// source for BuildInput field population: any future addition
// (new bundled binary, new env template, new blob) gets added
// here and every bundle-pipe entry point picks it up.
//
// The devm.sh and devm.me.sh the bundle ships, for the in-guest
// snapshot hook runner to source, are cfg's own (cfg.Files): the bytes
// it was parsed from, never the working copies the guest can rewrite.
//
// repoRoot is the project's Mac-side directory, where devm.yaml lives.
// The commands manifest derives a URL-nil, label-nil repo's guest path
// from its basename.
//
// templates are cfg's template installers by basename (see
// BuildInput.Templates). The paths differ ONLY in which cfg and
// templates they pass — reconcile passes the approved cfg and its fresh
// rendering, RefreshGuestBundle passes StateSnapshot.Cfg (last-applied)
// and the rendering it recorded. This helper does not know which caller
// invoked it and does not enforce approve semantics — that is the
// caller's responsibility.
func BuildInputFor(
	cfg schema.Config,
	templates map[string]string,
	repoRoot, daemonRuntimeDir, tld string,
	caPEM, sshAuthPub, sshHostPriv, sshHostPub []byte,
) (BuildInput, error) {
	commandsManifest, err := render.RenderCommandsManifest(cfg, repoRoot)
	if err != nil {
		return BuildInput{}, fmt.Errorf("render commands manifest: %w", err)
	}
	mutagenAgent, err := mutagen.LinuxArm64Agent()
	if err != nil {
		return BuildInput{}, fmt.Errorf("extract mutagen agent: %w", err)
	}
	in := BuildInput{
		Cfg:                    cfg,
		Templates:              templates,
		TLD:                    tld,
		CARootPEM:              caPEM,
		SSHAuthorizedPubkey:    sshAuthPub,
		SSHHostPriv:            sshHostPriv,
		SSHHostPub:             sshHostPub,
		GuestDevm:              guestbin.Devm(),
		CommandsManifest:       commandsManifest,
		MutagenAgentLinuxArm64: mutagenAgent,
		MutagenVersion:         strings.TrimPrefix(mutagen.EmbeddedVersion(), "v"),
		SizingConf:             render.RenderSizingConf(cfg),
		DevmSh:                 cfg.Files.DevmSH,
		DevmMeSh:               cfg.Files.DevmMeSH,
	}
	if cfg.DockerEnabled() {
		in.DockerRuncShim = docker.Shim()
		in.DockerCLIShim = docker.DockerShim()
	}
	if cfg.SSH != nil && len(*cfg.SSH) > 0 {
		if SSHEnricher == nil {
			return BuildInput{}, fmt.Errorf("ssh bundle fields: SSHEnricher not bound (daemon wiring bug)")
		}
		f, err := SSHEnricher(cfg, daemonRuntimeDir)
		if err != nil {
			return BuildInput{}, fmt.Errorf("ssh bundle fields: %w", err)
		}
		in.SSHClientConfig = f.ClientConfig
		in.SSHJumpClientPriv = f.JumpClientPriv
		in.SSHKnownHostsAppend = f.KnownHostsAppend
		in.SSHAgentBridgeUnit = f.AgentBridgeUnit
	}
	return in, nil
}
