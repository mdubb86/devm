package skills

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/mdubb86/devm/internal/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSchemaSkillMentionsAllConfigFields fails when a new field is
// added to schema.Config OR any struct reachable from it (Service,
// Template, etc.) but schema.md forgets to mention it. The
// check is over `yaml:` tag names (the user-facing names), not Go
// field names.
//
// Walks the type graph recursively so nested additions (e.g. a new
// Template.Sudo field) don't slip past — that was the miss that let
// Bug G's sudo escape hatch land undocumented.
func TestSchemaSkillMentionsAllConfigFields(t *testing.T) {
	s, err := Get("schema")
	require.NoError(t, err)
	body := s.Body

	visited := map[reflect.Type]bool{}
	var missing []string
	collectYAMLFields(reflect.TypeOf(schema.Config{}), body, visited, &missing)
	require.Empty(t, missing,
		"schema.md is missing references for these yaml fields: %v "+
			"(add them to the schema cheatsheet)", missing)
}

func TestCollectYAMLFields_CatchesNestedMissing(t *testing.T) {
	// Regression pin for the drift walker itself. Body omits any mention
	// of "sudo" — the walker must surface it as missing since Template
	// (nested under Config.Services[*].Templates) has a sudo yaml field.
	body := "The schema mentions `install` and `mounts` and `templates` at the top level."
	visited := map[reflect.Type]bool{}
	var missing []string
	collectYAMLFields(reflect.TypeOf(schema.Config{}), body, visited, &missing)
	assert.Contains(t, missing, "sudo",
		"the walker must descend into nested struct types (Config → Service → Template) so a new Template field can't slip past")
}

// collectYAMLFields walks a struct type and every struct it points to
// (directly or via slice/map/pointer), and appends yaml-tagged field
// names that don't appear anywhere in the schema.md body.
func collectYAMLFields(t reflect.Type, body string, visited map[reflect.Type]bool, missing *[]string) {
	// Deref through pointer / slice / map value / array to reach a struct.
	for {
		switch t.Kind() {
		case reflect.Ptr, reflect.Slice, reflect.Array:
			t = t.Elem()
		case reflect.Map:
			t = t.Elem()
		default:
			goto done
		}
	}
done:
	if t.Kind() != reflect.Struct {
		return
	}
	if visited[t] {
		return
	}
	visited[t] = true
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("yaml")
		name := strings.Split(tag, ",")[0]
		if name != "" && name != "-" {
			if !strings.Contains(body, "`"+name+"`") {
				*missing = append(*missing, name)
			}
		}
		collectYAMLFields(f.Type, body, visited, missing)
	}
}

// ---------------------------------------------------------------------------
// Retired-term helpers
// ---------------------------------------------------------------------------

// scanForRetiredTerms returns the list of retired terms found in body
// (case-insensitive whole-word match). Helper isolated so the regex
// logic can be table-tested independent of the embedded content scan.
func scanForRetiredTerms(body string, terms []string) []string {
	var hits []string
	lower := strings.ToLower(body)
	for _, t := range terms {
		re := regexp.MustCompile(retiredTermPattern(t))
		if re.MatchString(lower) {
			hits = append(hits, t)
		}
	}
	return hits
}

// retiredTermPattern builds a match-boundary regex for a retired term.
// `\b` (a transition between a word char and a non-word char) only
// works when the term itself starts/ends on a word character — a term
// like "install:" or ">NAME" ends/starts on punctuation, and `\b` can
// never match on either side of that character (colon and backtick,
// say, are both non-word, so there's no word/non-word transition to
// anchor on). Consuming a single non-word boundary character (or the
// string edge) via a character class instead works for every term
// regardless of what it starts/ends with.
func retiredTermPattern(t string) string {
	return `(?:^|[^\w])` + regexp.QuoteMeta(strings.ToLower(t)) + `(?:$|[^\w])`
}

func TestScanForRetiredTerms_TableTests(t *testing.T) {
	terms := []string{"sbx", "allowed_domains", "wrap-fg", "kit policy", "install:", ">NAME", "Config.Install"}
	tests := []struct {
		name string
		body string
		want []string
	}{
		{
			name: "clean",
			body: "VMs are provisioned by tart and iron-proxy enforces egress.",
			want: nil,
		},
		{
			name: "catches sbx",
			body: "Run sbx exec to debug.",
			want: []string{"sbx"},
		},
		{
			name: "catches sbx in any case",
			body: "The Sbx host-global defaults",
			want: []string{"sbx"},
		},
		{
			name: "doesn't catch sbx inside another word",
			body: "Use the sbxer tool",
			want: nil,
		},
		{
			name: "catches allowed_domains key",
			body: "Add allowed_domains: [...]",
			want: []string{"allowed_domains"},
		},
		{
			name: "catches wrap-fg",
			body: "wrap-fg.sh captures stderr",
			want: []string{"wrap-fg"},
		},
		{
			name: "multiple hits reported",
			body: "sbx exec and allowed_domains config",
			want: []string{"sbx", "allowed_domains"},
		},
		{
			name: "catches multi-word kit policy",
			body: "use kit policy when restricting network",
			want: []string{"kit policy"},
		},
		{
			name: "doesn't catch when kit and policy are separated",
			body: "use kit other words policy when restricting network",
			want: nil,
		},
		{
			// Regression pin: a term ending in punctuation (":") must
			// still match when immediately followed by more punctuation
			// (a closing backtick) — plain `\b` can't anchor there since
			// neither ':' nor '`' is a word character.
			name: "catches a term ending in punctuation before more punctuation",
			body: "reference it from `install:` or `startup:`",
			want: []string{"install:"},
		},
		{
			// Regression pin: a term starting with punctuation (">")
			// must still match when preceded by punctuation.
			name: "catches a term starting with punctuation after punctuation",
			body: "a single string entry of the form `>NAME`",
			want: []string{">NAME"},
		},
		{
			// Regression pin: the term itself may carry uppercase (Go
			// type names) while the scan lowercases the body — the term
			// must be lowercased too or it can never match.
			name: "matches a mixed-case term against the lowercased body",
			body: "Config.Install used to hold the field.",
			want: []string{"Config.Install"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := scanForRetiredTerms(tc.body, terms)
			require.ElementsMatch(t, tc.want, got)
		})
	}
}

// ---------------------------------------------------------------------------
// Migration-note stripping
// ---------------------------------------------------------------------------

var migrationNoteRE = regexp.MustCompile(`(?s)<!-- migration-note-start -->.*?<!-- migration-note-end -->`)

// stripMigrationNotes removes all content between migration-note marker
// comments so the retired-term scan ignores intentional migration guidance.
func stripMigrationNotes(body string) string {
	return migrationNoteRE.ReplaceAllString(body, "")
}

func TestStripMigrationNotes_TableTests(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{
			name: "no markers — body unchanged",
			body: "Clean content with no markers.",
			want: "Clean content with no markers.",
		},
		{
			name: "markers present — content between stripped",
			body: "before\n<!-- migration-note-start -->\nallowed_domains: old key\n<!-- migration-note-end -->\nafter",
			want: "before\n\nafter",
		},
		{
			name: "opening marker without closing — NOT stripped",
			body: "before\n<!-- migration-note-start -->\nallowed_domains: old key\nafter",
			want: "before\n<!-- migration-note-start -->\nallowed_domains: old key\nafter",
		},
		{
			name: "multiple marker pairs both stripped",
			body: "a\n<!-- migration-note-start -->X<!-- migration-note-end -->\nb\n<!-- migration-note-start -->Y<!-- migration-note-end -->\nc",
			want: "a\n\nb\n\nc",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := stripMigrationNotes(tc.body)
			assert.Equal(t, tc.want, got)
		})
	}
}

// ---------------------------------------------------------------------------
// Negative retired-term scan over embedded skills
// ---------------------------------------------------------------------------

var retiredTerms = []string{
	"sbx",
	"wrap-fg", "wrap-bg",
	"install-all-ok", "startup-all-ok",
	"allowed_domains",
	"sandbox_name",
	"kit-policy", "kit policy",
	"anchor process", "anchor-alive",
	"transient egress window",
	// devm.yaml install:/startup:/scripts: fields, retired in favor of
	// the devm.sh two-file model (install()/startup() functions).
	// Backtick-wrapped so `scripts:` (the retired top-level field) can't
	// false-positive on the unrelated /opt/devm/scripts guest directory
	// (e.g. "/opt/devm/scripts:$PATH" legitimately contains "scripts:").
	"`install:`", "`startup:`", "`scripts:`", "`>NAME`",
	"commands.<name>.exec", "commands.<name>.startup",
	"Config.Install", "Config.Startup", "Config.Scripts", "Service.Exec",
	// Repos and volumes are disk images: nothing syncs them to the Mac,
	// and the guest has no Mac path to look up. Naming the removed
	// syncer is checked by internal/boundary/removed_syncer_test.go.
	"devm resolve", "synced both ways",
}

func TestNoRetiredTermsInSkills(t *testing.T) {
	skills, err := List()
	require.NoError(t, err)
	for _, s := range skills {
		body := stripMigrationNotes(s.Body)
		hits := scanForRetiredTerms(body, retiredTerms)
		assert.Empty(t, hits,
			"skill %q contains retired terms %v outside migration-note markers — these belong only in docs/superpowers/, not the embedded skill set",
			s.Name, hits)
	}
}

// ---------------------------------------------------------------------------
// Positive new-architecture floor
// ---------------------------------------------------------------------------

func TestNewArchitectureMentioned(t *testing.T) {
	requiredAny := []string{"tart", "iron-proxy", "daemon", "provision"}
	skills, err := List()
	require.NoError(t, err)
	var combined strings.Builder
	for _, s := range skills {
		combined.WriteString(strings.ToLower(s.Body))
		combined.WriteString("\n")
	}
	body := combined.String()
	for _, term := range requiredAny {
		assert.Contains(t, body, strings.ToLower(term),
			"no embedded skill mentions %q; the new architecture must be taught somewhere",
			term)
	}
}

// TestSchemaSkillStatesDevmsDefaultMemoryAndCPU locks schema.md's
// defaults for an unset `memory:` and `cpu:` to the constants a start
// applies.
func TestSchemaSkillStatesDevmsDefaultMemoryAndCPU(t *testing.T) {
	s, err := Get("schema")
	require.NoError(t, err)
	assert.Contains(t, s.Body, fmt.Sprintf("Unset is devm's default: %d MB", schema.DefaultMemoryMB))
	assert.Contains(t, s.Body, fmt.Sprintf("Unset is devm's default: %d CPUs", schema.DefaultCPU))
}
