package a

import (
	"bytes"
	"strings"
	str "strings"
)

const sq = "'"

const (
	other = "x"
	quote = `'`
)

func literal(s string) string   { return strings.ReplaceAll(s, "'", `'\''`) }
func aliased(s string) string   { return str.ReplaceAll(s, "'", `'\''`) }
func constant(s string) string  { return strings.ReplaceAll(s, sq, `'\''`) }
func grouped(s string) string   { return strings.Replace(s, quote, `'\''`, -1) }
func hex(s string) string       { return strings.ReplaceAll(s, "\x27", `'\''`) }
func replacer(s string) string  { return strings.NewReplacer("'", `'\''`).Replace(s) }
func splitJoin(s string) string { return strings.Join(strings.Split(s, "'"), `'\''`) }
func splitN(s string) []string  { return strings.SplitN(s, "'", -1) }
func onBytes(b []byte) []byte   { return bytes.ReplaceAll(b, []byte("'"), []byte(`'\''`)) }
func unrelated(s string) string { return strings.ReplaceAll(s, other, "y") }
