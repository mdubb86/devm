// Package guestpath holds where the devm bundle's artifacts sit in the
// guest once it is extracted. Go code that names a bundle path in the
// guest uses one of these constants rather than spelling the path out.
package guestpath

const (
	Root               = "/opt/devm"
	InstallScript      = Root + "/install.sh"
	DevmScript         = Root + "/devm.sh"
	DevmMeScript       = Root + "/devm.me.sh"
	CommandsManifest   = Root + "/commands.json"
	ScriptsDir         = Root + "/scripts"
	Wrapper            = ScriptsDir + "/with-devm-env"
	Dispatcher         = ScriptsDir + "/install-templates.sh"
	ServiceWrappersDir = Root + "/service-wrappers"
	CronWrappersDir    = Root + "/cron-wrappers"
)
