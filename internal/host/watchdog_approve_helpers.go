package host

import (
	"errors"
	"fmt"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/config"
	"github.com/mdubb86/devm/internal/identity"
)

// approveStateSummaryFromDisk is projectID's ApproveStateSummary: it is
// diverged exactly when a start would refuse the folder's config for
// want of approval (approvedConfigFiles: any of the four config files or
// the git origin differs from the approval, or nothing is approved) or
// because a config file is one devm will not read, so
// `devm status --all` and the gate never disagree. Callers that do not
// hold the project lock may see a summary an approval in progress is
// about to change; the next watchdog pass corrects it.
func approveStateSummaryFromDisk(cfg identity.Config, projectID, configDir string) (ApproveStateSummary, error) {
	var summary ApproveStateSummary
	_, err := approvedConfigFiles(cfg, projectID, configDir)
	switch {
	case errors.Is(err, errApproveRequired), errors.Is(err, config.ErrRefusedConfigFile):
		// A config file devm will not read refuses a start as surely as
		// an unapproved one; the watchdog reports the change once, as
		// drift, not each pass as an error.
		summary.Diverged = true
	case err != nil:
		return ApproveStateSummary{}, fmt.Errorf("compare config files with the approval: %w", err)
	}
	snap, hasSnap, err := approve.NewStore(cfg).Read(projectID)
	if err != nil {
		return ApproveStateSummary{}, fmt.Errorf("read approved snapshot: %w", err)
	}
	if hasSnap {
		since := snap.Manifest.Timestamp
		summary.ApprovedSince = &since
	}
	return summary, nil
}
