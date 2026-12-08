// Package yamlpos keeps a parsed YAML document around so findings can point at
// the exact line that caused them.
//
// Typed decoding (sigs.k8s.io/yaml) throws positions away: it converts YAML to
// JSON and hands you a struct. So every document is parsed twice -- once into
// Kubernetes types for the rules, and once into a yaml.Node tree kept here, so
// a rule can ask "which line is spec.template.spec.terminationGracePeriodSeconds
// on?" and get an answer worth printing in a pull-request comment.
package yamlpos

import (
	"fmt"
	"strings"

	"gopkg.in/yaml.v3"
)

// Doc is one YAML document plus the source text it came from.
type Doc struct {
	File  string
	root  *yaml.Node
	lines []string
	start int
}

// New builds a Doc from a document node and the full source text of the file.
func New(file string, doc *yaml.Node, source string) *Doc {
	d := &Doc{File: file, lines: strings.Split(source, "\n"), start: 1}
	if doc == nil {
		return d
	}
	if doc.Kind == yaml.DocumentNode && len(doc.Content) > 0 {
		d.root = doc.Content[0]
	} else {
		d.root = doc
	}
	if d.root != nil {
		d.start = d.root.Line
	}
	return d
}

// Start is the first line of the document, used as a fallback position for
// findings about a field that is absent (and therefore has no line of its own).
func (d *Doc) Start() int { return d.start }

// Line resolves a path through the document and returns the line of the value
// it names. Path elements are strings for mapping keys and ints for sequence
// indexes: Line("spec", "containers", 0, "lifecycle").
//
// It reports the line of the *key* for mapping entries, which is what a reader
// expects to see underlined, and 0 when the path does not resolve.
func (d *Doc) Line(path ...any) int {
	n := d.root
	line := 0
	for _, p := range path {
		if n == nil {
			return 0
		}
		switch key := p.(type) {
		case string:
			k, v := mapEntry(n, key)
			if v == nil {
				return 0
			}
			line, n = k.Line, v
		case int:
			if n.Kind != yaml.SequenceNode || key < 0 || key >= len(n.Content) {
				return 0
			}
			n = n.Content[key]
			line = n.Line
		default:
			return 0
		}
	}
	return line
}

// LineOr is Line with a fallback for paths that do not resolve, so callers can
// anchor a "this field is missing" finding on the enclosing block.
func (d *Doc) LineOr(fallback int, path ...any) int {
	if l := d.Line(path...); l > 0 {
		return l
	}
	return fallback
}

// FirstLine returns the line of the first path that resolves, else fallback.
// Useful when a rule can be anchored on several fields of decreasing precision.
func (d *Doc) FirstLine(fallback int, paths ...[]any) int {
	for _, p := range paths {
		if l := d.Line(p...); l > 0 {
			return l
		}
	}
	return fallback
}

// Snippet returns the trimmed source text of a line, so a finding can quote the
// YAML that caused it instead of describing it.
func (d *Doc) Snippet(line int) string {
	if line < 1 || line > len(d.lines) {
		return ""
	}
	return strings.TrimSpace(d.lines[line-1])
}

func mapEntry(n *yaml.Node, key string) (k, v *yaml.Node) {
	if n.Kind == yaml.DocumentNode && len(n.Content) > 0 {
		n = n.Content[0]
	}
	if n.Kind != yaml.MappingNode {
		return nil, nil
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key {
			return n.Content[i], n.Content[i+1]
		}
	}
	return nil, nil
}

// Path is a small helper for building a path from a prefix plus extra elements
// without the usual append-aliasing bug.
func Path(prefix []any, extra ...any) []any {
	out := make([]any, 0, len(prefix)+len(extra))
	out = append(out, prefix...)
	out = append(out, extra...)
	return out
}

// String renders a path the way a human would write it, for error messages.
func String(path []any) string {
	var b strings.Builder
	for _, p := range path {
		switch v := p.(type) {
		case string:
			if b.Len() > 0 {
				b.WriteByte('.')
			}
			b.WriteString(v)
		case int:
			fmt.Fprintf(&b, "[%d]", v)
		}
	}
	return b.String()
}
