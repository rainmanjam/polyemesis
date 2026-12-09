package testenv

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A `run:` BLOCK CANNOT READ $? AFTER A FAILED ASSIGNMENT.
//
// GitHub runs a `run:` block as `bash -e {0}` by default and as
// `bash --noprofile --norc -eo pipefail {0}` under `shell: bash`, so errexit is
// on before the block's first line, and a `set -uo pipefail` inside the block
// does not turn it off. Under errexit,
//
//	out=$(osv-scanner ...); rc=$?
//
// never reaches `rc=$?` when the command fails: an assignment's status is its
// command substitution's, and the shell exits there. Whatever the block meant
// to do with a failure -- print the output, name the advisories, explain the
// error -- is skipped, and the job fails with a bare exit code.
//
// That is what the npm-audit jobs did from 2026-12-01: osv-scanner found
// GHSA-37g9-w4hg-h9qr (ws) and exited 1, and the step printed nothing at all,
// not the advisory table its own error message said was "listed above".
// Reproduced under `bash -e` against the positive-control lockfile in
// security.yml: zero lines of output, exit 1.
//
// The form that works: `rc=0; out=$(cmd) || rc=$?`. The `||` makes the failure
// part of a list errexit ignores, and rc keeps the command's own status.
var assignThenStatus = regexp.MustCompile(`(?m)^[^#\n]*\b[A-Za-z_][A-Za-z0-9_]*=\$\([^\n]*\)[ \t]*(?:;[ \t]*|\n[ \t]*)[A-Za-z_][A-Za-z0-9_]*=\$\?`)

func TestNoRunBlockReadsStatusAfterAFailedAssignment(t *testing.T) {
	dir := filepath.Join(repoRootFromTest(t), ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !(strings.HasSuffix(e.Name(), ".yml") || strings.HasSuffix(e.Name(), ".yaml")) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatalf("reading %s: %v", e.Name(), err)
		}
		var wf lintWorkflow
		if err := yaml.Unmarshal(b, &wf); err != nil {
			t.Fatalf("parsing %s: %v", e.Name(), err)
		}
		for jobID, job := range wf.Jobs {
			for _, step := range job.Steps {
				if step.Run == "" || strings.Contains(step.Shell, "pwsh") || strings.Contains(step.Shell, "powershell") {
					continue
				}
				checked++
				for _, m := range assignThenStatus.FindAllString(step.Run, -1) {
					t.Errorf("%s job %q step %q reads $? after an assignment, which errexit never lets it reach:\n  %s\nwrite it as: rc=0; out=$(...) || rc=$?",
						e.Name(), jobID, step.Name, strings.TrimSpace(m))
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no run: blocks were read; the walk over .github/workflows found nothing to check")
	}
}

// The pattern above has to catch the form that broke, and leave the fix alone.
func TestAssignThenStatusPatternCatchesTheBrokenFormOnly(t *testing.T) {
	broken := []string{
		`out=$(osv-scanner scan source --lockfile x 2>&1); rc=$?`,
		"out=$(make build 2>&1)\nstatus=$?",
		`  v=$(cmd);rc=$?`,
	}
	for _, s := range broken {
		if !assignThenStatus.MatchString(s) {
			t.Errorf("pattern missed the broken form: %q", s)
		}
	}
	fine := []string{
		"rc=0\nout=$(osv-scanner scan source --lockfile x 2>&1) || rc=$?",
		`cmd; rc=$?`,
		`# out=$(cmd); rc=$? was the old form`,
	}
	for _, s := range fine {
		if assignThenStatus.MatchString(s) {
			t.Errorf("pattern flagged a form errexit does not break: %q", s)
		}
	}
}
