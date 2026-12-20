package procid

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// This is Linux's process identity, written over an injected file
// reader so it is tested on any platform.

// readFileFunc reads a whole file, as os.ReadFile does.
type readFileFunc func(name string) ([]byte, error)

// userHZ is the unit of Linux's /proc clock-tick fields: USER_HZ, which
// the kernel fixes at 100 for userspace whatever its internal HZ.
const userHZ = 100

// procStartMark is the start of the process holding pid: starttime
// (ticks since boot, fixed at fork) and the boot's id. ErrGone when no
// process holds pid: /proc/<pid> is missing, or the task was reaped
// between the open and the read (ESRCH).
func procStartMark(pid int, read readFileFunc) (mark, error) {
	path := "/proc/" + strconv.Itoa(pid) + "/stat"
	stat, err := read(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return mark{}, fmt.Errorf("pid %d: %w", pid, ErrGone)
	}
	if err != nil {
		return mark{}, fmt.Errorf("read %s: %w", path, err)
	}
	ticks, err := parseStatStartTicks(string(stat))
	if err != nil {
		return mark{}, fmt.Errorf("%s: %w", path, err)
	}
	boot, err := procBootID(read)
	if err != nil {
		return mark{}, err
	}
	return mark{ticks: ticks, boot: boot}, nil
}

// procBootID is the current boot's id.
func procBootID(read readFileFunc) (string, error) {
	const path = "/proc/sys/kernel/random/boot_id"
	b, err := read(path)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return id, nil
}

// procWallStart is m on the wall clock: boot time (btime, which moves
// when the clock is stepped) plus m's ticks. Only for a mark of the
// current boot.
func procWallStart(m mark, read readFileFunc) (time.Time, error) {
	boot, err := procBootID(read)
	if err != nil {
		return time.Time{}, err
	}
	if boot != m.boot {
		return time.Time{}, fmt.Errorf("a start in boot %s has no time in boot %s", m.boot, boot)
	}
	stat, err := read("/proc/stat")
	if err != nil {
		return time.Time{}, fmt.Errorf("read /proc/stat: %w", err)
	}
	btime, err := parseBootTime(string(stat))
	if err != nil {
		return time.Time{}, fmt.Errorf("/proc/stat: %w", err)
	}
	return btime.Add(time.Duration(m.ticks) * time.Second / userHZ), nil
}

// parseStatStartTicks reads starttime (field 22, in clock ticks since
// boot) from the text of /proc/<pid>/stat. The command name (field 2)
// is in parentheses and may hold spaces and ')', so fields are counted
// from the last ')'.
func parseStatStartTicks(stat string) (uint64, error) {
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, fmt.Errorf("no ')' in %q", stat)
	}
	// After the command: state is field 3, so starttime (22) is the
	// 20th field.
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 20 {
		return 0, fmt.Errorf("%d fields after the command, want at least 20: %q", len(fields), stat)
	}
	ticks, err := strconv.ParseUint(fields[19], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("starttime %q: %w", fields[19], err)
	}
	return ticks, nil
}

// parseBootTime reads btime (boot time, in seconds since the epoch) from
// the text of /proc/stat.
func parseBootTime(procStat string) (time.Time, error) {
	for _, line := range strings.Split(procStat, "\n") {
		if rest, ok := strings.CutPrefix(line, "btime "); ok {
			sec, err := strconv.ParseInt(strings.TrimSpace(rest), 10, 64)
			if err != nil {
				return time.Time{}, fmt.Errorf("btime %q: %w", rest, err)
			}
			return time.Unix(sec, 0), nil
		}
	}
	return time.Time{}, fmt.Errorf("no btime line")
}
