package procid

import (
	"os"
	"time"
)

func startMark(pid int) (mark, error) { return procStartMark(pid, os.ReadFile) }

func currentBoot() (string, error) { return procBootID(os.ReadFile) }

func wallStart(m mark) (time.Time, error) { return procWallStart(m, os.ReadFile) }
