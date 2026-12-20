package orchestrator

import (
	"strings"

	"github.com/mdubb86/devm/internal/status"
)

// stageLabels maps a script stage marker name to its spinner label. Only the
// long-running stages get their own line; everything else stays under the
// start's single "provisioning" spinner.
var stageLabels = map[string]string{
	"bundle":   "extracting devm bundle",
	"open":     "opening network",
	"packages": "apt install packages",
	"install":  "run install:",
	"docker":   "docker feature",
	"startup":  "run startup:",
}

// ProvisionProgress parses the provisioning script's stage markers
// (`::devm:stage:<name>::`, `::devm:progress:<name>:<i>:<n>::`) from a
// start's output lines, driving a status.Reporter spinner and capturing
// non-marker output for a failure dump.
type ProvisionProgress struct {
	r       status.Reporter
	capture strings.Builder // non-marker output of the run so far, for the failure dump
}

func NewProvisionProgress(r status.Reporter) *ProvisionProgress {
	return &ProvisionProgress{r: r}
}

// Line consumes one output line. Stage markers advance the spinner;
// progress markers emit sub-progress; everything else is captured for
// the failure dump.
func (pp *ProvisionProgress) Line(line string) {
	switch {
	case strings.HasPrefix(line, "::devm:stage:"):
		name := strings.TrimSuffix(strings.TrimPrefix(line, "::devm:stage:"), "::")
		if label, ok := stageLabels[name]; ok {
			pp.r.Step(label, false)
		}
	case strings.HasPrefix(line, "::devm:progress:"):
		// ::devm:progress:install:2:3::
		body := strings.TrimSuffix(strings.TrimPrefix(line, "::devm:progress:"), "::")
		parts := strings.Split(body, ":")
		if len(parts) == 3 {
			pp.r.Info(parts[0] + " [" + parts[1] + "/" + parts[2] + "]")
		}
	default:
		pp.capture.WriteString(line)
		pp.capture.WriteByte('\n')
	}
}

// FailureOutput returns the captured non-marker output of the run so far,
// dumped when provisioning fails.
func (pp *ProvisionProgress) FailureOutput() string {
	return pp.capture.String()
}
