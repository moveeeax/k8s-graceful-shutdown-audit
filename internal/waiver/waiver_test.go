package waiver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
)

var knownRules = []string{"GRACE_TOO_SHORT", "NO_PRESTOP"}

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return p
}

func TestLoadRejectsWaiverWithoutReason(t *testing.T) {
	p := writeFile(t, ".k8s-shutdown-audit.yml", `
waivers:
  - rule: GRACE_TOO_SHORT
    workload: deployment/default/api
`)
	_, err := Load(p, knownRules)
	if err == nil {
		t.Fatal("want an error for a waiver with no reason")
	}
	if !strings.Contains(err.Error(), "has no reason") {
		t.Fatalf("error = %v, want it to say the reason is missing", err)
	}
}

func TestLoadRejectsBlankReasonAndUnknownRule(t *testing.T) {
	blank := writeFile(t, "blank.yml", "waivers:\n  - rule: NO_PRESTOP\n    reason: \"   \"\n")
	if _, err := Load(blank, knownRules); err == nil {
		t.Error("whitespace is not a reason")
	}

	unknown := writeFile(t, "unknown.yml", "waivers:\n  - rule: GRACE_TOO_LONG\n    reason: typo\n")
	_, err := Load(unknown, knownRules)
	if err == nil || !strings.Contains(err.Error(), "unknown rule") {
		t.Errorf("error = %v, want an unknown-rule error", err)
	}

	noRule := writeFile(t, "norule.yml", "waivers:\n  - reason: nothing to waive\n")
	if _, err := Load(noRule, knownRules); err == nil {
		t.Error("a waiver without a rule should be rejected")
	}

	unknownField := writeFile(t, "typo.yml", "waiver:\n  - rule: NO_PRESTOP\n")
	if _, err := Load(unknownField, knownRules); err == nil {
		t.Error("a misspelled top-level key should be rejected, not silently ignored")
	}
}

func TestLoadEmptyFile(t *testing.T) {
	p := writeFile(t, "empty.yml", "")
	set, err := Load(p, knownRules)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(set.Waivers) != 0 {
		t.Fatalf("got %d waivers, want 0", len(set.Waivers))
	}
	if set.Apply(nil) != 0 {
		t.Fatal("an empty set waives nothing")
	}
}

func TestApplyMatchesExactTargetAndGlob(t *testing.T) {
	p := writeFile(t, "w.yml", `
waivers:
  - rule: GRACE_TOO_SHORT
    workload: deployment/default/api
    reason: measured drain is 1s
  - rule: NO_PRESTOP
    workload: deployment/legacy/*
    reason: whole namespace is being retired
`)
	set, err := Load(p, knownRules)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	findings := []model.Finding{
		{Rule: "GRACE_TOO_SHORT", Target: "deployment/default/api"},
		{Rule: "GRACE_TOO_SHORT", Target: "deployment/default/other"},
		{Rule: "NO_PRESTOP", Target: "deployment/legacy/anything"},
		{Rule: "NO_PRESTOP", Target: "deployment/default/api"},
	}
	if n := set.Apply(findings); n != 2 {
		t.Fatalf("waived %d findings, want 2", n)
	}
	if !findings[0].Waived || findings[0].Reason != "measured drain is 1s" {
		t.Errorf("exact target not waived: %+v", findings[0])
	}
	if findings[1].Waived {
		t.Errorf("a different workload must not be waived: %+v", findings[1])
	}
	if !findings[2].Waived {
		t.Errorf("glob target not waived: %+v", findings[2])
	}
	if findings[3].Waived {
		t.Errorf("glob must not match another namespace: %+v", findings[3])
	}
	if len(set.Unused()) != 0 {
		t.Errorf("both waivers were used, got %d unused", len(set.Unused()))
	}
}

func TestWaiverWithoutWorkloadMatchesEverything(t *testing.T) {
	p := writeFile(t, "w.yml", "waivers:\n  - rule: NO_PRESTOP\n    reason: we drain in-app everywhere\n")
	set, err := Load(p, knownRules)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := set.Waivers[0].Target(); got != "*" {
		t.Fatalf("Target() = %q, want *", got)
	}
	findings := []model.Finding{{Rule: "NO_PRESTOP", Target: "statefulset/prod/cache"}}
	if n := set.Apply(findings); n != 1 {
		t.Fatalf("waived %d, want 1", n)
	}
}

func TestUnusedWaiversAreReported(t *testing.T) {
	p := writeFile(t, "w.yml", `
waivers:
  - rule: NO_PRESTOP
    workload: deployment/gone/service
    reason: deleted last quarter
`)
	set, err := Load(p, knownRules)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	set.Apply([]model.Finding{{Rule: "NO_PRESTOP", Target: "deployment/default/api"}})
	unused := set.Unused()
	if len(unused) != 1 || unused[0].Rule != "NO_PRESTOP" {
		t.Fatalf("Unused() = %+v, want the stale waiver", unused)
	}
}

func TestFind(t *testing.T) {
	dir := t.TempDir()
	if got := Find(dir); got != "" {
		t.Fatalf("Find on an empty dir = %q, want empty", got)
	}
	p := filepath.Join(dir, ".k8s-shutdown-audit.yml")
	if err := os.WriteFile(p, []byte("waivers: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := Find(dir); got != p {
		t.Fatalf("Find = %q, want %q", got, p)
	}
}

func TestNilSetIsSafe(t *testing.T) {
	var set *Set
	if set.Apply([]model.Finding{{Rule: "NO_PRESTOP"}}) != 0 {
		t.Error("nil set should waive nothing")
	}
	if set.Unused() != nil {
		t.Error("nil set has no unused waivers")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yml"), knownRules); err == nil {
		t.Fatal("Load of a missing file should fail; callers decide whether to look for one")
	}
}
