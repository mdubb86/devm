package schema

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// reservedEnvKeys are keys devm injects into cfg.Env after expansion.
// Users may not set them in env: or any services[*].env: block.
var reservedEnvKeys = map[string]struct{}{
	"WORKSPACE": {},
	"DEVM_SIDE": {},
}

// checkEnvKey refuses an env key, found in the block where names, that
// is not a shell variable name: `devm run` and the guest write each key
// into an export line, and service units into Environment=. A key devm
// sets itself is refused too.
func checkEnvKey(where, k string) error {
	if !envKeyPattern.MatchString(k) {
		return fmt.Errorf("%s: %q is not a valid variable name: use letters, digits and _, not starting with a digit", where, k)
	}
	if _, ok := reservedEnvKeys[k]; ok {
		return fmt.Errorf("%s.%s is reserved by devm. Remove this key.", where, k)
	}
	return nil
}

// envKeyPattern is a shell variable name.
var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// sortedKeys lists m's keys sorted, so the first bad key or service
// reported does not change from run to run.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ResolveEnv validates the env maps, expands devm-owned variables in
// values, and injects the system-vars set (WORKSPACE, DEVM_SIDE).
// It mutates cfg in place. On error, cfg is left untouched (no injection).
//
//   - Substitutes $WORKSPACE and ${WORKSPACE} → repoRoot in every value
//     under cfg.Env and cfg.Services[*].Env.
//   - $$ → literal $.
//   - Any other $VAR or ${VAR} reference is an error.
//   - Any key that is not a shell variable name, or is reserved
//     (WORKSPACE, DEVM_SIDE), in cfg.Env or any service env is an error.
func ResolveEnv(cfg *Config, repoRoot string) error {
	// Pre-validate keys before mutation.
	for _, k := range sortedKeys(cfg.Env) {
		if err := checkEnvKey("env", k); err != nil {
			return err
		}
	}
	for _, svcName := range sortedKeys(cfg.Services.Entries) {
		for _, k := range sortedKeys(cfg.Services.Entries[svcName].Env) {
			if err := checkEnvKey("services."+svcName+".env", k); err != nil {
				return err
			}
		}
	}

	// Validate + expand cfg.Path into a side buffer.
	resolvedPath := make([]string, 0, len(cfg.Path))
	for i, p := range cfg.Path {
		out, err := expandWorkspace(p, repoRoot)
		if err != nil {
			return fmt.Errorf("path[%d]: %w", i, err)
		}
		if out == "" {
			return fmt.Errorf("path[%d]: empty entry not allowed", i)
		}
		if strings.HasPrefix(out, "~") {
			return fmt.Errorf("path[%d] %q: leading ~ not supported; use $WORKSPACE or an absolute path", i, p)
		}
		if !strings.HasPrefix(out, "/") {
			return fmt.Errorf("path[%d] %q: must be absolute (start with / or $WORKSPACE)", i, p)
		}
		resolvedPath = append(resolvedPath, out)
	}

	// Expand into a side buffer; only commit if all succeed.
	// Secrets are passed through as-is; only literals are expanded.
	resolved := make(map[string]EnvValue, len(cfg.Env)+2)
	for k, v := range cfg.Env {
		if v.IsSecret() {
			resolved[k] = v
			continue
		}
		out, err := expandWorkspace(v.Literal, repoRoot)
		if err != nil {
			return fmt.Errorf("env.%s: %w", k, err)
		}
		resolved[k] = EnvValue{Literal: out}
	}
	type svcEdit struct {
		name string
		env  map[string]EnvValue
	}
	svcEdits := make([]svcEdit, 0, cfg.Services.Len())
	svcNames := make([]string, 0, cfg.Services.Len())
	for n := range cfg.Services.Entries {
		svcNames = append(svcNames, n)
	}
	sort.Strings(svcNames)
	for _, svcName := range svcNames {
		svc := cfg.Services.Entries[svcName]
		if len(svc.Env) == 0 {
			continue
		}
		expanded := make(map[string]EnvValue, len(svc.Env))
		for k, v := range svc.Env {
			if v.IsSecret() {
				expanded[k] = v
				continue
			}
			out, err := expandWorkspace(v.Literal, repoRoot)
			if err != nil {
				return fmt.Errorf("services.%s.env.%s: %w", svcName, k, err)
			}
			expanded[k] = EnvValue{Literal: out}
		}
		svcEdits = append(svcEdits, svcEdit{name: svcName, env: expanded})
	}

	// Commit phase: no more failures possible.
	resolved["WORKSPACE"] = EnvValue{Literal: repoRoot}
	resolved["DEVM_SIDE"] = EnvValue{Literal: "guest"}
	cfg.Env = resolved
	cfg.Path = resolvedPath
	for _, e := range svcEdits {
		svc := cfg.Services.Entries[e.name]
		svc.Env = e.env
		cfg.Services.Entries[e.name] = svc
	}
	return nil
}

// expandWorkspace performs devm's tiny variable-expansion pass:
//   - $WORKSPACE and ${WORKSPACE} → repoRoot
//   - $$ → literal $
//   - any other $VAR or ${VAR} reference → error
//
// Identifiers follow shell convention: [A-Za-z_][A-Za-z0-9_]*.
func expandWorkspace(v, repoRoot string) (string, error) {
	var out strings.Builder
	out.Grow(len(v))
	i := 0
	for i < len(v) {
		c := v[i]
		if c != '$' {
			out.WriteByte(c)
			i++
			continue
		}
		// At '$'. Peek next.
		if i+1 >= len(v) {
			return "", fmt.Errorf("trailing $ in value %q (use $$ for a literal $)", v)
		}
		next := v[i+1]
		switch {
		case next == '$':
			out.WriteByte('$')
			i += 2
		case next == '{':
			end := strings.IndexByte(v[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("unterminated ${ in value %q", v)
			}
			name := v[i+2 : i+2+end]
			if name == "WORKSPACE" {
				out.WriteString(repoRoot)
			} else {
				return "", fmt.Errorf("references unknown variable $%s. devm only expands $WORKSPACE.", name)
			}
			i += 2 + end + 1
		case isIdentStart(next):
			j := i + 1
			for j < len(v) && isIdentCont(v[j]) {
				j++
			}
			name := v[i+1 : j]
			if name == "WORKSPACE" {
				out.WriteString(repoRoot)
			} else {
				return "", fmt.Errorf("references unknown variable $%s. devm only expands $WORKSPACE.", name)
			}
			i = j
		default:
			return "", fmt.Errorf("unexpected character after $ in value %q (use $$ for a literal $)", v)
		}
	}
	return out.String(), nil
}

func isIdentStart(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func isIdentCont(b byte) bool {
	return isIdentStart(b) || (b >= '0' && b <= '9')
}
