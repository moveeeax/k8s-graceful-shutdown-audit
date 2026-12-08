package yamlpos

import (
	"testing"

	"gopkg.in/yaml.v3"
)

const src = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: api
spec:
  replicas: 3
  template:
    spec:
      terminationGracePeriodSeconds: 10
      containers:
        - name: api
          image: api:1
        - name: envoy
          lifecycle:
            preStop:
              exec:
                command: ["sleep", "5"]
`

func load(t *testing.T) *Doc {
	t.Helper()
	var node yaml.Node
	if err := yaml.Unmarshal([]byte(src), &node); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return New("deploy.yaml", &node, src)
}

func TestLine(t *testing.T) {
	d := load(t)
	cases := []struct {
		name string
		path []any
		want int
	}{
		{"top level key", []any{"kind"}, 2},
		{"nested key", []any{"spec", "replicas"}, 6},
		{"deep key", []any{"spec", "template", "spec", "terminationGracePeriodSeconds"}, 9},
		{"sequence item", []any{"spec", "template", "spec", "containers", 0}, 11},
		{"second sequence item", []any{"spec", "template", "spec", "containers", 1}, 13},
		{"key under sequence item", []any{"spec", "template", "spec", "containers", 1, "lifecycle", "preStop"}, 15},
		{"missing key", []any{"spec", "nope"}, 0},
		{"index out of range", []any{"spec", "template", "spec", "containers", 7}, 0},
		{"index into mapping", []any{"spec", 0}, 0},
		{"key into scalar", []any{"kind", "nope"}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := d.Line(tc.path...); got != tc.want {
				t.Fatalf("Line(%s) = %d, want %d", String(tc.path), got, tc.want)
			}
		})
	}
}

func TestLineOrAndFirstLine(t *testing.T) {
	d := load(t)
	if got := d.LineOr(99, "spec", "missing"); got != 99 {
		t.Fatalf("LineOr fallback = %d, want 99", got)
	}
	if got := d.LineOr(99, "spec", "replicas"); got != 6 {
		t.Fatalf("LineOr hit = %d, want 6", got)
	}
	got := d.FirstLine(99, []any{"spec", "missing"}, []any{"spec", "replicas"})
	if got != 6 {
		t.Fatalf("FirstLine = %d, want 6", got)
	}
	if got := d.FirstLine(42, []any{"nope"}); got != 42 {
		t.Fatalf("FirstLine fallback = %d, want 42", got)
	}
}

func TestSnippet(t *testing.T) {
	d := load(t)
	if got, want := d.Snippet(9), "terminationGracePeriodSeconds: 10"; got != want {
		t.Fatalf("Snippet(9) = %q, want %q", got, want)
	}
	if got := d.Snippet(0); got != "" {
		t.Fatalf("Snippet(0) = %q, want empty", got)
	}
	if got := d.Snippet(9999); got != "" {
		t.Fatalf("Snippet(9999) = %q, want empty", got)
	}
}

func TestStartOfEmptyDoc(t *testing.T) {
	d := New("empty.yaml", nil, "")
	if d.Start() != 1 {
		t.Fatalf("Start() = %d, want 1", d.Start())
	}
	if got := d.Line("anything"); got != 0 {
		t.Fatalf("Line on empty doc = %d, want 0", got)
	}
}

func TestPathDoesNotAliasPrefix(t *testing.T) {
	prefix := make([]any, 0, 8)
	prefix = append(prefix, "spec", "template", "spec")
	a := Path(prefix, "containers", 0)
	b := Path(prefix, "initContainers", 1)
	if String(a) != "spec.template.spec.containers[0]" {
		t.Fatalf("first path mutated: %s", String(a))
	}
	if String(b) != "spec.template.spec.initContainers[1]" {
		t.Fatalf("second path wrong: %s", String(b))
	}
}
