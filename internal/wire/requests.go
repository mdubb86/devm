package wire

import "fmt"

// InstallStepTimeoutEnv names the CLI's override of the composed
// script's devm.sh install()/startup() `timeout` budget, in seconds;
// the start request carries its value.
const InstallStepTimeoutEnv = "DEVM_INSTALL_STEP_TIMEOUT_S"

// InvalidInstallStepTimeout refuses an InstallStepTimeoutEnv value that
// is not a positive whole number of seconds.
func InvalidInstallStepTimeout(value string) error {
	return fmt.Errorf("%s=%q: must be a positive whole number of seconds", InstallStepTimeoutEnv, value)
}

// AttachTarget is where ssh finds a project to attach to.
type AttachTarget struct {
	SSHConfigPath string `json:"sshConfigPath"` // devm's ssh_config, which holds the project's entry
	HostAlias     string `json:"hostAlias"`     // the project's Host in it
}

// DefaultRecipesSearchLimit is how many recipes a search answers when
// it names no limit, and what `devm recipes search --limit` shows as
// its default.
const DefaultRecipesSearchLimit = 20

// The kinds of hostv1.DiffLine: a line only the current file has, one only
// the approved file has, one both have, and a note about the file (an
// empty file, a last line with no final newline) that is set apart in
// reverse video.
const (
	DiffAdd  = "add"
	DiffDel  = "del"
	DiffCtx  = "ctx"
	DiffNote = "note"
)
