package app

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
)

var update = flag.Bool("update", false, "rewrite the golden files")

// TestMain runs every case from the repository root, so the paths in findings
// and golden files are the ones a user would actually type.
func TestMain(m *testing.M) {
	if err := os.Chdir(filepath.Join("..", "..")); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}

func run(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb, Deps{})
	return code, out.String(), errb.String()
}

func runWith(t *testing.T, deps Deps, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := Run(args, &out, &errb, deps)
	return code, out.String(), errb.String()
}

func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "golden", name)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden: %v (run `go test ./internal/app -update`)", err)
	}
	if got != string(want) {
		t.Errorf("output does not match %s\n--- got ---\n%s\n--- want ---\n%s", path, got, want)
	}
}

func TestCleanDirectoryExitsZeroWithOneSummaryLine(t *testing.T) {
	code, out, errb := run(t, "testdata/clean")
	if code != ExitClean {
		t.Fatalf("exit = %d, want 0 (stderr: %s)", code, errb)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("printed %d lines, want 1:\n%s", len(lines), out)
	}
	if !strings.HasPrefix(lines[0], "no shutdown findings") {
		t.Fatalf("summary = %q", lines[0])
	}
}

func TestMessyDirectoryTable(t *testing.T) {
	code, out, _ := run(t, "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	golden(t, "messy-table.txt", out)
}

func TestMessyDirectoryTimelineOnly(t *testing.T) {
	code, out, _ := run(t, "--timeline-only", "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	golden(t, "messy-timeline.txt", out)

	// Every workload gets a timeline, and no findings table is printed.
	if n := strings.Count(out, "grace="); n != 3 {
		t.Errorf("got %d timelines, want 3", n)
	}
	if strings.Contains(out, "GRACE_TOO_SHORT") {
		t.Error("--timeline-only should not print the findings table")
	}
}

func TestUnparseableYAMLExitsTwoNamingFileAndLine(t *testing.T) {
	code, out, errb := run(t, "testdata/cases/bad-tab.yaml")
	if code != ExitError {
		t.Fatalf("exit = %d, want 2", code)
	}
	if out != "" {
		t.Errorf("stdout should be empty on a parse failure, got %q", out)
	}
	if !strings.Contains(errb, "testdata/cases/bad-tab.yaml:8") {
		t.Errorf("stderr = %q, want the file and line", errb)
	}
}

func TestWaiverSuppressesFindingAndShowsItsReason(t *testing.T) {
	code, out, _ := run(t, "--config", "testdata/waiver/ok.yml", "testdata/cases/grace-short.yaml")
	if code != ExitClean {
		t.Fatalf("exit = %d, want 0: a waived finding must not fail the run\n%s", code, out)
	}
	if !strings.Contains(out, "waived: measured drain is 1s") {
		t.Errorf("output should show the waiver reason:\n%s", out)
	}
	if !strings.Contains(out, "1 finding waived") {
		t.Errorf("summary should count the waiver:\n%s", out)
	}
}

func TestWaiverWithoutReasonIsRejected(t *testing.T) {
	code, _, errb := run(t, "--config", "testdata/waiver/no-reason.yml", "testdata/cases/grace-short.yaml")
	if code != ExitError {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(errb, "has no reason") {
		t.Errorf("stderr = %q", errb)
	}
}

func TestWaiverFileIsFoundNextToTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	src, err := os.ReadFile("testdata/cases/grace-short.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "api.yaml"), src, 0o600); err != nil {
		t.Fatal(err)
	}
	waiver := "waivers:\n  - rule: GRACE_TOO_SHORT\n    reason: drain is measured at 1s\n"
	if err := os.WriteFile(filepath.Join(dir, ".k8s-shutdown-audit.yml"), []byte(waiver), 0o600); err != nil {
		t.Fatal(err)
	}

	code, out, errb := runWith(t, Deps{WorkDir: dir})
	if code != ExitClean {
		t.Fatalf("exit = %d, want 0 (out: %s err: %s)", code, out, errb)
	}
	if !strings.Contains(out, "1 finding waived") {
		t.Errorf("the discovered waiver file was not applied:\n%s", out)
	}

	code, out, _ = runWith(t, Deps{WorkDir: dir}, "--no-waivers")
	if code != ExitFindings {
		t.Fatalf("exit = %d with --no-waivers, want 1:\n%s", code, out)
	}
}

func TestStdinMode(t *testing.T) {
	data, err := os.ReadFile("testdata/cases/grace-short.yaml")
	if err != nil {
		t.Fatal(err)
	}
	code, out, _ := runWith(t, Deps{Stdin: bytes.NewReader(data)}, "--stdin")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(out, "<stdin>") {
		t.Errorf("findings should be attributed to <stdin>:\n%s", out)
	}

	code, _, errb := runWith(t, Deps{Stdin: strings.NewReader("   \n")}, "--stdin")
	if code != ExitError || !strings.Contains(errb, "empty") {
		t.Errorf("empty stdin: exit %d, stderr %q", code, errb)
	}
}

func TestKustomizeMode(t *testing.T) {
	data, err := os.ReadFile("testdata/cases/grace-short.yaml")
	if err != nil {
		t.Fatal(err)
	}
	called := ""
	deps := Deps{Kustomize: func(_ context.Context, dir string) ([]byte, error) {
		called = dir
		return data, nil
	}}
	code, out, _ := runWith(t, deps, "--kustomize", "overlays/prod")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	if called != "overlays/prod" {
		t.Errorf("renderer called with %q", called)
	}
	if !strings.Contains(out, "kustomize://overlays/prod") {
		t.Errorf("findings should name the overlay:\n%s", out)
	}
}

type fakeLister struct {
	ns   string
	srcs []parse.Source
	err  error
}

func (f *fakeLister) List(_ context.Context, ns string) ([]parse.Source, error) {
	f.ns = ns
	return f.srcs, f.err
}

func TestClusterMode(t *testing.T) {
	data, err := os.ReadFile("testdata/cases/grace-short.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lister := &fakeLister{srcs: []parse.Source{{Name: "cluster://prod/deployment/api", Data: string(data)}}}
	code, out, _ := runWith(t, Deps{Lister: lister}, "--cluster", "--namespace", "prod")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	if lister.ns != "prod" {
		t.Errorf("namespace = %q", lister.ns)
	}
	if !strings.Contains(out, "cluster://prod/deployment/api") {
		t.Errorf("output should name the live object:\n%s", out)
	}
}

func TestSourceModesAreMutuallyExclusive(t *testing.T) {
	code, _, errb := runWith(t, Deps{Stdin: strings.NewReader("")}, "--stdin", "--cluster")
	if code != ExitError {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(errb, "mutually exclusive") {
		t.Errorf("stderr = %q", errb)
	}
}

func TestJSONOutputIsValidAndIncludesTimelines(t *testing.T) {
	code, out, _ := run(t, "--format", "json", "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	var doc struct {
		Summary struct {
			Findings  int `json:"findings"`
			Workloads int `json:"workloads"`
		} `json:"summary"`
		Findings []struct {
			Rule     string `json:"rule"`
			Severity string `json:"severity"`
			Line     int    `json:"line"`
		} `json:"findings"`
		Timelines []struct {
			Workload      string `json:"workload"`
			KillCutsDrain bool   `json:"kill_cuts_drain"`
		} `json:"timelines"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out)
	}
	if doc.Summary.Workloads != 3 || doc.Summary.Findings != len(doc.Findings) {
		t.Errorf("summary = %+v with %d findings", doc.Summary, len(doc.Findings))
	}
	if len(doc.Timelines) != 3 {
		t.Errorf("got %d timelines, want 3", len(doc.Timelines))
	}
	for _, f := range doc.Findings {
		if f.Line == 0 {
			t.Errorf("finding %s has no line number", f.Rule)
		}
	}
}

func TestSARIFOutput(t *testing.T) {
	code, out, _ := run(t, "--format", "sarif", "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid SARIF JSON: %v", err)
	}
	if doc["version"] != "2.1.0" {
		t.Errorf("version = %v", doc["version"])
	}
}

func TestTimelineOnlyJSON(t *testing.T) {
	code, out, _ := run(t, "--timeline-only", "--format", "json", "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	var doc struct {
		Findings  []any `json:"findings"`
		Timelines []any `json:"timelines"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if len(doc.Findings) != 0 || len(doc.Timelines) != 3 {
		t.Errorf("findings=%d timelines=%d, want 0 and 3", len(doc.Findings), len(doc.Timelines))
	}
}

func TestSeverityFilterAndFailThreshold(t *testing.T) {
	_, all, _ := run(t, "testdata/messy")
	if !strings.Contains(all, "warning") {
		t.Fatalf("expected warnings in the default report:\n%s", all)
	}

	code, errorsOnly, _ := run(t, "--severity", "error", "testdata/messy")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	if strings.Contains(errorsOnly, "warning") {
		t.Errorf("--severity error should drop warnings:\n%s", errorsOnly)
	}

	// A warnings-only manifest passes when only errors should fail the build.
	code, out, _ := run(t, "--fail-severity", "error", "testdata/cases/no-prestop.yaml")
	if code != ExitClean {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	if !strings.Contains(out, "NO_PRESTOP") {
		t.Errorf("the finding should still be reported:\n%s", out)
	}
}

func TestIgnoreRuleAcceptsAListAndRejectsTypos(t *testing.T) {
	code, out, _ := run(t, "--ignore-rule", "GRACE_TOO_SHORT,READINESS_COARSER_THAN_GRACE",
		"--ignore-rule", "SIDECAR_EXITS_FIRST", "testdata/messy/api.yaml")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1 (MAXUNAVAILABLE_TOO_HIGH and NO_PDB remain)", code)
	}
	for _, gone := range []string{"GRACE_TOO_SHORT", "READINESS_COARSER_THAN_GRACE", "SIDECAR_EXITS_FIRST"} {
		if strings.Contains(out, gone) {
			t.Errorf("%s should have been ignored:\n%s", gone, out)
		}
	}

	code, _, errb := run(t, "--ignore-rule", "NO_SUCH_RULE", "testdata/messy")
	if code != ExitError || !strings.Contains(errb, "unknown rule") {
		t.Errorf("exit = %d, stderr = %q", code, errb)
	}
}

func TestFlagValidation(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"format", []string{"--format", "xml", "testdata/clean"}, "unknown format"},
		{"severity", []string{"--severity", "loud", "testdata/clean"}, "unknown severity"},
		{"fail severity", []string{"--fail-severity", "loud", "testdata/clean"}, "unknown severity"},
		{"negative drain", []string{"--min-drain", "-1", "testdata/clean"}, "cannot be negative"},
		{"timeline sarif", []string{"--timeline-only", "--format", "sarif", "testdata/clean"}, "no SARIF representation"},
		{"no manifests", []string{t.TempDir()}, "no YAML manifests found"},
		{"unknown flag", []string{"--nope"}, "flag provided but not defined"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, errb := run(t, tc.args...)
			if code != ExitError {
				t.Fatalf("exit = %d, want 2", code)
			}
			if !strings.Contains(errb, tc.want) {
				t.Fatalf("stderr = %q, want it to contain %q", errb, tc.want)
			}
		})
	}
}

func TestVersionAndListRulesAndHelp(t *testing.T) {
	code, out, _ := run(t, "--version")
	if code != ExitClean || !strings.Contains(out, "k8s-graceful-shutdown-audit") {
		t.Fatalf("exit = %d, out = %q", code, out)
	}

	code, out, _ = run(t, "--list-rules")
	if code != ExitClean {
		t.Fatalf("exit = %d", code)
	}
	for _, id := range []string{"NO_PRESTOP", "GRACE_TOO_SHORT", "SIGTERM_IGNORED_IMAGE"} {
		if !strings.Contains(out, id) {
			t.Errorf("--list-rules is missing %s:\n%s", id, out)
		}
	}

	code, _, errb := run(t, "--help")
	if code != ExitClean {
		t.Fatalf("--help exit = %d, want 0", code)
	}
	if !strings.Contains(errb, "terminationGracePeriodSeconds >= max(preStop, endpoint propagation) + drain") {
		t.Errorf("usage should state the arithmetic:\n%s", errb)
	}
}

func TestDrainBudgetFlagsChangeTheOutcome(t *testing.T) {
	// The exact-fit fixture (grace 10 = preStop 5 + drain 5) clears once the
	// app's measured drain is shorter than the 5s default.
	code, out, _ := run(t, "--min-drain", "4", "testdata/cases/grace-short.yaml")
	if code != ExitClean {
		t.Fatalf("exit = %d, want 0:\n%s", code, out)
	}
	// A slower cluster pushes the last possible arrival past the preStop sleep.
	code, out, _ = run(t, "--endpoint-propagation", "9", "testdata/cases/grace-short.yaml")
	if code != ExitFindings {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(out, "endpoint propagation 9s") {
		t.Errorf("the message should use the configured delay:\n%s", out)
	}
}
