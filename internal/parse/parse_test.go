package parse

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func parseString(t *testing.T, name, data string) *Result {
	t.Helper()
	res, err := Parse([]Source{{Name: name, Data: data}})
	if err != nil {
		t.Fatalf("Parse(%s): %v", name, err)
	}
	return res
}

func TestParseKindsAndPodPaths(t *testing.T) {
	const manifests = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: d}
spec:
  template:
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: s}
spec:
  template:
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: ds}
spec:
  template:
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: cj}
spec:
  schedule: "* * * * *"
  jobTemplate:
    spec:
      template:
        spec:
          containers: [{name: c, image: i}]
---
apiVersion: batch/v1
kind: Job
metadata: {name: j}
spec:
  template:
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: v1
kind: Pod
metadata: {name: p}
spec:
  containers: [{name: c, image: i}]
---
apiVersion: v1
kind: ConfigMap
metadata: {name: cm}
data: {a: b}
`
	res := parseString(t, "all.yaml", manifests)
	if len(res.Workloads) != 6 {
		t.Fatalf("got %d workloads, want 6", len(res.Workloads))
	}
	if res.Skipped != 1 {
		t.Fatalf("got %d skipped, want 1 (the ConfigMap)", res.Skipped)
	}
	want := map[string]string{
		"Deployment":  "spec.template.spec",
		"StatefulSet": "spec.template.spec",
		"DaemonSet":   "spec.template.spec",
		"CronJob":     "spec.jobTemplate.spec.template.spec",
		"Job":         "spec.template.spec",
		"Pod":         "spec",
	}
	for _, w := range res.Workloads {
		if len(w.Spec.Containers) != 1 {
			t.Errorf("%s: got %d containers, want 1", w.Kind, len(w.Spec.Containers))
		}
		if got := pathString(w.PodPath); got != want[w.Kind] {
			t.Errorf("%s: pod path %q, want %q", w.Kind, got, want[w.Kind])
		}
		if w.Namespace != "default" {
			t.Errorf("%s: namespace %q, want default", w.Kind, w.Namespace)
		}
	}
}

func pathString(p []any) string {
	parts := make([]string, 0, len(p))
	for _, e := range p {
		if s, ok := e.(string); ok {
			parts = append(parts, s)
		}
	}
	return strings.Join(parts, ".")
}

func TestServiceAndPDBLinking(t *testing.T) {
	const manifests = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: api, namespace: shop}
spec:
  replicas: 2
  template:
    metadata:
      labels: {app: api, tier: web}
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: v1
kind: Service
metadata: {name: api, namespace: shop}
spec:
  selector: {app: api}
---
apiVersion: v1
kind: Service
metadata: {name: other-ns, namespace: elsewhere}
spec:
  selector: {app: api}
---
apiVersion: v1
kind: Service
metadata: {name: too-specific, namespace: shop}
spec:
  selector: {app: api, release: canary}
---
apiVersion: policy/v1
kind: PodDisruptionBudget
metadata: {name: api, namespace: shop}
spec:
  minAvailable: 1
  selector:
    matchLabels: {app: api}
`
	res := parseString(t, "shop.yaml", manifests)
	if len(res.Workloads) != 1 {
		t.Fatalf("got %d workloads, want 1", len(res.Workloads))
	}
	w := res.Workloads[0]
	if !w.ServiceBacked() {
		t.Fatal("deployment should be Service-backed")
	}
	if len(w.Services) != 1 || w.Services[0] != "api" {
		t.Fatalf("services = %v, want [api]; a selector with extra labels or another namespace must not match", w.Services)
	}
	if !w.HasPDB {
		t.Fatal("deployment should have a matching PDB")
	}
	if w.Replicas != 2 || !w.ReplicasSet {
		t.Fatalf("replicas = %d (set %v), want 2 set", w.Replicas, w.ReplicasSet)
	}
	if w.Ref() != "Deployment shop/api" {
		t.Fatalf("Ref() = %q", w.Ref())
	}
	if w.Target() != "deployment/shop/api" {
		t.Fatalf("Target() = %q", w.Target())
	}
}

func TestStrategyAndMaxUnavailable(t *testing.T) {
	const manifests = `
apiVersion: apps/v1
kind: Deployment
metadata: {name: d}
spec:
  strategy:
    type: RollingUpdate
    rollingUpdate:
      maxUnavailable: 50%
  template:
    spec:
      containers: [{name: c, image: i}]
---
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: ds}
spec:
  updateStrategy:
    rollingUpdate:
      maxUnavailable: 100%
  template:
    spec:
      containers: [{name: c, image: i}]
`
	res := parseString(t, "strategy.yaml", manifests)
	d, ds := res.Workloads[0], res.Workloads[1]
	if IntOrPercent(d.MaxUnavailable) != "50%" {
		t.Fatalf("deployment maxUnavailable = %q", IntOrPercent(d.MaxUnavailable))
	}
	if pathString(d.MaxUnavailablePath) != "spec.strategy.rollingUpdate.maxUnavailable" {
		t.Fatalf("deployment path = %q", pathString(d.MaxUnavailablePath))
	}
	if IntOrPercent(ds.MaxUnavailable) != "100%" {
		t.Fatalf("daemonset maxUnavailable = %q", IntOrPercent(ds.MaxUnavailable))
	}
	if ds.ReplicasSet {
		t.Fatal("a DaemonSet has no replica count in a manifest; ReplicasSet must be false")
	}
	if pathString(ds.MaxUnavailablePath) != "spec.updateStrategy.rollingUpdate.maxUnavailable" {
		t.Fatalf("daemonset path = %q", pathString(ds.MaxUnavailablePath))
	}
}

func TestGraceDefault(t *testing.T) {
	res := parseString(t, "p.yaml", "apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nspec:\n  containers: [{name: c, image: i}]\n")
	w := res.Workloads[0]
	if w.GraceExplicit() {
		t.Fatal("grace should not be explicit")
	}
	if w.Grace() != 30 {
		t.Fatalf("Grace() = %d, want the kubelet default 30", w.Grace())
	}
}

func TestTabIndentationReportsFileAndLine(t *testing.T) {
	_, err := Parse([]Source{{Name: "bad.yaml", Data: "a: 1\nb:\n\t- c\n"}})
	if err == nil {
		t.Fatal("want an error for tab-indented YAML")
	}
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *parse.Error", err)
	}
	if pe.File != "bad.yaml" {
		t.Errorf("file = %q, want bad.yaml", pe.File)
	}
	if pe.Line != 3 {
		t.Errorf("line = %d, want 3", pe.Line)
	}
	if strings.Contains(pe.Error(), "line 3: line 3") {
		t.Errorf("message repeats the line number: %s", pe.Error())
	}
	if !strings.HasPrefix(pe.Error(), "bad.yaml:3: ") {
		t.Errorf("message = %q, want it to start with file:line", pe.Error())
	}
}

func TestEmptyAndNonMappingDocumentsAreSkipped(t *testing.T) {
	res := parseString(t, "odd.yaml", "---\n\n---\n- just\n- a list\n---\n\"a string\"\n---\n# only a comment\n")
	if len(res.Workloads) != 0 {
		t.Fatalf("got %d workloads, want 0", len(res.Workloads))
	}
}

func TestCollectWalksDirectories(t *testing.T) {
	srcs, err := Collect([]string{filepath.Join("..", "..", "testdata", "clean")})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(srcs) != 2 {
		t.Fatalf("got %d sources, want 2", len(srcs))
	}
	for _, s := range srcs {
		if !strings.HasSuffix(s.Name, ".yaml") {
			t.Errorf("unexpected source %q", s.Name)
		}
		if s.Data == "" {
			t.Errorf("source %q is empty", s.Name)
		}
	}
}

func TestCollectDeduplicatesAndRejectsMissing(t *testing.T) {
	p := filepath.Join("..", "..", "testdata", "clean", "api.yaml")
	srcs, err := Collect([]string{p, p})
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(srcs) != 1 {
		t.Fatalf("got %d sources, want 1 after dedup", len(srcs))
	}
	if _, err := Collect([]string{"does-not-exist.yaml"}); err == nil {
		t.Fatal("want an error for a missing path")
	}
}

func TestReadStream(t *testing.T) {
	src, err := ReadStream("<stdin>", strings.NewReader("kind: Pod\n"))
	if err != nil {
		t.Fatalf("ReadStream: %v", err)
	}
	if src.Name != "<stdin>" || src.Data != "kind: Pod\n" {
		t.Fatalf("got %+v", src)
	}
}
