//go:build !darwin && !linux

package supervisor

import (
	"errors"

	"github.com/mdubb86/devm/internal/procid"
)

func waitExit(procid.Process) error {
	return errors.New("watching a process for exit is unavailable on this platform")
}
