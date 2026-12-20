package main

import (
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/logstore"
)

// The store's files take their group from the directory they are made
// in: a BSD rule macOS keeps, which Linux follows only for a setgid
// directory.

// otherGroup is one of this process's groups other than its primary
// one, standing in for devm's group: what the store takes must come
// from the dir above, not from the writer's own group.
func otherGroup(t *testing.T) int {
	t.Helper()
	groups, err := os.Getgroups()
	require.NoError(t, err)
	for _, g := range groups {
		if g != os.Getgid() {
			return g
		}
	}
	t.Skip("this process has no group besides its primary one")
	return 0
}

func TestLogToStore_WritesHelperRecordsTheUserCanRead(t *testing.T) {
	restoreLogging(t)
	log.SetPrefix("devm-helper: ")
	group := otherGroup(t)
	root := filepath.Join(t.TempDir(), "devm")
	require.NoError(t, os.Mkdir(root, 0o750))
	require.NoError(t, os.Chown(root, -1, group))
	dir := filepath.Join(root, "helper")

	w, err := logToStore(dir)
	require.NoError(t, err)
	log.Printf("accept: boom")
	require.NoError(t, w.Close())

	recs, _, err := logstore.Tail(dir, 10, nil)
	require.NoError(t, err)
	require.Len(t, recs, 1)
	rec := recs[0]
	assert.Equal(t, "helper", rec.Source)
	assert.Equal(t, "INFO", rec.Level)
	assert.Equal(t, "accept: boom", rec.Msg, "source says who wrote it; no prefix")
	assert.False(t, rec.Time.IsZero())
	assert.Empty(t, rec.Attrs)
	assert.Equal(t, 1, strings.Count(string(rec.Raw), `"source"`), "source written once: %s", rec.Raw)

	info, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o750), info.Mode().Perm(), "store dir")
	assert.Equal(t, uint32(group), info.Sys().(*syscall.Stat_t).Gid, "store dir takes the group of the dir above")
	segs, err := filepath.Glob(filepath.Join(dir, "*.jsonl"))
	require.NoError(t, err)
	require.NotEmpty(t, segs)
	for _, s := range segs {
		info, err := os.Stat(s)
		require.NoError(t, err)
		assert.Equal(t, fs.FileMode(0o640), info.Mode().Perm(), "segment %s", s)
		assert.Equal(t, uint32(group), info.Sys().(*syscall.Stat_t).Gid, "segment %s takes the store's group", s)
	}
}
