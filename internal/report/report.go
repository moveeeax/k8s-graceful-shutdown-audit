// Package report renders findings as a table for humans, JSON for scripts and
// SARIF for code scanning.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/rules"
)

// InformationURI is the tool home, reported in SARIF.
const InformationURI = "https://github.com/moveeeax/k8s-graceful-shutdown-audit"

// Summary is the counted outcome of a run.
type Summary struct {
	Files     int `json:"files"`
	Documents int `json:"documents"`
	Workloads int `json:"workloads"`
	Reported  int `json:"findings"`
	Waived    int `json:"waived"`
	Errors    int `json:"errors"`
	Warnings  int `json:"warnings"`
	Infos     int `json:"infos"`
}

// Summarise counts findings by severity, ignoring waived ones in the totals
// that decide the exit code.
func Summarise(findings []model.Finding, files, docs, workloads int) Summary {
	s := Summary{Files: files, Documents: docs, Workloads: workloads}
	for _, f := range findings {
		if f.Waived {
			s.Waived++
			continue
		}
		s.Reported++
		switch f.Severity {
		case model.SevError:
			s.Errors++
		case model.SevWarning:
			s.Warnings++
		default:
			s.Infos++
		}
	}
	return s
}

// Line is the one-line summary printed in every format, including a clean run.
func (s Summary) Line() string {
	scope := fmt.Sprintf("%s across %s", plural(s.Workloads, "workload"), plural(s.Files, "file"))
	if s.Reported == 0 {
		out := fmt.Sprintf("no shutdown findings in %s", scope)
		if s.Waived > 0 {
			out += fmt.Sprintf(" (%s waived)", plural(s.Waived, "finding"))
		}
		return out
	}
	var by []string
	if s.Errors > 0 {
		by = append(by, fmt.Sprintf("%d error", s.Errors))
	}
	if s.Warnings > 0 {
		by = append(by, fmt.Sprintf("%d warning", s.Warnings))
	}
	if s.Infos > 0 {
		by = append(by, fmt.Sprintf("%d info", s.Infos))
	}
	out := fmt.Sprintf("%s (%s) in %s", plural(s.Reported, "finding"), strings.Join(by, ", "), scope)
	if s.Waived > 0 {
		out += fmt.Sprintf("; %s waived", plural(s.Waived, "finding"))
	}
	return out
}

func plural(n int, word string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", word)
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// Table writes the human-readable report.
func Table(out io.Writer, findings []model.Finding, s Summary) error {
	file := ""
	for _, f := range findings {
		if f.File != file {
			file = f.File
			if _, err := fmt.Fprintf(out, "\n%s\n", file); err != nil {
				return err
			}
		}
		level := f.Severity.String()
		if f.Waived {
			level = "waived"
		}
		loc := fmt.Sprintf("%s:%d", f.File, f.Line)
		if f.Line == 0 {
			loc = f.File
		}
		fmt.Fprintf(out, "  %-7s %-28s %s\n", level, f.Rule, f.Workload)
		fmt.Fprintf(out, "          %s\n", loc)
		for _, l := range wrap(f.Message, 86) {
			fmt.Fprintf(out, "          %s\n", l)
		}
		if f.Snippet != "" {
			fmt.Fprintf(out, "          | %s\n", f.Snippet)
		}
		if f.Waived && f.Reason != "" {
			fmt.Fprintf(out, "          waived: %s\n", f.Reason)
		}
	}
	if len(findings) > 0 {
		if _, err := fmt.Fprintln(out); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintln(out, s.Line())
	return err
}

func wrap(text string, width int) []string {
	words := strings.Fields(text)
	if len(words) == 0 {
		return nil
	}
	var lines []string
	cur := words[0]
	for _, w := range words[1:] {
		if len(cur)+1+len(w) > width {
			lines = append(lines, cur)
			cur = w
			continue
		}
		cur += " " + w
	}
	return append(lines, cur)
}

// TimelineOut is a timeline in machine-readable form.
type TimelineOut struct {
	Workload      string `json:"workload"`
	Grace         int    `json:"grace_seconds"`
	PreStop       int    `json:"prestop_seconds"`
	PreStopKind   string `json:"prestop_kind"`
	Propagation   int    `json:"endpoint_propagation_seconds"`
	MinDrain      int    `json:"min_drain_seconds"`
	DrainStart    int    `json:"drain_start_seconds"`
	DrainDeadline int    `json:"drain_deadline_seconds"`
	Available     int    `json:"available_drain_seconds"`
	KillCutsDrain bool   `json:"kill_cuts_drain"`
	Verdict       string `json:"verdict"`
}

type jsonOut struct {
	Version   int                `json:"version"`
	Tool      string             `json:"tool"`
	Summary   Summary            `json:"summary"`
	Findings  []model.Finding    `json:"findings"`
	Timelines []TimelineOut      `json:"timelines,omitempty"`
	Waivers   []WaiverOut        `json:"unused_waivers,omitempty"`
	Rules     map[string]ruleOut `json:"rules,omitempty"`
}

// WaiverOut reports a waiver that matched nothing.
type WaiverOut struct {
	Rule     string `json:"rule"`
	Workload string `json:"workload"`
	Reason   string `json:"reason"`
}

type ruleOut struct {
	Severity string `json:"severity"`
	Title    string `json:"title"`
}

// JSON writes the machine-readable report.
func JSON(out io.Writer, findings []model.Finding, timelines []TimelineOut, unused []WaiverOut, s Summary) error {
	if findings == nil {
		findings = []model.Finding{}
	}
	for i := range findings {
		findings[i].Level = findings[i].Severity.String()
	}
	rs := map[string]ruleOut{}
	for _, r := range rules.All() {
		rs[r.ID] = ruleOut{Severity: r.Severity.String(), Title: r.Title}
	}
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(jsonOut{
		Version:   1,
		Tool:      "k8s-graceful-shutdown-audit",
		Summary:   s,
		Findings:  findings,
		Timelines: timelines,
		Waivers:   unused,
		Rules:     rs,
	})
}

type sarifLog struct {
	Schema  string     `json:"$schema"`
	Version string     `json:"version"`
	Runs    []sarifRun `json:"runs"`
}

type sarifRun struct {
	Tool    sarifTool     `json:"tool"`
	Results []sarifResult `json:"results"`
}

type sarifTool struct {
	Driver sarifDriver `json:"driver"`
}

type sarifDriver struct {
	Name           string      `json:"name"`
	Version        string      `json:"version"`
	InformationURI string      `json:"informationUri"`
	Rules          []sarifRule `json:"rules"`
}

type sarifRule struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	ShortDescription sarifText  `json:"shortDescription"`
	FullDescription  sarifText  `json:"fullDescription"`
	Help             sarifText  `json:"help"`
	DefaultConfig    sarifLevel `json:"defaultConfiguration"`
}

type sarifText struct {
	Text string `json:"text"`
}

type sarifLevel struct {
	Level string `json:"level"`
}

type sarifResult struct {
	RuleID       string             `json:"ruleId"`
	Level        string             `json:"level"`
	Message      sarifText          `json:"message"`
	Locations    []sarifLocation    `json:"locations"`
	Suppressions []sarifSuppression `json:"suppressions,omitempty"`
}

type sarifSuppression struct {
	Kind          string `json:"kind"`
	Justification string `json:"justification,omitempty"`
}

type sarifLocation struct {
	PhysicalLocation sarifPhysical `json:"physicalLocation"`
}

type sarifPhysical struct {
	ArtifactLocation sarifArtifact `json:"artifactLocation"`
	Region           *sarifRegion  `json:"region,omitempty"`
}

type sarifArtifact struct {
	URI string `json:"uri"`
}

type sarifRegion struct {
	StartLine int               `json:"startLine"`
	Snippet   *sarifSnippetText `json:"snippet,omitempty"`
}

type sarifSnippetText struct {
	Text string `json:"text"`
}

func sarifLevelFor(s model.Severity) string {
	switch s {
	case model.SevError:
		return "error"
	case model.SevWarning:
		return "warning"
	default:
		return "note"
	}
}

// SARIF writes a SARIF 2.1.0 log. Waived findings are emitted with a
// suppression rather than dropped, so code scanning shows them as dismissed
// with the reason attached.
func SARIF(out io.Writer, findings []model.Finding, version string) error {
	used := map[string]bool{}
	for _, f := range findings {
		used[f.Rule] = true
	}
	var rs []sarifRule
	for _, r := range rules.All() {
		if !used[r.ID] {
			continue
		}
		rs = append(rs, sarifRule{
			ID:               r.ID,
			Name:             r.ID,
			ShortDescription: sarifText{Text: r.Title},
			FullDescription:  sarifText{Text: r.Help},
			Help:             sarifText{Text: r.Help},
			DefaultConfig:    sarifLevel{Level: sarifLevelFor(r.Severity)},
		})
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].ID < rs[j].ID })

	results := make([]sarifResult, 0, len(findings))
	for _, f := range findings {
		loc := sarifLocation{PhysicalLocation: sarifPhysical{
			ArtifactLocation: sarifArtifact{URI: f.File},
		}}
		if f.Line > 0 {
			region := &sarifRegion{StartLine: f.Line}
			if f.Snippet != "" {
				region.Snippet = &sarifSnippetText{Text: f.Snippet}
			}
			loc.PhysicalLocation.Region = region
		}
		res := sarifResult{
			RuleID:    f.Rule,
			Level:     sarifLevelFor(f.Severity),
			Message:   sarifText{Text: fmt.Sprintf("%s: %s", f.Workload, f.Message)},
			Locations: []sarifLocation{loc},
		}
		if f.Waived {
			res.Suppressions = []sarifSuppression{{Kind: "external", Justification: f.Reason}}
		}
		results = append(results, res)
	}

	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(sarifLog{
		Schema:  "https://json.schemastore.org/sarif-2.1.0.json",
		Version: "2.1.0",
		Runs: []sarifRun{{
			Tool: sarifTool{Driver: sarifDriver{
				Name:           "k8s-graceful-shutdown-audit",
				Version:        version,
				InformationURI: InformationURI,
				Rules:          rs,
			}},
			Results: results,
		}},
	})
}
