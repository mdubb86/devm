package a

import (
	"bytes"
	"strings"
)

func localConst(s string) string {
	const q = "'"
	return strings.ReplaceAll(s, q, `'\''`)
}

func byteLit(b []byte) []byte    { return bytes.ReplaceAll(b, []byte{'\''}, []byte(`'\''`)) }
func runeString(s string) string { return strings.ReplaceAll(s, string('\''), `'\''`) }
