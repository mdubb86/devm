package wire

// The values below are also persisted in snapshot sidecars on disk, so
// a value never changes.

// SnapshotSource names what triggered a snapshot run.
type SnapshotSource string

const (
	SnapshotSourceCLI        SnapshotSource = "cli"
	SnapshotSourceOnStop     SnapshotSource = "on_stop"
	SnapshotSourceOnTeardown SnapshotSource = "on_teardown"
	SnapshotSourceCron       SnapshotSource = "cron"
	// SnapshotSourceUnknown is what ReadMeta returns when the sidecar is
	// missing but the archive is present — the archive's lineage was
	// lost but the bytes are still restorable.
	SnapshotSourceUnknown SnapshotSource = "unknown"
)

// SnapshotMode names how an archive's bytes were produced. "stream" is a
// hook-driven tar/stream contract (backup_<name> writes to stdout,
// restore_<name> reads from stdin). "path" is devm capturing a
// declared guest path directly — no hooks required.
type SnapshotMode string

const (
	SnapshotModeStream SnapshotMode = "stream"
	SnapshotModePath   SnapshotMode = "path"
)

// SnapshotStatus marks how a snapshot run concluded. SnapshotStatusOk
// means capture finished cleanly. SnapshotStatusPostFailed means the
// archive bytes are good but a path-mode post-hook returned non-zero
// afterwards — the archive is still restorable, but something
// downstream did not recover and operators may want to investigate.
type SnapshotStatus string

const (
	SnapshotStatusOk         SnapshotStatus = "ok"
	SnapshotStatusPostFailed SnapshotStatus = "post_failed"
)
