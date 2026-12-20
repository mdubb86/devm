// The approve gate: what start, reconcile and run apply is the approved
// snapshot of a project's config files, never the working copy. See
// docs/superpowers/specs/2026-08-31-devm-approve-gate-design.md.
package host

import (
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/repohelpers"
	"github.com/mdubb86/devm/internal/schema"
)

const approveChangedMessage = "devm.yaml (or devm.me.yaml, devm.sh, devm.me.sh, or the folder's git origin) changed while you were reviewing; re-run `devm approve`"

const approveRefusalMessage = `devm.yaml (or devm.me.yaml, devm.sh, devm.me.sh, or the folder's git origin) has changed since it was last approved.
Run ` + "`devm approve`" + ` in this terminal to review and approve the change.`

const notApprovedMessage = `This project's devm.yaml (and devm.me.yaml, devm.sh, devm.me.sh) have not been approved yet.
Run ` + "`devm approve`" + ` in this terminal to review and approve them.`

// errApproveRequired means a project's config files, or its folder's
// git origin, differ from its approved snapshot, or it has none
// (errNotApproved).
var errApproveRequired = errors.New("config files differ from the approved snapshot")

// errNotApproved means nothing has been approved for the project: no
// start or reconcile approves anything on its own.
var errNotApproved = fmt.Errorf("%w: nothing approved yet", errApproveRequired)

// errApprovedConfigInvalid means the approved files do not parse: the
// user fixes them and approves again.
var errApprovedConfigInvalid = errors.New("parse approved config")

// loadApprovedConfig is the config a start or reconcile applies to
// projectID: the one parsed from its approved snapshot (approvedConfigFiles).
func loadApprovedConfig(cfg identity.Config, projectID, macCwd string) (schema.Config, error) {
	files, err := approvedConfigFiles(cfg, projectID, macCwd)
	if err != nil {
		return schema.Config{}, err
	}
	parsed, err := config.Parse(macCwd, files)
	if err != nil {
		return schema.Config{}, fmt.Errorf("%w: %w", errApprovedConfigInvalid, err)
	}
	return parsed, nil
}

// approvedConfigFiles is projectID's approved snapshot of devm.yaml,
// devm.me.yaml, devm.sh and devm.me.sh, with the git origin approved
// with them. Callers hold projectID's lock, as every writer of the
// approve store does, so the snapshot read here is one approval, never a
// mix of two. It refuses with errApproveRequired unless the four files
// at macCwd (the project's Mac cwd) match that snapshot and the folder's
// live origin matches the approved one. Callers use the snapshot's
// bytes and origin, never the files or origin at macCwd, so anything the
// guest rewrites after the comparison changes nothing.
func approvedConfigFiles(cfg identity.Config, projectID, macCwd string) (schema.ConfigFiles, error) {
	current, err := readConfigFiles(macCwd)
	if err != nil {
		return schema.ConfigFiles{}, err
	}
	snap, hasSnap, err := approve.NewStore(cfg).Read(projectID)
	if err != nil {
		return schema.ConfigFiles{}, err
	}
	if !hasSnap {
		return schema.ConfigFiles{}, errNotApproved
	}
	if approve.HashFile(current.DevmYAML) != approve.HashFile(snap.DevmYAML) ||
		approve.HashFile(current.MeYAML) != approve.HashFile(snap.MeYAML) ||
		approve.HashFile(current.DevmSH) != approve.HashFile(snap.DevmSH) ||
		approve.HashFile(current.DevmMeSH) != approve.HashFile(snap.DevmMeSH) {
		return schema.ConfigFiles{}, errApproveRequired
	}
	files := snapshotFiles(snap)
	liveOrigin, err := approvalOrigin(macCwd, files)
	if err != nil {
		return schema.ConfigFiles{}, err
	}
	if !sameOrigin(liveOrigin, snap.Origin) {
		return schema.ConfigFiles{}, errApproveRequired
	}
	return files, nil
}

// snapshotFiles is an approval's files with the origin approved with
// them.
func snapshotFiles(snap approve.Snapshot) schema.ConfigFiles {
	return schema.ConfigFiles{
		DevmYAML: snap.DevmYAML,
		MeYAML:   snap.MeYAML,
		DevmSH:   snap.DevmSH,
		DevmMeSH: snap.DevmMeSH,
		Origin:   snap.Origin,
	}
}

// approvalOrigin is the project folder's live git origin URL, as an
// approval of files records it: the URL a `repos:` entry with no
// `url:` takes. It is nil when the files declare no such entry, when
// they do not parse (approve reports that, and start refuses them), or
// when the folder has no origin (start then refuses the entry, naming
// that). It is read here, to compare and to record, and never to route
// a credential: the guest can rewrite the folder's .git/config.
func approvalOrigin(macCwd string, files schema.ConfigFiles) (*string, error) {
	parsed, err := config.Parse(macCwd, files)
	if err != nil {
		return nil, nil
	}
	needed := false
	for _, r := range parsed.Repos {
		if r.URL == nil {
			needed = true
		}
	}
	if !needed {
		return nil, nil
	}
	url, err := repohelpers.DeriveRepoURL(macCwd)
	var noOrigin *repohelpers.NoOriginError
	if errors.As(err, &noOrigin) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read the folder's git origin: %w", err)
	}
	return &url, nil
}

// sameOrigin reports whether two approval origins are the same: both
// absent, or the same URL.
func sameOrigin(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// readConfigFiles reads the working copy approvedConfigFiles compares
// with the snapshot. A test replaces it to rewrite devm.yaml right
// after the read, the way a guest could.
var readConfigFiles = config.ReadFiles

// approveRequiredMessage is what the user is told when err, an
// errApproveRequired, refuses their command: which `devm approve` run
// lets it go ahead.
func approveRequiredMessage(err error) string {
	if errors.Is(err, errNotApproved) {
		return notApprovedMessage
	}
	return approveRefusalMessage
}
