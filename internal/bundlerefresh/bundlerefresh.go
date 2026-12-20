// Package bundlerefresh holds the time bounds of a bundle refresh the
// guest asks for (`devm upgrade`), shared by the daemon that does the
// refresh and the guest binary that waits for it.
package bundlerefresh

import "time"

// PipeTimeout bounds the daemon's pipe of the refreshed bundle into the
// guest. The daemon holds the project's lock meanwhile, so the host,
// not the guest, decides when the wait ends.
const PipeTimeout = 2 * time.Minute

// ClientTimeout is how long the guest's `devm upgrade` waits for the
// daemon's answer: the pipe's bound plus a one-minute margin. The
// margin covers building the bundle on the Mac, which has no bound of
// its own, and the round trip; it is an allowance, not a guarantee.
// Without it the guest would give up on a refresh the daemon is still
// allowed to finish.
const ClientTimeout = PipeTimeout + time.Minute
