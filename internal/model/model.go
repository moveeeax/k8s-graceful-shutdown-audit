// Package model holds the normalised shapes the rest of the tool works with:
// a Workload (a pod spec plus the few surrounding facts that matter for
// shutdown), and a Finding.
package model

import (
	"fmt"
	"sort"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/yamlpos"
)

// DefaultGracePeriod is the kubelet default when terminationGracePeriodSeconds
// is unset. Rules use it so an absent field is audited like an explicit 30.
const DefaultGracePeriod = 30

// Severity orders findings. Errors are shutdown arithmetic that cannot close;
// warnings are races that depend on cluster timing.
type Severity int

// Severity levels, ordered so that a threshold comparison works.
const (
	SevInfo Severity = iota
	SevWarning
	SevError
)

func (s Severity) String() string {
	switch s {
	case SevError:
		return "error"
	case SevWarning:
		return "warning"
	default:
		return "info"
	}
}

// ParseSeverity accepts the names used on the command line.
func ParseSeverity(s string) (Severity, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "info", "note":
		return SevInfo, nil
	case "warning", "warn":
		return SevWarning, nil
	case "error", "err":
		return SevError, nil
	}
	return SevInfo, fmt.Errorf("unknown severity %q (want info, warning or error)", s)
}

// Finding is one rule firing on one workload.
type Finding struct {
	Rule     string   `json:"rule"`
	Severity Severity `json:"-"`
	Level    string   `json:"severity"`
	Message  string   `json:"message"`
	Workload string   `json:"workload"`
	Target   string   `json:"target"`
	File     string   `json:"file,omitempty"`
	Line     int      `json:"line,omitempty"`
	Snippet  string   `json:"snippet,omitempty"`
	Waived   bool     `json:"waived,omitempty"`
	Reason   string   `json:"waiver_reason,omitempty"`
}

// ContainerRole distinguishes the containers whose shutdown behaviour differs.
type ContainerRole string

// Container roles. The first regular container is treated as the one serving
// traffic; later ones are sidecars.
const (
	RoleMain    ContainerRole = "container"
	RoleSidecar ContainerRole = "sidecar"
	// RoleNativeSidecar is an init container with restartPolicy: Always, the
	// 1.28+ sidecar form. It is torn down after the main containers, which is
	// exactly why it needs its own drain handling.
	RoleNativeSidecar ContainerRole = "native-sidecar"
)

// Container is a container plus where it sits in the document.
type Container struct {
	corev1.Container
	Role  ContainerRole
	Index int
	// Path is the document path to this container, used to resolve lines.
	Path []any
}

// Workload is a pod-carrying object, flattened so every rule sees the same
// shape whether the pod spec came from a Deployment, a CronJob or a bare Pod.
type Workload struct {
	Kind        string
	Name        string
	Namespace   string
	File        string
	Doc         *yamlpos.Doc
	PodPath     []any
	Spec        corev1.PodSpec
	PodLabels   map[string]string
	Annotations map[string]string

	Replicas    int32
	ReplicasSet bool

	MaxUnavailable     *intstr.IntOrString
	MaxUnavailablePath []any
	Strategy           string

	// Filled in after every document is parsed, because "is anything routing
	// traffic to this pod?" cannot be answered from the pod spec alone.
	Services []string
	HasPDB   bool
	PDBs     []string
}

// Ref is the human name of a workload, used in output and in waivers.
func (w *Workload) Ref() string {
	ns := w.Namespace
	if ns == "" {
		ns = "default"
	}
	return fmt.Sprintf("%s %s/%s", w.Kind, ns, w.Name)
}

// Target is the waiver-matching form: kind/namespace/name, lowercased kind.
func (w *Workload) Target() string {
	ns := w.Namespace
	if ns == "" {
		ns = "default"
	}
	return fmt.Sprintf("%s/%s/%s", strings.ToLower(w.Kind), ns, w.Name)
}

// ServiceBacked reports whether a Service selects this pod. Several rules only
// make sense when something is routing traffic at it.
func (w *Workload) ServiceBacked() bool { return len(w.Services) > 0 }

// Grace is the effective terminationGracePeriodSeconds, including the kubelet
// default when the field is absent.
func (w *Workload) Grace() int {
	if w.Spec.TerminationGracePeriodSeconds == nil {
		return DefaultGracePeriod
	}
	return int(*w.Spec.TerminationGracePeriodSeconds)
}

// GraceExplicit distinguishes "set to 30" from "defaulted to 30", which changes
// where a finding is anchored.
func (w *Workload) GraceExplicit() bool {
	return w.Spec.TerminationGracePeriodSeconds != nil
}

// Line resolves a path relative to the pod spec.
func (w *Workload) Line(rel ...any) int {
	if w.Doc == nil {
		return 0
	}
	return w.Doc.Line(yamlpos.Path(w.PodPath, rel...)...)
}

// PodLine is the line of the pod spec itself, the fallback anchor for findings
// about something that is missing.
func (w *Workload) PodLine() int {
	if w.Doc == nil {
		return 0
	}
	return w.Doc.LineOr(w.Doc.Start(), w.PodPath...)
}

// AbsLine resolves a path from the document root (for fields outside the pod
// spec, like spec.replicas or the rolling update strategy).
func (w *Workload) AbsLine(path ...any) int {
	if w.Doc == nil {
		return 0
	}
	return w.Doc.Line(path...)
}

// Snippet quotes a source line.
func (w *Workload) Snippet(line int) string {
	if w.Doc == nil {
		return ""
	}
	return w.Doc.Snippet(line)
}

// Containers returns main containers, sidecars and native sidecars in the order
// Kubernetes starts them, each tagged with its role and document path.
//
// The first regular container is treated as the one serving traffic and the
// rest as sidecars. That is a heuristic, but it matches how charts are written
// and it is the only signal available from a manifest.
func (w *Workload) Containers() []Container {
	out := make([]Container, 0, len(w.Spec.Containers)+len(w.Spec.InitContainers))
	for i, c := range w.Spec.InitContainers {
		if c.RestartPolicy == nil || *c.RestartPolicy != corev1.ContainerRestartPolicyAlways {
			continue // a plain init container is long gone before shutdown
		}
		out = append(out, Container{
			Container: c,
			Role:      RoleNativeSidecar,
			Index:     i,
			Path:      yamlpos.Path(w.PodPath, "initContainers", i),
		})
	}
	for i, c := range w.Spec.Containers {
		role := RoleSidecar
		if i == 0 {
			role = RoleMain
		}
		out = append(out, Container{
			Container: c,
			Role:      role,
			Index:     i,
			Path:      yamlpos.Path(w.PodPath, "containers", i),
		})
	}
	return out
}

// SortFindings puts findings in the order a reader scans a file: by file, then
// line, then rule, so output is stable enough for golden tests.
func SortFindings(f []Finding) {
	sort.SliceStable(f, func(i, j int) bool {
		if f[i].File != f[j].File {
			return f[i].File < f[j].File
		}
		if f[i].Line != f[j].Line {
			return f[i].Line < f[j].Line
		}
		if f[i].Workload != f[j].Workload {
			return f[i].Workload < f[j].Workload
		}
		return f[i].Rule < f[j].Rule
	})
}
