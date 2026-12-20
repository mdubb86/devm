package host

import (
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/schema"
)

// WorkspaceEntry is a mirrored repo or volume, pairing its guest-view
// path (GuestPath) with its Mac-side mirror storage path (StoragePath)
// and the label its mutagen sync session runs under. Used to translate
// a VM-emitted path (e.g. from a screenshot or test-output path a guest
// process printed) back to where it actually lives on the Mac.
type WorkspaceEntry struct {
	ProjectName string
	Label       string
	GuestPath   string
	StoragePath string
}

// projectWorkspaceEntries builds one WorkspaceEntry per mirrored repo
// or volume declared in pcfg, for the given projectID. Label
// resolution uses RepoConfig.ResolveLabel /
// Volume.ResolveLabel rules, with one deliberate divergence: a
// URL-nil, label-nil primary repo would normally fall back to the
// basename of the Mac checkout dir (macCwd) — that value isn't
// persisted on StateSnapshot, so this falls back to projectID
// instead, which is the same string under the default
// `project.name` == checkout-dirname convention.
func projectWorkspaceEntries(cfg identity.Config, projectID string, pcfg *schema.Config) []WorkspaceEntry {
	var out []WorkspaceEntry
	for _, e := range ConfigEntities(pcfg, projectID) {
		if !e.Mirrored {
			continue
		}
		out = append(out, WorkspaceEntry{
			ProjectName: projectID,
			Label:       e.Label,
			GuestPath:   e.GuestPath,
			StoragePath: MirrorMacDir(cfg, projectID, e.Label),
		})
	}
	return out
}
