// pending_passthrough.go — per-project storage for a passthrough
// window a guest agent (`devm passthrough <duration> --reason ...`) requested
// and that a human on the Mac side has not yet approved or denied.
//
// Only one pending request per project at a time. A second guest
// request replaces the first — most-recent wins.
package host

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/mdubb86/devm/internal/identity"
	"github.com/mdubb86/devm/internal/projectdir"
)

// PendingPassthroughRequest is the record a guest passthrough request
// leaves on disk while waiting for Mac-side approval. Lives at
// <RuntimeDir>/<projectID>/pending-passthrough.json.
type PendingPassthroughRequest struct {
	// Reason is the human-readable justification the guest supplied.
	// The Mac reviewer sees this verbatim.
	Reason string `json:"reason"`
	// DurationSeconds is the window length the guest asked for. The
	// guest CLI requires this to be positive — a pending record with
	// 0 here is either from a pre-required-duration devm binary
	// still on disk, or malformed; the approve handler refuses it.
	DurationSeconds int `json:"duration_seconds"`
	// Cwd is the guest cwd at request time — attribution only.
	Cwd string `json:"cwd,omitempty"`
	// Branch is `git symbolic-ref --short HEAD` at request time —
	// attribution only.
	Branch string `json:"branch,omitempty"`
	// Timestamp is when the daemon recorded the request (RFC3339 UTC).
	Timestamp string `json:"timestamp"`
	// Source records who submitted the request. Always "guest": the
	// only writer is the guest-API listener's handler, which sets it
	// itself rather than trusting the request body. Kept for symmetry
	// with last-proposal.json.
	Source string `json:"source"`
	// ID identifies this exact record: the SHA-256 of its stored bytes,
	// set by ReadPendingPassthrough. `devm passthrough approve` sends
	// back the ID of the request it showed, and the daemon opens the
	// window only if the pending request is still that one.
	ID string `json:"-"`
}

// maxGuestPassthroughSeconds caps the window a guest may request. A
// guest picks its own duration, so without a ceiling one approval could
// lift the allowlist for as long as the guest likes.
const maxGuestPassthroughSeconds = 60 * 60

// checkGuestPassthroughDuration refuses a guest-requested duration that
// is not positive or exceeds maxGuestPassthroughSeconds.
func checkGuestPassthroughDuration(seconds int) error {
	if seconds <= 0 {
		return fmt.Errorf("duration required — the guest client must pass a positive duration_seconds")
	}
	if seconds > maxGuestPassthroughSeconds {
		return fmt.Errorf("duration %s exceeds the %s a guest may request — ask for a shorter window, or open one from the Mac with `devm passthrough open <duration>`",
			time.Duration(seconds)*time.Second, time.Duration(maxGuestPassthroughSeconds)*time.Second)
	}
	return nil
}

func pendingPassthroughPath(cfg identity.Config, projectID string) string {
	return filepath.Join(cfg.RuntimeDir(), projectID, projectdir.PendingPassthrough)
}

// WritePendingPassthrough atomically stores req at the project's
// pending-passthrough.json. Overwrites any prior request — the guest
// can update the reason or duration by submitting again.
func WritePendingPassthrough(cfg identity.Config, projectID string, req PendingPassthroughRequest) error {
	path := pendingPassthroughPath(cfg, projectID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("pending-passthrough mkdir: %w", err)
	}
	body, err := json.MarshalIndent(req, "", "  ")
	if err != nil {
		return fmt.Errorf("pending-passthrough marshal: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o644); err != nil {
		return fmt.Errorf("pending-passthrough write tmp: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("pending-passthrough rename: %w", err)
	}
	return nil
}

// ReadPendingPassthrough returns the current pending request if any.
// (nil, false, nil) when no request is queued.
func ReadPendingPassthrough(cfg identity.Config, projectID string) (*PendingPassthroughRequest, bool, error) {
	body, err := os.ReadFile(pendingPassthroughPath(cfg, projectID))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("pending-passthrough read: %w", err)
	}
	var req PendingPassthroughRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, false, fmt.Errorf("pending-passthrough unmarshal: %w", err)
	}
	sum := sha256.Sum256(body)
	req.ID = hex.EncodeToString(sum[:])
	return &req, true, nil
}

// ClearPendingPassthrough removes the project's pending-passthrough.json.
// A missing file is not an error.
func ClearPendingPassthrough(cfg identity.Config, projectID string) error {
	err := os.Remove(pendingPassthroughPath(cfg, projectID))
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("pending-passthrough remove: %w", err)
}
