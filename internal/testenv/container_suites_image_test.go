package testenv

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// A PULL REQUEST THAT CHANGES THE IMAGE GETS THE SUITES THAT BUILD IT.
//
// ci.yml's container-suites job picks which image-building acceptance suites
// a pull request gets. #1174 moved the Dockerfile's FFmpeg pin after Alpine
// 3.24 dropped the pinned package and the scheduled release build failed; that
// PR got the browser suite only, so no check built the image it changed. This
// runs the job's own script, with `git diff` replaced by a fixed file list, and
// asserts what each list selects.
func TestContainerSuitesRunWhenThePRChangesTheImage(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not on PATH; the selector is a bash script that uses jq", tool)
		}
	}
	b, err := os.ReadFile(filepath.Join(repoRootFromTest(t), ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]struct {
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &wf); err != nil {
		t.Fatal(err)
	}
	var script string
	for _, s := range wf.Jobs["container-suites"].Steps {
		if strings.Contains(s.Run, "emit()") {
			script = s.Run
		}
	}
	const diff = `CHANGED="$(git diff --name-only "$BASE_SHA" "$HEAD_SHA")"`
	if !strings.Contains(script, diff) {
		t.Fatalf("container-suites no longer has a step with emit() reading %s; update this test with the job", diff)
	}
	script = strings.Replace(script, diff, `CHANGED="$TEST_CHANGED"`, 1)

	const full = `["acceptance-docker","acceptance-multisource","acceptance-browser"]`
	cases := []struct {
		changed, want string
	}{
		{"Dockerfile\nCHANGELOG.md", full},
		{".dockerignore", full},
		{"docker-compose.yml", full},
		{"scripts/acceptance-docker.sh", full},
		{"ui/src/App.tsx", `["acceptance-browser"]`},
		{"Dockerfile.cuda", `[]`},
		{"internal/engine/destinations.go", `[]`},
	}
	for _, c := range cases {
		out := filepath.Join(t.TempDir(), "out")
		cmd := exec.Command("bash", "-e", "-c", script)
		cmd.Env = append(os.Environ(),
			"EVENT=pull_request", "REF=refs/pull/1/merge", "BASE_SHA=a", "HEAD_SHA=b",
			"TEST_CHANGED="+c.changed, "GITHUB_OUTPUT="+out)
		if msg, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("selector failed for %q: %v\n%s", c.changed, err, msg)
		}
		got, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(got), "suites="+c.want+"\n") {
			t.Errorf("a PR changing %q selected\n%s\nwant suites=%s", strings.ReplaceAll(c.changed, "\n", ", "), got, c.want)
		}
	}
}
