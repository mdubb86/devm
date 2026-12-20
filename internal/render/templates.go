// Package render — template renderer for services.<name>.templates.
// Produces self-contained bash installer scripts (one per template)
// that write the rendered content into the sandbox at the configured
// output path. See internal design notes.
package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mdubb86/devm/internal/schema"
	"github.com/mdubb86/devm/internal/shellquote"
)

// TemplateData is the data context exposed to user templates.
type TemplateData struct {
	Project ProjectData
	Service map[string]ServiceData
	Env     map[string]string
}

// ProjectData mirrors schema.Project fields useful to templates.
type ProjectData struct {
	Name string
}

// ServiceData mirrors schema.Service fields useful to templates plus
// the computed HostPort = Port (Tart VMs have their own IP; canonical
// port == host-visible port on the VM's IP).
type ServiceData struct {
	Port     int
	HostPort int
	Hostname string
	Env      map[string]string
}

// RenderTemplates renders every services.*.templates entry into a map
// of absolute installer-script paths under
// <daemonRuntimeDir>/templates/<projectID>/ to their shell-script
// contents. The map keys are an internal namespace for deterministic,
// collision-free keying — nothing writes them to that path today, only
// their content and basename are consumed. Template sources are read
// from repoRoot, the project's Mac-side directory.
//
// A source that is one of the four config files the guest syncs
// (devm.yaml, devm.me.yaml, devm.sh, devm.me.sh) is read from cfg.Files,
// the bytes cfg was parsed from, and never from repoRoot; see
// templateSource. A template that calls itself is refused.
//
// Empty result on no templates. Errors on: missing source file, source
// outside repoRoot, undefined template variable, parse errors.
func RenderTemplates(cfg schema.Config, repoRoot, daemonRuntimeDir, projectID string) (map[string]string, error) {
	out := map[string]string{}
	if cfg.Services.Len() == 0 {
		return out, nil
	}
	data := buildTemplateData(cfg)
	dir := filepath.Join(daemonRuntimeDir, "templates", projectID)

	// Deterministic order: services alphabetically, templates in
	// declaration order. The NN index ensures stable glob iteration.
	svcNames := make([]string, 0, cfg.Services.Len())
	for n := range cfg.Services.Entries {
		svcNames = append(svcNames, n)
	}
	sort.Strings(svcNames)

	idx := 0
	for _, svc := range svcNames {
		for _, tmpl := range cfg.Services.Entries[svc].Templates {
			rendered, err := renderOne(repoRoot, cfg.Files, svc, tmpl, data)
			if err != nil {
				return nil, err
			}
			scriptBody := installerScript(tmpl.Output, rendered, tmpl.Sudo)
			base := filepath.Base(tmpl.Output)
			name := fmt.Sprintf("%02d-%s-%s.sh", idx, svc, base)
			out[filepath.Join(dir, name)] = scriptBody
			idx++
		}
	}
	return out, nil
}

// RenderTemplatesByBasename renders cfg's templates like RenderTemplates
// but keys the result by basename (e.g. "00-web-nginx.conf.sh") instead of
// full path. This is the keying reconcile.ComputeTemplateChanges expects
// for its last-applied baseline (host.StateSnapshot.TemplateContents),
// since that baseline is persisted independently of any particular
// project's rendering location.
func RenderTemplatesByBasename(cfg schema.Config, repoRoot, daemonRuntimeDir, projectID string) (map[string]string, error) {
	rendered, err := RenderTemplates(cfg, repoRoot, daemonRuntimeDir, projectID)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rendered))
	for path, content := range rendered {
		out[filepath.Base(path)] = content
	}
	return out, nil
}

func buildTemplateData(cfg schema.Config) TemplateData {
	svcData := make(map[string]ServiceData, cfg.Services.Len())
	for name, s := range cfg.Services.Entries {
		hostPort := s.Port // Tart VMs have their own IP; canonical == host-visible
		env := make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			env[k] = v.Render()
		}
		svcData[name] = ServiceData{
			Port:     s.Port,
			HostPort: hostPort,
			Hostname: s.Hostname,
			Env:      env,
		}
	}
	pEnv := make(map[string]string, len(cfg.Env))
	for k, v := range cfg.Env {
		pEnv[k] = v.Render()
	}
	return TemplateData{
		Project: ProjectData{
			Name: cfg.Project.Name,
		},
		Service: svcData,
		Env:     pEnv,
	}
}

func renderOne(repoRoot string, files schema.ConfigFiles, svc string, tmpl schema.Template, data TemplateData) (string, error) {
	raw, err := templateSource(repoRoot, files, tmpl)
	if err != nil {
		return "", fmt.Errorf("template %s/%s: %w", svc, tmpl.Output, err)
	}
	if len(raw) == 0 {
		return "", fmt.Errorf("template %s/%s: source %q is empty", svc, tmpl.Output, tmpl.Source)
	}
	rendered, err := execute(tmpl.Source, string(raw), data)
	if err != nil {
		return "", fmt.Errorf("template %s/%s: %w", svc, tmpl.Output, err)
	}
	return rendered, nil
}

// SyncedConfigFiles are the names the config sync carries between the
// project folder and the guest (the host's configSyncIgnores is built
// from this list). Its negations match at any depth, so the guest can
// write a file with one of these names anywhere in the folder.
var SyncedConfigFiles = []string{"devm.yaml", "devm.me.yaml", "devm.sh", "devm.me.sh"}

// approvedBytes is files' copy of the synced config file name.
func approvedBytes(files schema.ConfigFiles, name string) []byte {
	switch name {
	case "devm.yaml":
		return files.DevmYAML
	case "devm.me.yaml":
		return files.MeYAML
	case "devm.sh":
		return files.DevmSH
	default:
		return files.DevmMeSH
	}
}

// templateSource reads tmpl's source from repoRoot, refusing a path
// that resolves outside it. A source that is (or links to) one of the
// four top-level config files comes from files instead: the guest can
// rewrite the working copy after the approval. One with a synced name
// below the top level is refused, since the guest can write it and no
// approval covers it. Names compare without case, as the Mac's
// filesystem does.
func templateSource(repoRoot string, files schema.ConfigFiles, tmpl schema.Template) ([]byte, error) {
	srcAbs := filepath.Join(repoRoot, tmpl.Source)
	cleaned, err := filepath.Abs(srcAbs)
	if err != nil {
		return nil, fmt.Errorf("abs(%s): %w", srcAbs, err)
	}
	rootAbs, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("abs(repoRoot): %w", err)
	}
	// Resolve symlinks on BOTH sides so the containment check is on
	// the real filesystem path. filepath.Abs alone won't catch a
	// symlink at the source whose target lives outside the project
	// (or a project root that is itself a symlink, like /tmp on macOS).
	resolvedRoot, err := filepath.EvalSymlinks(rootAbs)
	if err != nil {
		return nil, fmt.Errorf("eval symlinks for repoRoot %q: %w", repoRoot, err)
	}
	if name, ok := syncedName(rootAbs, cleaned); ok {
		return approvedSource(files, tmpl.Source, name)
	}
	resolvedSrc, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return nil, fmt.Errorf("source %q: %w", tmpl.Source, err)
	}
	if !strings.HasPrefix(resolvedSrc, resolvedRoot+string(filepath.Separator)) && resolvedSrc != resolvedRoot {
		return nil, fmt.Errorf("source %q resolves outside project root", tmpl.Source)
	}
	if name, ok := syncedName(resolvedRoot, resolvedSrc); ok {
		return approvedSource(files, tmpl.Source, name)
	}
	raw, err := os.ReadFile(resolvedSrc)
	if err != nil {
		return nil, fmt.Errorf("read source %q: %w", tmpl.Source, err)
	}
	return raw, nil
}

// syncedName reports whether path, under root, has a synced config
// file's name, and which; name is "" for one below the top level.
func syncedName(root, path string) (name string, ok bool) {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return "", false
	}
	base := filepath.Base(rel)
	for _, n := range SyncedConfigFiles {
		if strings.EqualFold(base, n) {
			if rel == base {
				return n, true
			}
			return "", true
		}
	}
	return "", false
}

// approvedSource is the approved bytes of synced config file name, for
// a template whose source names it; name "" is a nested one.
func approvedSource(files schema.ConfigFiles, source, name string) ([]byte, error) {
	if name == "" {
		return nil, fmt.Errorf("source %q has the name of a config file the guest syncs, below the top level, so the guest can write it and no approval covers it", source)
	}
	raw := approvedBytes(files, name)
	if raw == nil {
		return nil, fmt.Errorf("source %q is %s, which is not in the approved config", source, name)
	}
	return raw, nil
}

// installerScript builds the per-template bash installer. The heredoc
// delimiter is derived from sha256(content)[:12], salted with a counter
// so we can re-hash if the unlikely event a content line collides with
// the chosen delimiter occurs.
//
// When useSudo is false (the schema default), the installer stages TMP in
// $(dirname DEST) and mv's it into place as the guest user. A failed write
// (DEST is under /etc, /usr, …) bubbles up as a cold-start error so the
// user is told to add `sudo: true` to the template.
//
// When useSudo is true, the installer stages TMP in /tmp (world-writable),
// then `sudo install -m 0644 "$TMP" "$DEST"` lands it root-owned.
func installerScript(dest, content string, useSudo bool) string {
	delim := heredocDelimiter(content, 0)
	for salt := 1; lineMatches(content, delim); salt++ {
		delim = heredocDelimiter(content, salt)
	}
	var b strings.Builder
	b.WriteString("#!/usr/bin/env bash\n")
	b.WriteString("# Generated by devm. DO NOT EDIT.\n")
	b.WriteString(fmt.Sprintf("# template -> %s (sudo=%v)\n", dest, useSudo))
	b.WriteString("set -euo pipefail\n")
	b.WriteString(fmt.Sprintf("DEST=%s\n", shellquote.Quote(dest)))
	if useSudo {
		b.WriteString("TMP=\"$(mktemp)\"\n")
		b.WriteString("trap 'rm -f \"$TMP\"' EXIT\n")
	} else {
		b.WriteString("TMP=\"${DEST}.devm-install-tmp.$$\"\n")
		b.WriteString("mkdir -p \"$(dirname \"$DEST\")\"\n")
	}
	b.WriteString(fmt.Sprintf("cat > \"$TMP\" <<'%s'\n", delim))
	b.WriteString(content)
	if !strings.HasSuffix(content, "\n") {
		b.WriteString("\n")
	}
	b.WriteString(delim)
	b.WriteString("\n")
	if useSudo {
		// install(1) copies TMP to DEST atomically, sets mode + owner.
		// Root ownership matches what /etc/… config files expect.
		b.WriteString("sudo install -m 0644 -o root -g root \"$TMP\" \"$DEST\"\n")
	} else {
		b.WriteString("chmod 0644 \"$TMP\"\n")
		b.WriteString("mv \"$TMP\" \"$DEST\"\n")
	}
	return b.String()
}

func heredocDelimiter(content string, salt int) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%d:%s", salt, content)))
	return "DEVM_TPL_" + hex.EncodeToString(h[:6])
}

// lineMatches reports whether `content` contains `delim` as a complete
// line (the only thing on a line). If so, that delimiter would terminate
// the heredoc prematurely.
func lineMatches(content, delim string) bool {
	for _, line := range strings.Split(content, "\n") {
		if line == delim {
			return true
		}
	}
	return false
}
