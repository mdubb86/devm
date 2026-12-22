package scriptfile

import (
	"fmt"
	"sort"
	"strings"

	"github.com/mdubb86/devm/internal/guestpath"
)

// WrapperInput drives RenderWrapper. FunctionName is required; the
// zero value of every other field is a valid "no op" (no env exports,
// no PATH prepend, no cd). DevmShPath / DevmMeShPath default to the
// approved copies the bundle installs in the guest (/opt/devm) when
// empty, so guest callers don't need to set them; host-side callers
// pass the Mac project root's devm.sh / devm.me.sh instead. ScriptsDirArg, when set, takes both from the
// directory the script's first argument names instead, shifting it off
// before the function's: a script rendered on one machine and run on
// another names no path on either.
type WrapperInput struct {
	FunctionName  string
	Env           map[string]string
	PathPrepend   []string
	Cwd           string
	DevmShPath    string
	DevmMeShPath  string
	ScriptsDirArg bool
}

// DevmSH and DevmMeSH are the scripts' file names, which a
// ScriptsDirArg script sources from its directory.
const (
	DevmSH   = "devm.sh"
	DevmMeSH = "devm.me.sh"
)

// RenderWrapper produces a bash script body that sources the project's
// devm.sh + devm.me.sh (if present) and invokes in.FunctionName, with
// env exports and an optional cwd bracketed around the call.
func RenderWrapper(in WrapperInput) (string, error) {
	if strings.TrimSpace(in.FunctionName) == "" {
		return "", fmt.Errorf("render wrapper: FunctionName is required")
	}
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("set -eo pipefail\n")

	if len(in.Env) > 0 {
		keys := make([]string, 0, len(in.Env))
		for k := range in.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "export %s=\"%s\"\n", k, bashEscape(in.Env[k]))
		}
	}
	if len(in.PathPrepend) > 0 {
		fmt.Fprintf(&b, "export PATH=\"%s:$PATH\"\n", bashEscape(strings.Join(in.PathPrepend, ":")))
	}

	if in.ScriptsDirArg {
		b.WriteString("__devm_scripts=$1\n")
		b.WriteString("shift\n")
		fmt.Fprintf(&b, "source \"$__devm_scripts/%s\"\n", DevmSH)
		fmt.Fprintf(&b, "[ -f \"$__devm_scripts/%[1]s\" ] && source \"$__devm_scripts/%[1]s\"\n", DevmMeSH)
		b.WriteString("unset __devm_scripts\n")
	} else {
		devmSh := in.DevmShPath
		if devmSh == "" {
			devmSh = guestpath.DevmScript
		}
		devmMeSh := in.DevmMeShPath
		if devmMeSh == "" {
			devmMeSh = guestpath.DevmMeScript
		}
		fmt.Fprintf(&b, "source \"%s\"\n", bashEscape(devmSh))
		fmt.Fprintf(&b, "[ -f \"%[1]s\" ] && source \"%[1]s\"\n", bashEscape(devmMeSh))
	}

	if in.Cwd != "" {
		fmt.Fprintf(&b, "cd \"%s\"\n", bashEscape(in.Cwd))
	}

	fmt.Fprintf(&b, "%s \"$@\"\n", in.FunctionName)
	return b.String(), nil
}

// bashEscape prepares a value for a double-quoted bash string literal:
// backslash-escape `\`, `"`, `$` and the backtick, the characters bash
// interprets inside double quotes, so the value is data and nothing in
// it runs.
func bashEscape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, `$`, `\$`)
	v = strings.ReplaceAll(v, "`", "\\`")
	return v
}
