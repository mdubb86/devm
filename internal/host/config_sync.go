package host

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/guesthost"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/mutagen"
	"github.com/mdubb86/devm/internal/mutagen/syncname"
	"github.com/mdubb86/devm/internal/render"
	"github.com/mdubb86/devm/internal/schema"
)

// configSyncIgnores ignores everything under <macCwd> except
// render.SyncedConfigFiles (devm.yaml, devm.me.yaml, devm.sh and
// devm.me.sh): the "*" blanket ignore covers the rest of the project's
// working tree, while the negations un-ignore only the four config
// files meant to cross into the guest. Template rendering reads those
// names from the approval, never the folder, so both use one list.
var configSyncIgnores = func() []string {
	ignores := []string{"*"}
	for _, name := range render.SyncedConfigFiles {
		ignores = append(ignores, "!"+name)
	}
	return ignores
}()

// configSyncConfig is the config session's mutagen settings. It carries
// no symlinks: the session syncs both ways with the guest, and a link
// the guest made for a config name would land in the Mac folder
// pointing at any file there (a .env), which the daemon would then read
// as that config file.
func configSyncConfig() mutagen.SessionConfig {
	c := mutagen.ComposeConfig(configSyncIgnores)
	mode := mutagen.SymlinkModeIgnore
	c.SymlinkMode = &mode
	return c
}

// SetupConfigSync makes sure the bidirectional mutagen session syncing
// <macCwd>/{devm.yaml,devm.me.yaml,devm.sh,devm.me.sh} with
// /home/devm/{devm.yaml,devm.me.yaml,devm.sh,devm.me.sh} is running
// for this start. A session that syncs this folder with these settings
// is kept, and resumed if paused, so a change made on either side
// while the VM was stopped still syncs. A session that does not (the
// folder was moved, or devm's settings for it changed) is ended and
// created again: the Mac working copy is its source, so it holds no
// state of its own.
func SetupConfigSync(ctx context.Context, cli *mutagen.CLI, cfg identity.Config, projectName, macCwd string) error {
	if macCwd == "" {
		return fmt.Errorf("config sync %s: macCwd required", projectName)
	}
	want := configSyncConfig()

	s, err := cli.FindSession(ctx, projectName, syncname.ConfigSyncLabel)
	if err != nil {
		return fmt.Errorf("config sync %s: list sessions: %w", projectName, err)
	}
	if s != nil {
		sameMac, err := sameFolder(s.AlphaPath, macCwd)
		if err != nil {
			return fmt.Errorf("config sync %s: %w", projectName, err)
		}
		if sameMac && s.BetaPath == schema.GuestHomeDir && sameSessionConfig(s.Config, want) {
			if s.Paused {
				if err := cli.SyncResume(ctx, s.ID); err != nil {
					return fmt.Errorf("config sync %s: resume session: %w", projectName, err)
				}
			}
			return nil
		}
		daemonlog.Infof(ctx, "config sync %s: session %s syncs %s with %s (%+v); this start needs %s with %s (%+v): recreating it",
			projectName, s.ID, s.AlphaPath, s.BetaPath, s.Config, macCwd, schema.GuestHomeDir, want)
		if err := cli.SyncTerminate(ctx, s.ID); err != nil {
			return fmt.Errorf("config sync %s: end the session for %s: %w", projectName, s.AlphaPath, err)
		}
	}

	configPath := mutagen.ConfigFilePath(mutagenSessionsDir(cfg), projectName, syncname.ConfigSyncLabel)
	if err := mutagen.WriteConfigFile(configPath, want); err != nil {
		return fmt.Errorf("config sync %s: write session config: %w", projectName, err)
	}

	beta := "devm@" + guesthost.For(projectName) + ":" + schema.GuestHomeDir
	if _, err := cli.SyncCreate(ctx, projectName, syncname.ConfigSyncLabel, macCwd, beta, configPath, nil); err != nil {
		return fmt.Errorf("config sync %s: create session: %w", projectName, err)
	}
	return nil
}

// sameFolder reports whether the session's recorded Mac path and this
// start's folder are the same directory, however each is spelled. A
// recorded path that no longer exists (the folder was moved) is not
// this start's folder.
func sameFolder(recorded, macCwd string) (bool, error) {
	have, err := os.Stat(recorded)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat the session's folder %s: %w", recorded, err)
	}
	want, err := os.Stat(macCwd)
	if err != nil {
		return false, fmt.Errorf("stat the project folder %s: %w", macCwd, err)
	}
	return os.SameFile(have, want), nil
}

// sameSessionConfig reports whether a session's settings, as mutagen
// lists them, are the ones a config file for want sets.
func sameSessionConfig(have, want mutagen.SessionConfig) bool {
	return have.SyncMode == want.SyncMode && have.ScanMode == want.ScanMode &&
		have.VCSIgnore == want.VCSIgnore && slices.Equal(have.Ignores, want.Ignores) &&
		ptrEqual(have.SymlinkMode, want.SymlinkMode)
}

// ptrEqual reports whether a and b are both nil or point at equal values.
func ptrEqual[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
