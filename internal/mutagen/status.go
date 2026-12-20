package mutagen

import "fmt"

// Status is a sync session's status: mutagen v0.18.1's
// synchronization.Status enum, in its order (pkg/synchronization's
// state.pb.go). TestStatusMatchesMutagen locks this table to the
// module's source.
type Status int

const (
	StatusDisconnected Status = iota
	StatusHaltedOnRootEmptied
	StatusHaltedOnRootDeletion
	StatusHaltedOnRootTypeChange
	StatusConnectingAlpha
	StatusConnectingBeta
	StatusWatching
	StatusScanning
	StatusWaitingForRescan
	StatusReconciling
	StatusStagingAlpha
	StatusStagingBeta
	StatusTransitioning
	StatusSaving
)

// statusNames holds each Status's two renderings: name is how a
// `{{.Status}}` template prints it (the protobuf enum name), text is how
// `{{json .}}` prints it (its MarshalText).
var statusNames = [...]struct{ name, text string }{
	StatusDisconnected:           {"Disconnected", "disconnected"},
	StatusHaltedOnRootEmptied:    {"HaltedOnRootEmptied", "halted-on-root-emptied"},
	StatusHaltedOnRootDeletion:   {"HaltedOnRootDeletion", "halted-on-root-deletion"},
	StatusHaltedOnRootTypeChange: {"HaltedOnRootTypeChange", "halted-on-root-type-change"},
	StatusConnectingAlpha:        {"ConnectingAlpha", "connecting-alpha"},
	StatusConnectingBeta:         {"ConnectingBeta", "connecting-beta"},
	StatusWatching:               {"Watching", "watching"},
	StatusScanning:               {"Scanning", "scanning"},
	StatusWaitingForRescan:       {"WaitingForRescan", "waiting-for-rescan"},
	StatusReconciling:            {"Reconciling", "reconciling"},
	StatusStagingAlpha:           {"StagingAlpha", "staging-alpha"},
	StatusStagingBeta:            {"StagingBeta", "staging-beta"},
	StatusTransitioning:          {"Transitioning", "transitioning"},
	StatusSaving:                 {"Saving", "saving"},
}

// ParseStatusName parses a status as a `{{.Status}}` template prints
// it ("Watching").
func ParseStatusName(name string) (Status, error) {
	for s, n := range statusNames {
		if n.name == name {
			return Status(s), nil
		}
	}
	return 0, fmt.Errorf("mutagen status %q is not one mutagen v0.18.1 defines", name)
}

// ParseStatusText parses a status as `sync list --template {{json .}}`
// prints it ("watching").
func ParseStatusText(text string) (Status, error) {
	for s, n := range statusNames {
		if n.text == text {
			return Status(s), nil
		}
	}
	return 0, fmt.Errorf("mutagen status %q is not one mutagen v0.18.1 defines", text)
}

// Synchronizing reports whether the session's sync loop is running:
// mutagen's own test for a connected session is a status of Watching or
// later.
func (s Status) Synchronizing() bool { return s >= StatusWatching }

// Stopped reports whether the session's sync loop has stopped making
// progress: disconnected, or halted on a root that was emptied, deleted
// or changed type. Every other status is a normal phase of a sync cycle.
func (s Status) Stopped() bool { return s == StatusDisconnected || s.Halted() }

// Halted reports whether mutagen halted the session for safety: its
// root was emptied, deleted or changed type. Unlike Disconnected, a
// halted session stays so until it is resumed by hand.
func (s Status) Halted() bool {
	return s >= StatusHaltedOnRootEmptied && s <= StatusHaltedOnRootTypeChange
}

// String is the status's `{{.Status}}` rendering.
func (s Status) String() string { return statusNames[s].name }
