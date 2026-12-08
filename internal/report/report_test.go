package report

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
)

func sample() []model.Finding {
	return []model.Finding{
		{
			Rule:     "GRACE_TOO_SHORT",
			Severity: model.SevError,
			Message:  "grace is 10s but the shutdown path needs 13s",
			Workload: "Deployment default/api",
			Target:   "deployment/default/api",
			File:     "manifests/api.yaml",
			Line:     20,
			Snippet:  "terminationGracePeriodSeconds: 10",
		},
		{
			Rule:     "NO_PRESTOP",
			Severity: model.SevWarning,
			Message:  "container \"api\" serves Service api but has no preStop hook",
			Workload: "Deployment default/api",
			Target:   "deployment/default/api",
			File:     "manifests/api.yaml",
			Line:     24,
			Waived:   true,
			Reason:   "app drains itself",
		},
	}
}

func TestSummariseExcludesWaivedFromTotals(t *testing.T) {
	s := Summarise(sample(), 1, 2, 1)
	if s.Reported != 1 || s.Waived != 1 {
		t.Fatalf("reported=%d waived=%d, want 1 and 1", s.Reported, s.Waived)
	}
	if s.Errors != 1 || s.Warnings != 0 {
		t.Fatalf("errors=%d warnings=%d, want 1 and 0 (the warning is waived)", s.Errors, s.Warnings)
	}
}

func TestSummaryLine(t *testing.T) {
	cases := []struct {
		name string
		s    Summary
		want string
	}{
		{"clean", Summary{Files: 2, Workloads: 3}, "no shutdown findings in 3 workloads across 2 files"},
		{"clean singular", Summary{Files: 1, Workloads: 1}, "no shutdown findings in 1 workload across 1 file"},
		{"clean with waivers", Summary{Files: 1, Workloads: 1, Waived: 2}, "(2 findings waived)"},
		{"findings", Summary{Files: 3, Workloads: 3, Reported: 8, Errors: 3, Warnings: 5}, "8 findings (3 error, 5 warning) in 3 workloads across 3 files"},
		{"findings with waivers", Summary{Files: 1, Workloads: 1, Reported: 1, Errors: 1, Waived: 1}, "; 1 finding waived"},
		{"infos", Summary{Files: 1, Workloads: 1, Reported: 1, Infos: 1}, "1 info"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.s.Line(); !strings.Contains(got, tc.want) {
				t.Fatalf("Line() = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestTable(t *testing.T) {
	var b strings.Builder
	findings := sample()
	if err := Table(&b, findings, Summarise(findings, 1, 2, 1)); err != nil {
		t.Fatalf("Table: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		"manifests/api.yaml",
		"error",
		"GRACE_TOO_SHORT",
		"manifests/api.yaml:20",
		"| terminationGracePeriodSeconds: 10",
		"waived",
		"waived: app drains itself",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("table output is missing %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "manifests/api.yaml\n") != 1 {
		t.Errorf("the file header should be printed once per file:\n%s", out)
	}
}

func TestTableCleanRunIsOneLine(t *testing.T) {
	var b strings.Builder
	if err := Table(&b, nil, Summary{Files: 2, Workloads: 3}); err != nil {
		t.Fatalf("Table: %v", err)
	}
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	if len(lines) != 1 {
		t.Fatalf("a clean run printed %d lines, want 1:\n%s", len(lines), b.String())
	}
}

func TestTableWrapsLongMessages(t *testing.T) {
	long := strings.Repeat("some rather long explanation ", 12)
	f := []model.Finding{{Rule: "X", Severity: model.SevWarning, Message: long, File: "a.yaml", Line: 1}}
	var b strings.Builder
	if err := Table(&b, f, Summarise(f, 1, 1, 1)); err != nil {
		t.Fatalf("Table: %v", err)
	}
	for _, line := range strings.Split(b.String(), "\n") {
		if len(line) > 100 {
			t.Fatalf("line is %d columns wide: %q", len(line), line)
		}
	}
}

func TestJSONShape(t *testing.T) {
	findings := sample()
	var b strings.Builder
	tl := []TimelineOut{{Workload: "Deployment default/api", Grace: 10, DrainDeadline: 13, KillCutsDrain: true}}
	unused := []WaiverOut{{Rule: "NO_PDB", Workload: "*", Reason: "stale"}}
	if err := JSON(&b, findings, tl, unused, Summarise(findings, 1, 2, 1)); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	var out struct {
		Version   int    `json:"version"`
		Tool      string `json:"tool"`
		Summary   Summary
		Findings  []map[string]any `json:"findings"`
		Timelines []map[string]any `json:"timelines"`
		Unused    []map[string]any `json:"unused_waivers"`
		Rules     map[string]any   `json:"rules"`
	}
	if err := json.Unmarshal([]byte(b.String()), &out); err != nil {
		t.Fatalf("output is not valid JSON: %v\n%s", err, b.String())
	}
	if out.Version != 1 || out.Tool != "k8s-graceful-shutdown-audit" {
		t.Errorf("version/tool = %d/%q", out.Version, out.Tool)
	}
	if len(out.Findings) != 2 {
		t.Fatalf("got %d findings", len(out.Findings))
	}
	if out.Findings[0]["severity"] != "error" {
		t.Errorf("severity = %v, want the string form", out.Findings[0]["severity"])
	}
	if out.Findings[1]["waived"] != true || out.Findings[1]["waiver_reason"] != "app drains itself" {
		t.Errorf("waiver not carried into JSON: %v", out.Findings[1])
	}
	if len(out.Timelines) != 1 || out.Timelines[0]["kill_cuts_drain"] != true {
		t.Errorf("timelines = %v", out.Timelines)
	}
	if len(out.Unused) != 1 {
		t.Errorf("unused waivers = %v", out.Unused)
	}
	if len(out.Rules) == 0 {
		t.Error("the rule catalogue should be included so consumers can render titles")
	}
}

func TestJSONEmitsAnArrayForNoFindings(t *testing.T) {
	var b strings.Builder
	if err := JSON(&b, nil, nil, nil, Summary{}); err != nil {
		t.Fatalf("JSON: %v", err)
	}
	// A null here breaks every `jq '.findings | length'` in a pipeline.
	if !strings.Contains(b.String(), `"findings": []`) {
		t.Fatalf("want an empty array, got:\n%s", b.String())
	}
}

func TestSARIF(t *testing.T) {
	var b strings.Builder
	if err := SARIF(&b, sample(), "1.2.3"); err != nil {
		t.Fatalf("SARIF: %v", err)
	}
	var log struct {
		Schema  string `json:"$schema"`
		Version string `json:"version"`
		Runs    []struct {
			Tool struct {
				Driver struct {
					Name    string `json:"name"`
					Version string `json:"version"`
					Rules   []struct {
						ID            string `json:"id"`
						DefaultConfig struct {
							Level string `json:"level"`
						} `json:"defaultConfiguration"`
					} `json:"rules"`
				} `json:"driver"`
			} `json:"tool"`
			Results []struct {
				RuleID    string                `json:"ruleId"`
				Level     string                `json:"level"`
				Message   struct{ Text string } `json:"message"`
				Locations []struct {
					PhysicalLocation struct {
						ArtifactLocation struct{ URI string } `json:"artifactLocation"`
						Region           struct {
							StartLine int                   `json:"startLine"`
							Snippet   struct{ Text string } `json:"snippet"`
						} `json:"region"`
					} `json:"physicalLocation"`
				} `json:"locations"`
				Suppressions []struct {
					Kind          string `json:"kind"`
					Justification string `json:"justification"`
				} `json:"suppressions"`
			} `json:"results"`
		} `json:"runs"`
	}
	if err := json.Unmarshal([]byte(b.String()), &log); err != nil {
		t.Fatalf("not valid JSON: %v\n%s", err, b.String())
	}
	if log.Version != "2.1.0" || !strings.Contains(log.Schema, "sarif-2.1.0") {
		t.Errorf("version/schema = %q/%q", log.Version, log.Schema)
	}
	run := log.Runs[0]
	if run.Tool.Driver.Version != "1.2.3" {
		t.Errorf("driver version = %q", run.Tool.Driver.Version)
	}
	if len(run.Tool.Driver.Rules) != 2 {
		t.Errorf("got %d rule descriptors, want only the two that fired", len(run.Tool.Driver.Rules))
	}
	if len(run.Results) != 2 {
		t.Fatalf("got %d results", len(run.Results))
	}
	r := run.Results[0]
	if r.RuleID != "GRACE_TOO_SHORT" || r.Level != "error" {
		t.Errorf("result = %q/%q", r.RuleID, r.Level)
	}
	loc := r.Locations[0].PhysicalLocation
	if loc.ArtifactLocation.URI != "manifests/api.yaml" || loc.Region.StartLine != 20 {
		t.Errorf("location = %+v", loc)
	}
	if loc.Region.Snippet.Text != "terminationGracePeriodSeconds: 10" {
		t.Errorf("snippet = %q", loc.Region.Snippet.Text)
	}
	if !strings.Contains(r.Message.Text, "Deployment default/api") {
		t.Errorf("message should name the workload: %q", r.Message.Text)
	}
	w := run.Results[1]
	if len(w.Suppressions) != 1 || w.Suppressions[0].Justification != "app drains itself" {
		t.Errorf("waived finding should carry a suppression, got %+v", w.Suppressions)
	}
}

func TestSARIFMapsInfoToNote(t *testing.T) {
	f := []model.Finding{{Rule: "NO_PDB", Severity: model.SevInfo, File: "a.yaml"}}
	var b strings.Builder
	if err := SARIF(&b, f, "dev"); err != nil {
		t.Fatalf("SARIF: %v", err)
	}
	if !strings.Contains(b.String(), `"level": "note"`) {
		t.Fatalf("info should map to the SARIF note level:\n%s", b.String())
	}
}
