// Package projectdir names the daemon-owned stores inside a project's
// runtime directory, <RuntimeDir>/<project>/. Repo and volume mirrors
// live in the same directory, one per label, so every store name here
// is reserved: a mirror labelled like a store would sync the guest's
// files straight into it.
package projectdir

import "strings"

const (
	// ApprovedSnapshot holds the bytes the user last approved.
	ApprovedSnapshot = "approved-snapshot"
	// Snapshots holds one archive directory per snapshot entry.
	Snapshots = "snapshots"
	// PendingPassthrough is the guest's pending passthrough request.
	PendingPassthrough = "pending-passthrough.json"
	// LastProposal is the attribution of the last propose call.
	LastProposal = "last-proposal.json"
	// LastStart is the outcome of the project's most recent start.
	LastStart = "last-start.json"
)

// Stores lists every name above. Code that creates or removes a store
// under the project directory uses the constants; label validation
// uses this list.
var Stores = []string{ApprovedSnapshot, Snapshots, PendingPassthrough, LastProposal, LastStart}

// IsStore reports whether name names one of the stores. The comparison
// ignores case because the Mac's default filesystem does.
func IsStore(name string) bool {
	for _, s := range Stores {
		if strings.EqualFold(s, name) {
			return true
		}
	}
	return false
}
