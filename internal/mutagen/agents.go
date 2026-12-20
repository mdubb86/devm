package mutagen

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

// LinuxArm64Agent returns the linux/arm64 mutagen-agent binary, the
// only agent devm's aarch64 guest image needs.
func LinuxArm64Agent() ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(linuxArm64AgentGz))
	if err != nil {
		return nil, fmt.Errorf("mutagen linux_arm64 agent: gzip open: %w", err)
	}
	defer gz.Close()
	body, err := io.ReadAll(gz)
	if err != nil {
		return nil, fmt.Errorf("mutagen linux_arm64 agent: read: %w", err)
	}
	return body, nil
}
