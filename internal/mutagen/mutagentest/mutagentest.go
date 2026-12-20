// Package mutagentest holds what the fake mutagen CLIs in devm's tests
// share: the label selection `mutagen sync list --label-selector`
// does, and sessions labelled the way devm labels them.
package mutagentest

import (
	"fmt"
	"strings"

	"github.com/mdubb86/devm/internal/mutagen"
)

// Labelled is s carrying project's and entity's labels, as every
// session devm creates does.
func Labelled(project, entity string, s mutagen.SyncSession) mutagen.SyncSession {
	s.Labels = map[string]string{mutagen.ProjectLabel: project, mutagen.EntityLabel: entity}
	return s
}

// Selector is the --label-selector a `sync list` was given in args, or
// "".
func Selector(args []string) string {
	for i, a := range args {
		if a == "--label-selector" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// Matches reports whether s's labels satisfy selector, a comma-separated
// list of key=value equalities: the only form devm sends
// (mutagen.ProjectSelector, mutagen.EntitySelector). It panics on any
// other form, so a fake never answers a selector it does not model.
func Matches(s mutagen.SyncSession, selector string) bool {
	if selector == "" {
		return true
	}
	for _, term := range strings.Split(selector, ",") {
		k, v, ok := strings.Cut(term, "=")
		if !ok {
			panic(fmt.Sprintf("mutagentest: selector term %q is not key=value", term))
		}
		if got, has := s.Labels[k]; !has || got != v {
			return false
		}
	}
	return true
}
