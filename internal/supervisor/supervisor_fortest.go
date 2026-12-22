package supervisor

import (
	"sync"
	"time"
)

// TestingT is the part of a test HoldRestartBackoffsForTest uses;
// *testing.T has it.
type TestingT interface {
	Helper()
	Cleanup(func())
	Fatalf(format string, args ...any)
}

// eventTimeout bounds a test's wait for something that must happen. A
// loaded machine at background priority takes seconds to start a
// process, so this is many times what a slow pass needs: only a defect
// runs it out.
const eventTimeout = 15 * time.Second

// HeldRestartBackoffs stands in for the restart backoff's sleep: until
// Release, each backoff reports that it started and waits for Release
// instead of its delay, so a test acts while a backoff is known to be
// under way however slowly it runs. Once released, a backoff sleeps its
// delay.
type HeldRestartBackoffs struct {
	entered  chan struct{}
	released chan struct{}
	once     sync.Once
}

// HoldRestartBackoffsForTest holds every restart backoff of a spawn
// started from now until the test ends or calls Release. Tests that use
// it must not run in parallel: the backoff's sleep is the package's.
func HoldRestartBackoffsForTest(t TestingT) *HeldRestartBackoffs {
	t.Helper()
	h := &HeldRestartBackoffs{entered: make(chan struct{}, 1), released: make(chan struct{})}
	orig := restartSleep
	t.Cleanup(func() { restartSleep = orig })
	t.Cleanup(h.Release)
	restartSleep = func(d time.Duration) {
		select {
		case <-h.released:
			orig(d)
			return
		default:
		}
		h.entered <- struct{}{}
		<-h.released
	}
	return h
}

// WaitEntered waits until a restart backoff is under way.
func (h *HeldRestartBackoffs) WaitEntered(t TestingT) {
	t.Helper()
	select {
	case <-h.entered:
	case <-time.After(eventTimeout):
		t.Fatalf("no restart backoff started")
	}
}

// Release ends the held backoffs: the supervisor goes on to run each
// spawn again, or not, as it would at the end of its delay.
func (h *HeldRestartBackoffs) Release() { h.once.Do(func() { close(h.released) }) }
