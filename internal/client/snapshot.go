package client

import (
	"context"

	"github.com/mdubb86/devm/internal/hostapi/hostv1"
)

// SnapshotCreate captures project's entry, labelled source. A refusal
// is *HostRefusal.
func (c *Client) SnapshotCreate(ctx context.Context, project, entry, source string) (*hostv1.SnapshotCreateResponse, error) {
	resp := &hostv1.SnapshotCreateResponse{}
	req := &hostv1.SnapshotCreateRequest{Project: project, Entry: entry, Source: source}
	if err := c.postProto(ctx, "/project/snapshot/create", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SnapshotRestore replays project's entry from the archive at ts, the
// latest when empty. force replays it though its mode or path differs
// from the entry's. Restored false with no error is the entry having no
// archive yet.
func (c *Client) SnapshotRestore(ctx context.Context, project, entry, ts string, force bool) (*hostv1.SnapshotRestoreResponse, error) {
	resp := &hostv1.SnapshotRestoreResponse{}
	req := &hostv1.SnapshotRestoreRequest{Project: project, Entry: entry, Ts: nonEmpty(ts), Force: force}
	if err := c.postProto(ctx, "/project/snapshot/restore", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SnapshotList lists every archive of project's entry, newest first, or
// with entry empty each declared entry's latest archive and the
// orphans.
func (c *Client) SnapshotList(ctx context.Context, project, entry string) (*hostv1.SnapshotListResponse, error) {
	resp := &hostv1.SnapshotListResponse{}
	req := &hostv1.SnapshotListRequest{Project: project, Entry: nonEmpty(entry)}
	if err := c.postProto(ctx, "/project/snapshot/list", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SnapshotPrune removes all but the newest keep archives of project's
// entry.
func (c *Client) SnapshotPrune(ctx context.Context, project, entry string, keep int32) (*hostv1.SnapshotPruneResponse, error) {
	resp := &hostv1.SnapshotPruneResponse{}
	req := &hostv1.SnapshotPruneRequest{Project: project, Entry: entry, Keep: keep}
	if err := c.postProto(ctx, "/project/snapshot/prune", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SnapshotShow is the meta of project's entry's archive at ts, the
// latest when empty.
func (c *Client) SnapshotShow(ctx context.Context, project, entry, ts string) (*hostv1.SnapshotShowResponse, error) {
	resp := &hostv1.SnapshotShowResponse{}
	req := &hostv1.SnapshotShowRequest{Project: project, Entry: entry, Ts: nonEmpty(ts)}
	if err := c.postProto(ctx, "/project/snapshot/show", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// SnapshotClear removes every archive of project's entry.
func (c *Client) SnapshotClear(ctx context.Context, project, entry string) (*hostv1.SnapshotClearResponse, error) {
	resp := &hostv1.SnapshotClearResponse{}
	req := &hostv1.SnapshotClearRequest{Project: project, Entry: entry}
	if err := c.postProto(ctx, "/project/snapshot/clear", req, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// nonEmpty is s, or nil when s is empty: an optional field left unset.
func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
