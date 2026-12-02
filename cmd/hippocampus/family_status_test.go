package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// familyStatusHarness runs scripts/family-status.py with its one network function replaced by a
// lookup in the responses on stdin, so a test states what GitHub would say and reads the verdict.
// An unstated path is a 404, which the script allows for or fails on exactly as it would live.
const familyStatusHarness = `
import importlib.util, json, sys

responses = json.load(sys.stdin)
spec = importlib.util.spec_from_file_location("family_status", sys.argv[1])
script = importlib.util.module_from_spec(spec)
spec.loader.exec_module(script)

def api(path, token, allow_missing=False):
    if path not in responses and not allow_missing:
        script.fail("no response for " + path)

    return responses.get(path)

script.api = api
sys.argv = sys.argv[1:]
sys.exit(script.main())
`

// familyRepo is what GitHub holds for one repository in a family status test.
type familyRepo struct {
	name    string
	release string
	changed []string

	// files is the content of each file, keyed by path and ref: "go.mod@main".
	files map[string]string
}

// runFamilyStatus runs the script's --check for one repository against a hub at hubTag, and returns
// its exit code and output.
func runFamilyStatus(t *testing.T, hubTag string, repo familyRepo) (int, string) {
	t.Helper()

	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not on the PATH")
	}

	root := "repos/fastbean-au/" + repo.name
	changed := []map[string]string{}

	for _, v := range repo.changed {
		changed = append(changed, map[string]string{"filename": v})
	}

	responses := map[string]any{
		"repos/fastbean-au/hippocampus/releases/latest": map[string]any{"tag_name": hubTag},
		root + "/releases/latest":                       map[string]any{"tag_name": repo.release},
		root + "/compare/" + repo.release + "...main": map[string]any{
			"ahead_by":      1,
			"total_commits": 1,
			"commits":       []any{map[string]any{"commit": map[string]any{"message": "A bump"}}},
			"files":         changed,
		},

		// Nothing any satellite consumes moved between the two service releases.
		"repos/fastbean-au/hippocampus/compare/v0.55.0...v0.55.1": map[string]any{
			"files": []any{map[string]any{"filename": "db/dialect.go"}},
		},
	}

	for k, v := range repo.files {
		path, ref, _ := strings.Cut(k, "@")

		responses[root+"/contents/"+path+"?ref="+ref] = map[string]any{
			"content": base64.StdEncoding.EncodeToString([]byte(v)),
		}
	}

	stdin, err := json.Marshal(responses)
	if err != nil {
		t.Fatalf("encode responses: %s", err)
	}

	cmd := exec.Command("python3", "-B", "-c", familyStatusHarness, familyStatusScriptPath, "--check", repo.name)
	cmd.Env = append(os.Environ(), "PYTHONIOENCODING=utf-8")
	cmd.Stdin = strings.NewReader(string(stdin))

	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError

	switch {

	case err == nil:
		return 0, string(out)

	case errors.As(err, &exit):
		return exit.ExitCode(), string(out)

	}

	t.Fatalf("family-status.py did not run: %s\n%s", err, out)

	return 0, ""
}

// TestFamilyStatusJudgesThePluginByWhatItBundles: a package.json change used to count as work to
// release whenever the plugin had any runtime dependency at all, so a bump of @types/node, which
// leaves main.js byte-identical, held the standing issue open (#130). What is bundled is the
// lockfile's packages that are not development-only, and that is what has to have changed.
func TestFamilyStatusJudgesThePluginByWhatItBundles(t *testing.T) {
	const (
		manifest = `{"devDependencies": {"@types/node": "^26.6.10"}, "dependencies": {"hippocampus-client": "x"}}`

		released = `{"packages": {"": {"version": "0.4.0"},
			"node_modules/hippocampus-client": {"version": "0.55.0"},
			"node_modules/@bufbuild/protobuf": {"version": "2.17.0"},
			"node_modules/@types/node": {"version": "26.6.6", "dev": true}}}`
	)

	tests := []struct {
		name     string
		released string
		main     string
		changed  []string
		want     int
	}{
		{
			name:     "a development dependency ships nothing",
			released: released,
			main:     strings.Replace(released, "26.6.6", "26.6.10", 1),
			changed:  []string{"package.json", "package-lock.json"},
			want:     0,
		},
		{
			name:     "a runtime dependency ships",
			released: released,
			main:     strings.Replace(released, "0.55.0", "0.56.0", 1),
			changed:  []string{"package.json", "package-lock.json"},
			want:     1,
		},
		{
			name:     "a transitive runtime dependency ships, with package.json untouched",
			released: released,
			main:     strings.Replace(released, "2.17.0", "2.18.0", 1),
			changed:  []string{"package-lock.json"},
			want:     1,
		},
		{
			name:     "a removed runtime dependency ships",
			released: released,
			main:     strings.Replace(released, `"node_modules/@bufbuild/protobuf": {"version": "2.17.0"},`, "", 1),
			changed:  []string{"package-lock.json"},
			want:     1,
		},
		{
			name:     "source ships, whatever the lockfile says",
			released: released,
			main:     released,
			changed:  []string{"src/client.ts"},
			want:     1,
		},
		{
			name:     "an unreadable lockfile is reported",
			released: released,
			main:     "not json",
			changed:  []string{"package-lock.json"},
			want:     1,
		},
		{
			name:     "a lockfile with no packages is reported",
			released: `{"lockfileVersion": 1}`,
			main:     `{"lockfileVersion": 1}`,
			changed:  []string{"package-lock.json"},
			want:     1,
		},
		{
			name:     "a missing lockfile is reported",
			released: "",
			main:     released,
			changed:  []string{"package-lock.json"},
			want:     1,
		},
	}

	for _, v := range tests {
		t.Run(v.name, func(t *testing.T) {
			files := map[string]string{
				"contract/SERVICE_VERSION@main":  "v0.55.0\n",
				"contract/SERVICE_VERSION@0.4.0": "v0.55.0\n",
				"package.json@main":              manifest,
				"package-lock.json@main":         v.main,
			}

			if v.released != "" {
				files["package-lock.json@0.4.0"] = v.released
			}

			code, out := runFamilyStatus(t, "v0.55.0", familyRepo{
				name:    "hippocampus-obsidian",
				release: "0.4.0",
				changed: v.changed,
				files:   files,
			})

			if code != v.want {
				t.Errorf("exit %d, want %d\n%s", code, v.want, out)
			}
		})
	}
}

// TestFamilyStatusDoesNotBlameReleaseOnBump: a satellite whose tag follows the service's cannot
// release a commit that leaves the pin alone, because the tag its release-on-bump job derives is
// already published. The report used to say that job had not run and to re-run it, which did
// nothing (#130). Only a newer service tag gives the satellite something to release as.
func TestFamilyStatusDoesNotBlameReleaseOnBump(t *testing.T) {
	const rerun = "re-run 'Release on bump'"

	pin := func(tag string) string {
		return "require (\n\tgithub.com/fastbean-au/hippocampus " + tag + "\n)\n"
	}

	tests := []struct {
		name   string
		hub    string
		pin    string
		want   int
		wanted string
		rerun  bool
	}{
		{
			name:   "a newer service release to bump to",
			hub:    "v0.55.1",
			pin:    "v0.55.0",
			want:   1,
			wanted: "bump workflow with tag v0.55.1",
		},
		{
			name:   "no newer service release",
			hub:    "v0.55.0",
			pin:    "v0.55.0",
			want:   0,
			wanted: "Noted:",
		},
		{
			name:   "a bump merged and not tagged",
			hub:    "v0.55.1",
			pin:    "v0.55.1",
			want:   1,
			wanted: "release v0.55.1",
			rerun:  true,
		},
	}

	for _, v := range tests {
		t.Run(v.name, func(t *testing.T) {
			code, out := runFamilyStatus(t, v.hub, familyRepo{
				name:    "hippocampus-otel-collector",
				release: "v0.55.0",
				changed: []string{"hippocampusexporter/go.mod"},
				files: map[string]string{
					"hippocampusexporter/go.mod@main":    pin(v.pin),
					"hippocampusexporter/go.mod@v0.55.0": pin("v0.55.0"),
				},
			})

			if code != v.want {
				t.Errorf("exit %d, want %d\n%s", code, v.want, out)
			}

			if !strings.Contains(out, v.wanted) {
				t.Errorf("report does not say %q\n%s", v.wanted, out)
			}

			if strings.Contains(out, rerun) != v.rerun {
				t.Errorf("report advising %q: got %t, want %t\n%s", rerun, !v.rerun, v.rerun, out)
			}
		})
	}
}
