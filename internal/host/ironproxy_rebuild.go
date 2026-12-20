package host

import (
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/devmca"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
)

// rebuildIronProxyConfig reconstructs the full spawn config for a
// project's iron-proxy from daemon-readable state: listener ports from
// the on-disk config, allowlist + secret refs from the state snapshot's
// cfg, and secret VALUES from the on-disk secret store. The daemon can
// do this entirely on its own. A repo with no url takes the origin
// approved with the config (snapCfg.Files.Origin), never the folder's
// live one.
func rebuildIronProxyConfig(cfg identity.Config, projectID string, snapCfg schema.Config) (IronProxyConfig, error) {
	cfgPath, err := IronProxyConfigPath(cfg, projectID)
	if err != nil {
		return IronProxyConfig{}, fmt.Errorf("resolve config path: %w", err)
	}
	diskInfo, err := loadIronProxyInfoFromConfig(cfgPath)
	if err != nil {
		return IronProxyConfig{}, fmt.Errorf("load prior config: %w", err)
	}
	allowlist, bindings, err := egressPolicy(cfg, snapCfg)
	if err != nil {
		return IronProxyConfig{}, appliedConfigOriginError(err)
	}
	sockPath, err := IronPolicySocketPath(cfg, projectID)
	if err != nil {
		return IronProxyConfig{}, fmt.Errorf("policy socket path: %w", err)
	}
	return diskInfo.ironProxyPorts().listenOn(IronProxyConfig{
		DNSProxyIP:   interceptedEgressIP,
		CACertPath:   devmca.GuestCertPath(cfg),
		CAKeyPath:    devmca.GuestKeyPath(cfg),
		AllowList:    allowlist,
		PolicyTarget: "unix://" + sockPath,
		Secrets:      ironSecrets(bindings),
	}), nil
}

// ironSecrets converts resolved secret bindings to iron-proxy's
// config shape.
func ironSecrets(bindings []SecretBinding) []IronSecret {
	out := make([]IronSecret, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, IronSecret{Name: b.Name, Value: b.Value, Hosts: b.Hosts})
	}
	return out
}

// appliedConfigOriginError explains err from deriving egress from a
// baseline: a *repohelpers.NoOriginError there means the applied config
// records no approved git origin, which an approval alone does not
// change until a reconcile applies it. Any other err is returned as is.
func appliedConfigOriginError(err error) error {
	var noOrigin *repohelpers.NoOriginError
	if !errors.As(err, &noOrigin) {
		return err
	}
	return fmt.Errorf("the applied config records no approved git origin for its `repos:` entry with no `url:`; run `devm approve`, then `devm reconcile` to apply it (%w)", err)
}
