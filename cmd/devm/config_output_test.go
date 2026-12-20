package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mdubb86/devm/internal/approve"
	"github.com/mdubb86/devm/internal/client"
	"github.com/mdubb86/devm/internal/gittest"
	"github.com/mdubb86/devm/internal/identity"
)

// configFiles are a project folder's devm.yaml, devm.me.yaml, devm.sh
// and devm.me.sh; nil is a file that does not exist.
type configFiles struct{ devmYAML, meYAML, devmSH, meSH *string }

func str(s string) *string { return &s }

func bytesOf(s *string) []byte {
	if s == nil {
		return nil
	}
	return []byte(*s)
}

// writeConfigFiles writes files into dir, removing the ones files does
// not have.
func writeConfigFiles(t *testing.T, dir string, files configFiles) {
	t.Helper()
	for name, body := range map[string]*string{"devm.yaml": files.devmYAML, "devm.me.yaml": files.meYAML, "devm.sh": files.devmSH, "devm.me.sh": files.meSH} {
		path := filepath.Join(dir, name)
		if body == nil {
			require.NoError(t, os.RemoveAll(path))
			continue
		}
		require.NoError(t, os.WriteFile(path, []byte(*body), 0o644))
	}
}

// goldenApproval is an approve run on project p: what was approved
// (nil: nothing yet) with the origin approved with it, the folder's
// files and its origin URL (nil: not a checkout), and the answer given.
type goldenApproval struct {
	approved       *configFiles
	approvedOrigin *string
	current        configFiles
	origin         *string
	answer         string
}

// originYAML declares a repo with no url:, which clones from the
// folder's origin, so approve reviews the origin.
const originYAML = "project:\n  name: p\nrepos:\n  main:\n    secret: gh\n"

// goldenApprovals are approve runs; testdata/approve/ pins what
// `devm approve` prints for each.
var goldenApprovals = map[string]goldenApproval{
	"diff": {
		approved: &configFiles{
			devmYAML: str("project:\n  name: p\nenv:\n  FOO: old\n"),
			devmSH:   str("build() {\n  make\n}\n"),
			meSH:     str("hello() { :; }\n"),
		},
		current: configFiles{
			devmYAML: str("project:\n  name: p\nenv:\n  FOO: new\n  BAR: \"café\"\n"),
			meYAML:   str(""),
			devmSH:   str("build() {\n\tmake \n  echo PAYLOAD # \r\x1b[2K+  # fetch\n}\nx=‮1"),
		},
		answer: "n\n",
	},
	"first": {
		current: configFiles{
			devmYAML: str("project:\n  name: p\nnetwork:\n  allow:\n    - example.com\n"),
			devmSH:   str("install() {\n  curl example.com\n}\n"),
		},
		answer: "y\n",
	},
	"unparseable": {
		current: configFiles{devmYAML: str("project:\n  name: p\nmemory: [\n")},
		answer:  "y\n",
	},
	"origin": {
		approved:       &configFiles{devmYAML: str(originYAML)},
		approvedOrigin: str("https://github.com/acme/old.git"),
		current:        configFiles{devmYAML: str(originYAML)},
		origin:         str("https://g\u0456thub.com/acme/new.git"),
		answer:         "n\n",
	},
	"approved-empty": {
		approved: &configFiles{devmYAML: str("project:\n  name: p\n"), devmSH: str("")},
		current:  configFiles{devmYAML: str("project:\n  name: p\n"), devmSH: str("x() { :; }\n")},
		answer:   "n\n",
	},
	"unchanged": {
		approved: &configFiles{devmYAML: str("project:\n  name: p\n")},
		current:  configFiles{devmYAML: str("project:\n  name: p\n")},
	},
}

// runApproveGolden runs `devm approve` for project p in a fresh folder
// against a daemon that serves the real approve routes, and returns
// what it printed and its error, the folder's path shown as <cwd>.
func runApproveGolden(t *testing.T, tc goldenApproval) (string, error) {
	t.Helper()
	startApproveStatusDaemon(t)
	macCwd := t.TempDir()
	writeConfigFiles(t, macCwd, tc.current)
	if tc.origin != nil {
		gittest.Isolate(t)
		gittest.Run(t, macCwd, "init", "-q")
		gittest.Run(t, macCwd, "remote", "add", "origin", *tc.origin)
	}
	if approved := tc.approved; approved != nil {
		require.NoError(t, approve.NewStore(identity.Prod).Write("p",
			bytesOf(approved.devmYAML), bytesOf(approved.meYAML), bytesOf(approved.devmSH), bytesOf(approved.meSH), tc.approvedOrigin, "user"))
	}
	var stdout, stderr bytes.Buffer
	err := runApprove(context.Background(), approveOpts{
		client:    client.New(identity.Prod),
		projectID: "p",
		cwd:       macCwd,
		stdin:     strings.NewReader(tc.answer),
		stdout:    &stdout,
		stderr:    &stderr,
		isTTY:     ttyYes,
	})
	if err != nil {
		err = errors.New(strings.ReplaceAll(err.Error(), macCwd, "<cwd>"))
	}
	return strings.ReplaceAll(stdout.String(), macCwd, "<cwd>"), err
}

// outputWithError is what a command printed, followed by the error it
// returned, as a golden file records them.
func outputWithError(out string, err error) string {
	if err == nil {
		return out + "-- no error\n"
	}
	return out + "-- error\n" + err.Error() + "\n"
}

// `devm approve` prints, byte for byte, what it printed before the
// daemon rendered the review.
func TestApproveCLI_OutputUnchanged(t *testing.T) {
	for name, tc := range goldenApprovals {
		t.Run(name, func(t *testing.T) {
			out, err := runApproveGolden(t, tc)
			assertGolden(t, outputWithError(out, err), "approve", name+".txt")
		})
	}
}

// goldenValidations are devm.yaml files; testdata/validate/ pins what
// `devm validate` prints for each.
var goldenValidations = map[string]string{
	"ok":       "project:\n  name: p\nservices:\n  web:\n    port: 8080\n    hostname: web.p.test\n  api:\n    port: 9090\n",
	"unknown":  "project:\n  name: p\nnot_a_real_field: nope\n",
	"reserved": "project:\n  name: p\nservices:\n  web:\n    port: 8080\n    hostname: files.p." + identity.Prod.TLD + "\n",
}

// `devm validate` prints, byte for byte, what it printed before the
// daemon validated devm.yaml.
func TestValidateCLI_OutputUnchanged(t *testing.T) {
	for name, devmYAML := range goldenValidations {
		t.Run(name, func(t *testing.T) {
			startResolveDaemon(t)
			macCwd := t.TempDir()
			writeConfigFiles(t, macCwd, configFiles{devmYAML: str(devmYAML)})
			stubResolveProjectFn(t, "p", macCwd)
			validateCmd.SetContext(context.Background())
			var err error
			out := captureStdout(t, func() { err = validateCmd.RunE(validateCmd, nil) })
			got := outputWithError(out, err)
			got = strings.ReplaceAll(got, macCwd, "<cwd>")
			assertGolden(t, got, "validate", name+".txt")
		})
	}
}
