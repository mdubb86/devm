package procid

import (
	"errors"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// startMark is the start of the process holding pid, a zombie included:
// p_starttime, which the kernel sets once, at fork. ErrGone when no
// process holds pid: kern.proc.pid then returns no entry, which x/sys
// reports as EIO.
func startMark(pid int) (mark, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if errors.Is(err, unix.EIO) {
		return mark{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	if err != nil {
		return mark{}, fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	st := kp.Proc.P_starttime
	return mark{ticks: uint64(st.Sec)*1_000_000 + uint64(st.Usec)}, nil
}

// currentBoot is darwin's boot id: none is needed, since p_starttime is
// a wall time that tells boots apart.
func currentBoot() (string, error) { return "", nil }

// wallStart is m on the wall clock.
func wallStart(m mark) (time.Time, error) {
	return time.UnixMicro(int64(m.ticks)), nil
}
