package rules

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
)

func evalFile(t *testing.T, name string, cfg Config) []model.Finding {
	t.Helper()
	path := filepath.Join("..", "..", "testdata", "cases", name)
	srcs, err := parse.Collect([]string{path})
	if err != nil {
		t.Fatalf("collect %s: %v", name, err)
	}
	res, err := parse.Parse(srcs)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return Evaluate(res.Workloads, cfg)
}

func evalYAML(t *testing.T, data string, cfg Config) []model.Finding {
	t.Helper()
	res, err := parse.Parse([]parse.Source{{Name: "test.yaml", Data: data}})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return Evaluate(res.Workloads, cfg)
}

func ids(findings []model.Finding) []string {
	out := make([]string, 0, len(findings))
	for _, f := range findings {
		out = append(out, f.Rule)
	}
	return out
}

func only(t *testing.T, findings []model.Finding, rule string) model.Finding {
	t.Helper()
	var hit []model.Finding
	for _, f := range findings {
		if f.Rule == rule {
			hit = append(hit, f)
		}
	}
	if len(hit) != 1 {
		t.Fatalf("got %d %s findings, want exactly 1 (all findings: %v)", len(hit), rule, ids(findings))
	}
	return hit[0]
}

func none(t *testing.T, findings []model.Finding, rule string) {
	t.Helper()
	for _, f := range findings {
		if f.Rule == rule {
			t.Fatalf("%s fired and should not have: %s", rule, f.Message)
		}
	}
}

// Each of these mirrors one acceptance criterion from the spec.

func TestGraceTooShortFiresOnTheGraceLineAndClearsWhenWidened(t *testing.T) {
	cfg := DefaultConfig()

	short := evalFile(t, "grace-short.yaml", cfg)
	f := only(t, short, "GRACE_TOO_SHORT")
	if f.Line != 16 {
		t.Errorf("finding on line %d, want 16 (terminationGracePeriodSeconds)", f.Line)
	}
	if !strings.Contains(f.Snippet, "terminationGracePeriodSeconds: 10") {
		t.Errorf("snippet = %q, want the grace-period line", f.Snippet)
	}
	if f.Severity != model.SevError {
		t.Errorf("severity = %s, want error", f.Severity)
	}
	if len(short) != 1 {
		t.Errorf("findings = %v, want only GRACE_TOO_SHORT", ids(short))
	}

	ok := evalFile(t, "grace-ok.yaml", cfg)
	if len(ok) != 0 {
		t.Errorf("raising the grace period to 30 should clear everything, got %v", ids(ok))
	}
}

func TestPreStopBeyondGraceIsReportedSeparately(t *testing.T) {
	findings := evalFile(t, "hook-starved.yaml", DefaultConfig())
	f := only(t, findings, "GRACE_SHORTER_THAN_PRESTOP")
	for _, want := range []string{"30s", "never gets a usable SIGTERM window"} {
		if !strings.Contains(f.Message, want) {
			t.Errorf("message %q is missing %q", f.Message, want)
		}
	}
	// The grace rule would be true as well, but reporting both just repeats
	// the same arithmetic twice.
	none(t, findings, "GRACE_TOO_SHORT")
}

func TestReadinessRuleNeedsAService(t *testing.T) {
	cfg := DefaultConfig()

	with := evalFile(t, "readiness-service.yaml", cfg)
	f := only(t, with, "READINESS_COARSER_THAN_GRACE")
	if !strings.Contains(f.Message, "30s") || !strings.Contains(f.Message, "periodSeconds 10") {
		t.Errorf("message = %q, want the detection window spelled out", f.Message)
	}

	without := evalFile(t, "readiness-noservice.yaml", cfg)
	none(t, without, "READINESS_COARSER_THAN_GRACE")
	none(t, without, "NO_PRESTOP")
	if len(without) != 0 {
		t.Errorf("an unrouted workload should be clean here, got %v", ids(without))
	}
}

func TestMaxUnavailableTooHigh(t *testing.T) {
	cfg := DefaultConfig()

	all := evalFile(t, "maxunavailable-all.yaml", cfg)
	f := only(t, all, "MAXUNAVAILABLE_TOO_HIGH")
	if f.Line != 11 {
		t.Errorf("finding on line %d, want 11 (maxUnavailable)", f.Line)
	}
	if !strings.Contains(f.Message, "100%") || !strings.Contains(f.Message, "3 replicas") {
		t.Errorf("message = %q, want the percentage and the replica count", f.Message)
	}

	one := evalFile(t, "maxunavailable-one.yaml", cfg)
	none(t, one, "MAXUNAVAILABLE_TOO_HIGH")
}

func TestTimelineOnlyFixturesDiffer(t *testing.T) {
	cfg := DefaultConfig()
	messy := filepath.Join("..", "..", "testdata", "messy")
	clean := filepath.Join("..", "..", "testdata", "clean")

	for _, tc := range []struct {
		dir       string
		wantEmpty bool
	}{{messy, false}, {clean, true}} {
		srcs, err := parse.Collect([]string{tc.dir})
		if err != nil {
			t.Fatalf("collect %s: %v", tc.dir, err)
		}
		res, err := parse.Parse(srcs)
		if err != nil {
			t.Fatalf("parse %s: %v", tc.dir, err)
		}
		findings := Evaluate(res.Workloads, cfg)
		if got := len(findings) == 0; got != tc.wantEmpty {
			t.Fatalf("%s: empty=%v, want %v (findings %v)", tc.dir, got, tc.wantEmpty, ids(findings))
		}
		if tc.wantEmpty {
			continue
		}
		var cut int
		for _, w := range res.Workloads {
			if TimelineFor(w, cfg).KillCutsDrain() {
				cut++
			}
		}
		if cut == 0 {
			t.Fatalf("%s: no workload has SIGKILL inside the drain span", tc.dir)
		}
	}
}

// The remaining tests cover the rules whose behaviour is not pinned by an
// acceptance criterion.

func TestNoPreStopAndTheDrainsItselfAnnotation(t *testing.T) {
	cfg := DefaultConfig()

	findings := evalFile(t, "no-prestop.yaml", cfg)
	f := only(t, findings, "NO_PRESTOP")
	if !strings.Contains(f.Message, "Service shop") {
		t.Errorf("message = %q, want the Service named", f.Message)
	}

	annotated := evalFile(t, "drains-itself.yaml", cfg)
	none(t, annotated, "NO_PRESTOP")
	if len(annotated) != 0 {
		t.Errorf("annotated workload should be clean, got %v", ids(annotated))
	}
}

func TestSidecarsWithoutPreStop(t *testing.T) {
	cfg := DefaultConfig()

	regular := evalFile(t, "sidecar.yaml", cfg)
	f := only(t, regular, "SIDECAR_EXITS_FIRST")
	if !strings.Contains(f.Message, `"envoy"`) {
		t.Errorf("message = %q, want the sidecar named", f.Message)
	}

	native := evalFile(t, "native-sidecar.yaml", cfg)
	f = only(t, native, "SIDECAR_EXITS_FIRST")
	if !strings.Contains(f.Message, "native-sidecar") {
		t.Errorf("message = %q, want the restartPolicy:Always init container reported as a native sidecar", f.Message)
	}
}

func TestPlainInitContainersAreNotSidecars(t *testing.T) {
	findings := evalYAML(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: migrate}
spec:
  replicas: 1
  template:
    metadata:
      labels: {app: migrate}
    spec:
      terminationGracePeriodSeconds: 30
      initContainers:
        - name: schema
          image: migrate:1
      containers:
        - name: app
          image: app:1
          command: ["/app"]
          lifecycle:
            preStop:
              sleep: {seconds: 10}
`, DefaultConfig())
	none(t, findings, "SIDECAR_EXITS_FIRST")
}

func TestNoPDB(t *testing.T) {
	cfg := DefaultConfig()
	findings := evalFile(t, "no-pdb.yaml", cfg)
	f := only(t, findings, "NO_PDB")
	if f.Line != 7 {
		t.Errorf("finding on line %d, want 7 (spec.replicas)", f.Line)
	}

	// A single replica cannot be protected by a budget, so the rule stays quiet.
	single := evalYAML(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: solo}
spec:
  replicas: 1
  template:
    metadata:
      labels: {app: solo}
    spec:
      containers:
        - name: app
          image: app:1
          command: ["/app"]
          lifecycle:
            preStop:
              sleep: {seconds: 10}
---
apiVersion: v1
kind: Service
metadata: {name: solo}
spec:
  selector: {app: solo}
`, cfg)
	none(t, single, "NO_PDB")
}

func TestShellEntrypointRule(t *testing.T) {
	cfg := DefaultConfig()
	f := only(t, evalFile(t, "shell-entrypoint.yaml", cfg), "SIGTERM_IGNORED_IMAGE")
	if !strings.Contains(f.Message, "node") {
		t.Errorf("message = %q, want the wrapped command named", f.Message)
	}

	cases := []struct {
		name string
		yaml string
		want bool
	}{
		{"exec form", `command: ["/app/server", "--port", "8080"]`, false},
		{"shell with exec", `command: ["/bin/sh", "-c", "exec /app/server"]`, false},
		{"shell without exec", `command: ["/bin/sh", "-c", "/app/server"]`, true},
		{"bash without exec", `command: ["bash", "-c", "./run.sh"]`, true},
		{"exec after a guard", `command: ["sh", "-c", "set -e; exec /app/server"]`, false},
		{"no command at all", `image: app:1`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			y := fmt.Sprintf(`
apiVersion: v1
kind: Pod
metadata: {name: p}
spec:
  containers:
    - name: app
      image: app:1
      %s
`, tc.yaml)
			findings := evalYAML(t, y, cfg)
			got := false
			for _, f := range findings {
				if f.Rule == "SIGTERM_IGNORED_IMAGE" {
					got = true
				}
			}
			if got != tc.want {
				t.Fatalf("SIGTERM_IGNORED_IMAGE fired=%v, want %v (findings %v)", got, tc.want, ids(findings))
			}
		})
	}
}

func TestRecreateStrategyIsReported(t *testing.T) {
	findings := evalYAML(t, `
apiVersion: apps/v1
kind: Deployment
metadata: {name: batchy}
spec:
  replicas: 4
  strategy:
    type: Recreate
  template:
    spec:
      terminationGracePeriodSeconds: 60
      containers:
        - name: app
          image: app:1
          command: ["/app"]
`, DefaultConfig())
	f := only(t, findings, "MAXUNAVAILABLE_TOO_HIGH")
	if !strings.Contains(f.Message, "Recreate") {
		t.Errorf("message = %q, want Recreate explained", f.Message)
	}
}

func TestDaemonSetPercentageIsJudgedWithoutAReplicaCount(t *testing.T) {
	cfg := DefaultConfig()
	all := evalYAML(t, `
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: node-agent}
spec:
  updateStrategy:
    rollingUpdate:
      maxUnavailable: 100%
  template:
    spec:
      terminationGracePeriodSeconds: 60
      containers:
        - name: agent
          image: agent:1
          command: ["/agent"]
`, cfg)
	only(t, all, "MAXUNAVAILABLE_TOO_HIGH")

	// An absolute number on a DaemonSet cannot be judged offline: the replica
	// count is however many nodes the cluster has.
	absolute := evalYAML(t, `
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: node-agent}
spec:
  updateStrategy:
    rollingUpdate:
      maxUnavailable: 3
  template:
    spec:
      terminationGracePeriodSeconds: 60
      containers:
        - name: agent
          image: agent:1
          command: ["/agent"]
`, cfg)
	none(t, absolute, "MAXUNAVAILABLE_TOO_HIGH")
}

func TestConfigFlagsChangeTheArithmetic(t *testing.T) {
	// The default drain budget clears this manifest; a longer measured drain
	// does not. That is the whole point of --min-drain being a flag.
	y := `
apiVersion: apps/v1
kind: Deployment
metadata: {name: api}
spec:
  replicas: 1
  template:
    metadata:
      labels: {app: api}
    spec:
      terminationGracePeriodSeconds: 20
      containers:
        - name: api
          image: api:1
          command: ["/api"]
          lifecycle:
            preStop:
              sleep: {seconds: 5}
---
apiVersion: v1
kind: Service
metadata: {name: api}
spec:
  selector: {app: api}
`
	none(t, evalYAML(t, y, DefaultConfig()), "GRACE_TOO_SHORT")

	long := DefaultConfig()
	long.MinDrain = 20
	only(t, evalYAML(t, y, long), "GRACE_TOO_SHORT")

	slow := DefaultConfig()
	slow.Propagation = 30
	only(t, evalYAML(t, y, slow), "GRACE_TOO_SHORT")
}

func TestIgnoreRuleSkipsTheCheckEntirely(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Ignore["GRACE_TOO_SHORT"] = true
	none(t, evalFile(t, "grace-short.yaml", cfg), "GRACE_TOO_SHORT")
}

func TestFindingsCarryWorkloadIdentity(t *testing.T) {
	f := only(t, evalFile(t, "grace-short.yaml", DefaultConfig()), "GRACE_TOO_SHORT")
	if f.Workload != "Deployment default/api" {
		t.Errorf("workload = %q", f.Workload)
	}
	if f.Target != "deployment/default/api" {
		t.Errorf("target = %q", f.Target)
	}
	if !strings.HasSuffix(f.File, "grace-short.yaml") {
		t.Errorf("file = %q", f.File)
	}
}

func TestEveryRuleHasMetadataAndIsReachable(t *testing.T) {
	seen := map[string]bool{}
	for _, r := range All() {
		if r.ID == "" || r.Title == "" || r.Help == "" {
			t.Errorf("rule %+v is missing metadata", r)
		}
		if r.ID != strings.ToUpper(r.ID) {
			t.Errorf("rule ID %q should be upper case", r.ID)
		}
		if seen[r.ID] {
			t.Errorf("duplicate rule ID %q", r.ID)
		}
		seen[r.ID] = true
		if _, ok := Lookup(r.ID); !ok {
			t.Errorf("Lookup(%q) failed", r.ID)
		}
	}
	if len(IDs()) != len(seen) {
		t.Errorf("IDs() returned %d entries for %d rules", len(IDs()), len(seen))
	}
	if _, ok := Lookup("NOPE"); ok {
		t.Error("Lookup of an unknown rule should fail")
	}

	// Every rule must fire somewhere in testdata, or it is untested.
	fired := map[string]bool{}
	for _, dir := range []string{"messy", "cases"} {
		srcs, err := parse.Collect([]string{filepath.Join("..", "..", "testdata", dir)})
		if err != nil {
			t.Fatalf("collect: %v", err)
		}
		for _, src := range srcs {
			res, err := parse.Parse([]parse.Source{src})
			if err != nil {
				continue // bad-tab.yaml is deliberately unparseable
			}
			for _, f := range Evaluate(res.Workloads, DefaultConfig()) {
				fired[f.Rule] = true
			}
		}
	}
	for id := range seen {
		if !fired[id] {
			t.Errorf("rule %s never fires on any fixture", id)
		}
	}
}
