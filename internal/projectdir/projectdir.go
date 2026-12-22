// Package projectdir names the daemon-owned stores inside a project's
// runtime directory, <RuntimeDir>/<project>/. Every store name here is
// reserved for devm's own data in that directory.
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
	// Volumes is the project's volume image store (internal/volimage).
	Volumes = "volumes"
)

// Stores lists every name above. Code that creates or removes a store
// under the project directory uses the constants.
var Stores = []string{ApprovedSnapshot, Snapshots, PendingPassthrough, LastProposal, LastStart, Volumes}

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
