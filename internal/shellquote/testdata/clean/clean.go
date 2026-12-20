package clean

import "strings"

func contains(s string) bool { return strings.ContainsRune(s, '\'') }
func other(s string) string  { return strings.ReplaceAll(s, `"`, `\"`) }
