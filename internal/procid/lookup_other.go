//go:build !darwin && !linux

package procid

import (
	"errors"
	"time"
)

// These are unavailable here: devm runs on macOS, and its guest on
// Linux. The stubs only let the package build and vet elsewhere.
var errUnavailable = errors.New("process lookup unavailable on this platform")

func startMark(pid int) (mark, error)     { return mark{}, errUnavailable }
func currentBoot() (string, error)        { return "", errUnavailable }
func wallStart(m mark) (time.Time, error) { return time.Time{}, errUnavailable }
