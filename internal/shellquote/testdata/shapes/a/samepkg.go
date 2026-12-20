package a

import "strings"

// sq is declared in shapes.go: a constant from another file of the
// same package.
func otherFile(s string) string { return strings.ReplaceAll(s, sq, `'\''`) }
