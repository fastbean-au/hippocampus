package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// govulncheckConfig is the first line govulncheck's JSON output carries, written before it fetches
// anything - so its presence says the scanner started, not that it scanned.
const govulncheckConfig = `{"config":{"protocol_version":"v1.0.0","scanner_name":"govulncheck"}}`

// runGovulncheckScript runs scripts/govulncheck.sh with a stub govulncheck first on the PATH and the
// given arguments, and returns the script's exit code and combined output.
func runGovulncheckScript(t *testing.T, stub string, args ...string) (int, string) {
	t.Helper()

	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on the PATH", tool)
		}
	}

	bin := t.TempDir()

	if err := os.WriteFile(filepath.Join(bin, "govulncheck"), []byte(stub), 0o755); err != nil {
		t.Fatalf("write stub: %s", err)
	}

	cmd := exec.Command(filepath.Join("..", "..", "scripts", "govulncheck.sh"), args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, err := cmd.CombinedOutput()

	var exit *exec.ExitError

	switch {

	case err == nil:
		return 0, string(out)

	case errors.As(err, &exit):
		return exit.ExitCode(), string(out)

	}

	t.Fatalf("govulncheck.sh did not run: %s\n%s", err, out)

	return 0, ""
}

// TestGovulncheckScriptFailsWhenTheDatabaseIsUnreachable: govulncheck writes its config record
// before fetching the vulnerability database, so a scan that never reached the database still
// produces one. The script used to take that record as proof of a report and discard the exit
// status, and a cloud run with vuln.go.dev blocked printed "no reachable vulnerabilities" for every
// module and exited 0 - a security gate passing on a scan that scanned nothing.
func TestGovulncheckScriptFailsWhenTheDatabaseIsUnreachable(t *testing.T) {
	stub := "#!/bin/sh\n" +
		"echo '" + govulncheckConfig + "'\n" +
		`echo 'govulncheck: fetching vulnerabilities: Get "https://vuln.go.dev/index/modules.json.gz": Forbidden' >&2` + "\n" +
		"exit 1\n"

	code, out := runGovulncheckScript(t, stub)

	if code != 2 {
		t.Errorf("exit %d, want 2 (could not scan):\n%s", code, out)
	}

	if strings.Contains(out, "no reachable vulnerabilities") {
		t.Errorf("reported a clean scan that never happened:\n%s", out)
	}
}

// TestGovulncheckScriptPassesACleanScan holds the other direction: a scan that completed and found
// nothing reachable still passes.
func TestGovulncheckScriptPassesACleanScan(t *testing.T) {
	stub := "#!/bin/sh\necho '" + govulncheckConfig + "'\nexit 0\n"

	code, out := runGovulncheckScript(t, stub)

	if code != 0 {
		t.Errorf("exit %d, want 0:\n%s", code, out)
	}
}

// govulncheckSarif is a trimmed govulncheck SARIF report holding one finding at each level: a
// reachable symbol (error), an imported package (warning) and a required module (note).
const govulncheckSarif = `{"version":"2.1.0","runs":[{"tool":{"driver":{"name":"govulncheck",` +
	`"rules":[{"id":"GO-2026-0001","properties":{"tags":["CVE-2026-0001"]}},{"id":"GO-2026-0002"},` +
	`{"id":"GO-2026-0003"}]}},"results":[` +
	`{"ruleId":"GO-2026-0001","level":"error","message":{"text":"calls"},` +
	`"locations":[{"physicalLocation":{"artifactLocation":{"uri":"go.mod","uriBaseId":"%SRCROOT%"}}}]},` +
	`{"ruleId":"GO-2026-0002","level":"warning","message":{"text":"imports"},` +
	`"locations":[{"physicalLocation":{"artifactLocation":{"uri":"go.mod","uriBaseId":"%SRCROOT%"}}}]},` +
	`{"ruleId":"GO-2026-0003","level":"note","message":{"text":"requires"},` +
	`"locations":[{"physicalLocation":{"artifactLocation":{"uri":"go.mod","uriBaseId":"%SRCROOT%"}}}]}]}]}`

// sarifReport is the part of a SARIF report the code-scanning tests read.
type sarifReport struct {
	Runs []struct {
		Tool struct {
			Driver struct {
				Rules []struct {
					ID         string `json:"id"`
					Properties struct {
						Tags []string `json:"tags"`
					} `json:"properties"`
				} `json:"rules"`
			} `json:"driver"`
		} `json:"tool"`
		Results []struct {
			RuleID    string `json:"ruleId"`
			Locations []struct {
				PhysicalLocation struct {
					ArtifactLocation struct {
						URI string `json:"uri"`
					} `json:"artifactLocation"`
				} `json:"physicalLocation"`
			} `json:"locations"`
		} `json:"results"`
	} `json:"runs"`
}

// TestGovulncheckScriptSarifKeepsOnlyReachableFindings: the scheduled workflow uploads --sarif's
// output to code scanning, so it must raise an alert for exactly what the gate fails on - a reached
// symbol - and not for an imported package or a required module, which would bury the real finding.
// Each kept result must point at the module's own go.mod relative to the repository, and each rule
// must carry the "security" tag code scanning files a security alert under.
func TestGovulncheckScriptSarifKeepsOnlyReachableFindings(t *testing.T) {
	stub := "#!/bin/sh\ncat <<'SARIF'\n" + govulncheckSarif + "\nSARIF\n"
	out := filepath.Join(t.TempDir(), "out.sarif")

	code, output := runGovulncheckScript(t, stub, "--sarif", "integrations/mcp", out)

	if code != 1 {
		t.Fatalf("exit %d, want 1 (a reachable finding):\n%s", code, output)
	}

	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("read SARIF: %s", err)
	}

	var report sarifReport

	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("parse SARIF: %s\n%s", err, raw)
	}

	if len(report.Runs) != 1 || len(report.Runs[0].Results) != 1 {
		t.Fatalf("want exactly one result kept, got:\n%s", raw)
	}

	result := report.Runs[0].Results[0]

	if result.RuleID != "GO-2026-0001" {
		t.Errorf("kept %s, want the reachable GO-2026-0001", result.RuleID)
	}

	if uri := result.Locations[0].PhysicalLocation.ArtifactLocation.URI; uri != "integrations/mcp/go.mod" {
		t.Errorf("location %q, want integrations/mcp/go.mod", uri)
	}

	for _, rule := range report.Runs[0].Tool.Driver.Rules {
		if !strings.Contains(strings.Join(rule.Properties.Tags, " "), "security") {
			t.Errorf("rule %s is not tagged security: %v", rule.ID, rule.Properties.Tags)
		}
	}
}

// TestGovulncheckScriptSarifFailsWhenTheScanFails holds --sarif to the gate's rule: a scan that did
// not complete exits 2, so the workflow uploads nothing rather than a clean report that would close
// every open alert.
func TestGovulncheckScriptSarifFailsWhenTheScanFails(t *testing.T) {
	stub := "#!/bin/sh\necho 'govulncheck: fetching vulnerabilities: Forbidden' >&2\nexit 1\n"
	out := filepath.Join(t.TempDir(), "out.sarif")

	code, output := runGovulncheckScript(t, stub, "--sarif", ".", out)

	if code != 2 {
		t.Errorf("exit %d, want 2 (could not scan):\n%s", code, output)
	}

	if _, err := os.Stat(out); err == nil {
		t.Errorf("wrote a SARIF report for a scan that did not happen")
	}
}

// TestGovulncheckScriptModulesListsEveryModule holds the workflow's matrix, which --modules
// generates, to every go.mod in the repository: a module missing from the script would never be
// scanned on either path.
func TestGovulncheckScriptModulesListsEveryModule(t *testing.T) {
	code, output := runGovulncheckScript(t, "#!/bin/sh\nexit 0\n", "--modules")

	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, output)
	}

	var listed []string

	if err := json.Unmarshal([]byte(output), &listed); err != nil {
		t.Fatalf("parse --modules: %s\n%s", err, output)
	}

	root := filepath.Join("..", "..")

	var found []string

	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}

		if entry.IsDir() && (entry.Name() == "node_modules" || entry.Name() == ".git") {
			return filepath.SkipDir
		}

		if entry.Name() != "go.mod" {
			return nil
		}

		rel, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}

		found = append(found, filepath.ToSlash(rel))

		return nil
	})
	if err != nil {
		t.Fatalf("walk: %s", err)
	}

	if strings.Join(sortedCopy(listed), " ") != strings.Join(sortedCopy(found), " ") {
		t.Errorf("scripts/govulncheck.sh lists %v, the repository holds go.mod in %v", listed, found)
	}
}

// sortedCopy returns a sorted copy of in.
func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)

	return out
}
