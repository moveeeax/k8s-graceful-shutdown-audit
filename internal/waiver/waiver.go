// Package waiver reads .k8s-shutdown-audit.yml, the file that lets a repo say
// "we know, and here is why".
//
// A waiver without a reason is rejected. A silent suppression is how a linter
// turns into decoration: six months later nobody remembers whether the
// exception was measured or just annoying.
package waiver

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
)

// DefaultNames are the file names looked for when --config is not given.
var DefaultNames = []string{".k8s-shutdown-audit.yml", ".k8s-shutdown-audit.yaml"}

// Waiver suppresses one rule on one workload (or a glob of them).
type Waiver struct {
	Rule     string `yaml:"rule"`
	Workload string `yaml:"workload"`
	Reason   string `yaml:"reason"`

	used int
}

// Target is the matched workload pattern, defaulting to everything.
func (w Waiver) Target() string {
	if strings.TrimSpace(w.Workload) == "" {
		return "*"
	}
	return strings.ToLower(strings.TrimSpace(w.Workload))
}

// Set is a loaded waiver file.
type Set struct {
	Path    string
	Waivers []*Waiver
}

type file struct {
	Waivers []*Waiver `yaml:"waivers"`
}

// Find locates a waiver file next to the working directory. A missing file is
// not an error: most repos do not need one.
func Find(dir string) string {
	for _, name := range DefaultNames {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// Load reads and validates a waiver file. knownRules is used to reject typos,
// which would otherwise look like a waiver that simply never matches.
func Load(path string, knownRules []string) (*Set, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f file
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return &Set{Path: path}, nil // an empty file waives nothing
		}
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	known := map[string]bool{}
	for _, r := range knownRules {
		known[r] = true
	}
	for i, w := range f.Waivers {
		if strings.TrimSpace(w.Rule) == "" {
			return nil, fmt.Errorf("%s: waiver %d has no rule", path, i+1)
		}
		if !known[w.Rule] {
			return nil, fmt.Errorf("%s: waiver %d names unknown rule %q", path, i+1, w.Rule)
		}
		if strings.TrimSpace(w.Reason) == "" {
			return nil, fmt.Errorf("%s: waiver %d (%s on %s) has no reason; every waiver needs one",
				path, i+1, w.Rule, w.Target())
		}
	}
	return &Set{Path: path, Waivers: f.Waivers}, nil
}

// Apply marks matching findings as waived, in place, and returns how many were
// hit. Waived findings stay in the report so they remain visible.
func (s *Set) Apply(findings []model.Finding) int {
	if s == nil {
		return 0
	}
	n := 0
	for i := range findings {
		for _, w := range s.Waivers {
			if w.Rule != findings[i].Rule {
				continue
			}
			if !matches(w.Target(), strings.ToLower(findings[i].Target)) {
				continue
			}
			findings[i].Waived = true
			findings[i].Reason = strings.TrimSpace(w.Reason)
			w.used++
			n++
			break
		}
	}
	return n
}

// matches compares a workload pattern against a kind/namespace/name target.
// A bare "*" means every workload: filepath.Match never lets a wildcard cross
// a separator, so it would otherwise match nothing at all.
func matches(pattern, target string) bool {
	if pattern == "*" {
		return true
	}
	ok, err := filepath.Match(pattern, target)
	return err == nil && ok
}

// Unused lists waivers that matched nothing, so stale exceptions can be cleaned
// up instead of accumulating forever.
func (s *Set) Unused() []*Waiver {
	if s == nil {
		return nil
	}
	var out []*Waiver
	for _, w := range s.Waivers {
		if w.used == 0 {
			out = append(out, w)
		}
	}
	return out
}
