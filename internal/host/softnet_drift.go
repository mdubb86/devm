package host

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/mdubb86/devm/internal/daemonlog"
	"github.com/mdubb86/devm/internal/softnet"
	"github.com/mdubb86/devm/internal/wire"
)

var contractSHAShape = regexp.MustCompile(`^[0-9a-f]{64}$`)

// probeSoftnetContract queries softnet for its ContractSHA and validates
// the shape. A non-nil error means drift: the dial failed, the ack timed
// out, OR the response isn't a lowercase 64-char hex string.
func probeSoftnetContract(project, sock string) (string, error) {
	cli := newSoftnetClient(project, sock)
	sha, err := cli.getContract()
	if err != nil {
		return "", err
	}
	if !contractSHAShape.MatchString(sha) {
		return "", fmt.Errorf("softnet contract sha malformed: %q", sha)
	}
	return sha, nil
}

// softnetDrift probes name's softnet over its control socket sock and
// returns its drift, nil when it speaks this daemon's contract.
// projectDir is the project's Mac folder, named in the message.
func softnetDrift(name, sock, projectDir string) *wire.SoftnetDriftInfo {
	remoteSHA, probeErr := probeSoftnetContract(name, sock)
	return newSoftnetDriftInfo(name, projectDir, softnet.ContractSHA, remoteSHA, probeErr)
}

// newSoftnetDriftInfo returns nil when no drift. A probe error OR a sha
// mismatch produces a non-nil info with the user-facing Message baked in.
func newSoftnetDriftInfo(projectName, projectDir, localSHA, remoteSHA string, probeErr error) *wire.SoftnetDriftInfo {
	if probeErr == nil && remoteSHA == localSHA {
		return nil
	}
	return &wire.SoftnetDriftInfo{
		LocalSHA:  localSHA,
		RemoteSHA: remoteSHA,
		Message:   formatDriftMessage(projectName, projectDir, localSHA, remoteSHA),
	}
}

// formatDriftMessage is the single source of the restart-instruction
// block. If projectDir is empty, falls back to a generic placeholder so
// copy-paste still parses.
func formatDriftMessage(projectName, projectDir, localSHA, remoteSHA string) string {
	dir := projectDir
	if dir == "" {
		dir = "<your project directory>"
	}
	short := func(s string) string {
		if s == "" {
			return "unreachable"
		}
		if len(s) < 12 {
			return s
		}
		return s[:12]
	}
	return fmt.Sprintf(
		"softnet(%s): subprocess is running an older contract (sha=%s, build=%s).\n"+
			"Restart the VM to pick up the current code:\n"+
			"    cd %s && devm stop && devm start",
		projectName, short(remoteSHA), short(localSHA), dir,
	)
}

// logDriftIfAny probes softnet via sock and emits exactly one log line
// when drift is detected; nothing when subprocess and daemon agree.
func logDriftIfAny(ctx context.Context, projectID, projectDir, sock string) {
	remoteSHA, probeErr := probeSoftnetContract(projectID, sock)
	info := newSoftnetDriftInfo(projectID, projectDir, softnet.ContractSHA, remoteSHA, probeErr)
	if info == nil {
		return
	}
	// Collapse the multi-line message to one log line.
	oneLine := strings.ReplaceAll(info.Message, "\n", " | ")
	if probeErr != nil {
		daemonlog.Errorf(ctx, "softnet-drift: %s: probe failed: %v | %s", projectID, probeErr, oneLine)
	} else {
		daemonlog.Infof(ctx, "softnet-drift: %s", oneLine)
	}
}
