package host

import (
	"sync"
	"testing"
	"time"

	"github.com/mdubb86/devm/internal/wire"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStateCache_NewIsEmpty(t *testing.T) {
	c := NewStateCache()
	assert.Empty(t, c.AllProjectRows())
	assert.Equal(t, GlobalState{}, c.Global())
}

func TestStateCache_SetMacCwd_ThenGet(t *testing.T) {
	c := NewStateCache()
	c.AddProject("proj")
	c.SetMacCwd("proj", "/Users/x/proj")
	row, ok := c.ProjectRow("proj")
	require.True(t, ok)
	assert.Equal(t, "/Users/x/proj", row.MacCwd)
}

func TestStateCache_SetVMState_TransitionsCorrectly(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.SetVMState("p", VMRunning)
	row, _ := c.ProjectRow("p")
	assert.Equal(t, VMRunning, row.VMState)
	c.SetVMState("p", VMStopped)
	row, _ = c.ProjectRow("p")
	assert.Equal(t, VMStopped, row.VMState)
}

func TestStateCache_ProjectRow_UnknownReturnsFalse(t *testing.T) {
	c := NewStateCache()
	row, ok := c.ProjectRow("missing")
	assert.False(t, ok)
	assert.Equal(t, ProjectRow{}, row)
}

func TestStateCache_AllProjectRows_ReturnsCopy(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	m := c.AllProjectRows()
	m["p"] = ProjectRow{MacCwd: "/mutated"}
	row, _ := c.ProjectRow("p")
	assert.Equal(t, "/x", row.MacCwd, "AllProjectRows must return a copy; caller mutation must not leak")
}

func TestStateCache_RemoveProject_RemovesRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.RemoveProject("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

func TestStateCache_TouchProjectReconciled_UpdatesTimestamp(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	before := time.Now()
	c.TouchProjectReconciled("p")
	row, _ := c.ProjectRow("p")
	assert.False(t, row.LastReconciledAt.Before(before))
}

func TestStateCache_UpdateProject_NeverCreatesRow(t *testing.T) {
	c := NewStateCache()
	assert.False(t, c.UpdateProject("p", func(row *ProjectRow) { row.VMState = VMRunning }))
	c.TouchProjectReconciled("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

// Every per-project setter leaves a missing row missing; only
// AddProject creates one.
func TestStateCache_Setters_NeverCreateRow(t *testing.T) {
	c := NewStateCache()
	c.SetMacCwd("p", "/x")
	c.SetVMState("p", VMRunning)
	c.SetIronProxyHealth("p", wire.ProxyHealth{Status: wire.ProxyOK})
	c.SetApproveState("p", ApproveStateSummary{Diverged: true})
	c.SetProxyListenerHealth("p", true)
	c.TouchProjectReconciled("p")
	_, ok := c.ProjectRow("p")
	assert.False(t, ok)
}

func TestStateCache_UpdateProject_AppliesToExistingRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	assert.True(t, c.UpdateProject("p", func(row *ProjectRow) { row.VMState = VMRunning }))
	row, ok := c.ProjectRow("p")
	require.True(t, ok)
	assert.Equal(t, VMRunning, row.VMState)
}

func TestStateCache_AddProject_KeepsExistingRow(t *testing.T) {
	c := NewStateCache()
	c.AddProject("p")
	c.SetMacCwd("p", "/x")
	c.AddProject("p")
	row, _ := c.ProjectRow("p")
	assert.Equal(t, "/x", row.MacCwd)
}

func TestStateCache_Global_SetBuild(t *testing.T) {
	c := NewStateCache()
	b := wire.Build{Version: "0.99.0", Commit: "abc", Date: "2026-09-08"}
	c.SetBuild(b)
	assert.Equal(t, b, c.Global().Build)
}

func TestStateCache_ConcurrentReadWrite_RaceFree(t *testing.T) {
	// Verifies RWMutex + copy-on-return semantics under -race.
	c := NewStateCache()
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					c.AddProject("p")
					c.SetMacCwd("p", "/x")
					c.SetVMState("p", VMRunning)
					_, _ = c.ProjectRow("p")
					_ = c.AllProjectRows()
					_ = c.Global()
				}
			}
		}(i)
	}
	time.Sleep(50 * time.Millisecond)
	close(stop)
	wg.Wait()
}
