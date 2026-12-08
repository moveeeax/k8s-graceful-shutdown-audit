// Package parse turns a pile of YAML into normalised workloads.
//
// Every document is decoded twice on purpose: once with sigs.k8s.io/yaml into
// the upstream Kubernetes structs (so the rules read real typed fields and not
// map[string]any), and once with gopkg.in/yaml.v3 into a node tree (so every
// finding carries a line number). Non-workload kinds are skipped quietly --
// a manifest directory is full of ConfigMaps and CRs nobody asked about.
package parse

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/yamlpos"
)

// Source is one YAML stream: a file on disk, stdin, or rendered Helm output.
type Source struct {
	Name string
	Data string
}

// Error is an unparseable document. It always names a file and, where the YAML
// parser gave one up, a line -- exit code 2 is useless without it.
type Error struct {
	File string
	Line int
	Msg  string
}

func (e *Error) Error() string {
	if e.Line > 0 {
		return fmt.Sprintf("%s:%d: %s", e.File, e.Line, e.Msg)
	}
	return fmt.Sprintf("%s: %s", e.File, e.Msg)
}

// Result is everything the rules need from a set of manifests.
type Result struct {
	Workloads []*model.Workload
	Services  []serviceRef
	PDBs      []pdbRef
	Documents int
	Skipped   int
}

type serviceRef struct {
	Name      string
	Namespace string
	Selector  map[string]string
}

type pdbRef struct {
	Name      string
	Namespace string
	Selector  map[string]string
}

var yamlExt = map[string]bool{".yaml": true, ".yml": true}

// Collect expands command-line paths into sources. Directories are walked for
// .yaml/.yml files; hidden directories and vendor trees are left alone.
func Collect(paths []string) ([]Source, error) {
	if len(paths) == 0 {
		paths = []string{"."}
	}
	var out []Source
	seen := map[string]bool{}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			if err := appendFile(&out, seen, p); err != nil {
				return nil, err
			}
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			name := d.Name()
			if d.IsDir() {
				if path != p && (strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules") {
					return fs.SkipDir
				}
				return nil
			}
			// Dotfiles are configuration, not manifests: picking up
			// .k8s-shutdown-audit.yml as input would audit the waiver file.
			if strings.HasPrefix(name, ".") {
				return nil
			}
			if !yamlExt[strings.ToLower(filepath.Ext(name))] {
				return nil
			}
			return appendFile(&out, seen, path)
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func appendFile(out *[]Source, seen map[string]bool, path string) error {
	clean := filepath.Clean(path)
	if seen[clean] {
		return nil
	}
	seen[clean] = true
	b, err := os.ReadFile(clean)
	if err != nil {
		return err
	}
	*out = append(*out, Source{Name: clean, Data: string(b)})
	return nil
}

// ReadStream reads a rendered manifest stream (helm template | ...).
func ReadStream(name string, r io.Reader) (Source, error) {
	b, err := io.ReadAll(r)
	if err != nil {
		return Source{}, err
	}
	return Source{Name: name, Data: string(b)}, nil
}

var yamlErrLine = regexp.MustCompile(`line (\d+):`)

// Parse decodes every source and links workloads to the Services and
// PodDisruptionBudgets that select them.
func Parse(sources []Source) (*Result, error) {
	res := &Result{}
	for _, src := range sources {
		dec := yaml.NewDecoder(strings.NewReader(src.Data))
		for {
			var node yaml.Node
			err := dec.Decode(&node)
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, &Error{File: src.Name, Line: errLine(err), Msg: cleanYAMLErr(err)}
			}
			if node.Kind == yaml.DocumentNode && len(node.Content) == 0 {
				continue
			}
			res.Documents++
			if err := parseDoc(res, src, &node); err != nil {
				return nil, err
			}
		}
	}
	link(res)
	return res, nil
}

func errLine(err error) int {
	if m := yamlErrLine.FindStringSubmatch(err.Error()); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}

func cleanYAMLErr(err error) string {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "yaml: ")
	if m := yamlErrLine.FindStringIndex(msg); m != nil && m[0] == 0 {
		msg = strings.TrimSpace(msg[m[1]:])
	}
	return msg
}

type typeMeta struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   metav1.ObjectMeta `json:"metadata"`
}

func parseDoc(res *Result, src Source, node *yaml.Node) error {
	raw, err := yaml.Marshal(node)
	if err != nil {
		return &Error{File: src.Name, Line: node.Line, Msg: err.Error()}
	}
	var tm typeMeta
	if err := sigsyaml.Unmarshal(raw, &tm); err != nil {
		// A document that is not a mapping (a stray list, a plain scalar) is
		// not a workload; it is also not worth failing the run over.
		res.Skipped++
		return nil
	}
	if tm.Kind == "" {
		res.Skipped++
		return nil
	}
	doc := yamlpos.New(src.Name, node, src.Data)

	switch tm.Kind {
	case "Service":
		var o corev1.Service
		if err := decode(src, node, raw, &o); err != nil {
			return err
		}
		if len(o.Spec.Selector) > 0 {
			res.Services = append(res.Services, serviceRef{o.Name, ns(o.Namespace), o.Spec.Selector})
		}
		return nil
	case "PodDisruptionBudget":
		var o policyv1.PodDisruptionBudget
		if err := decode(src, node, raw, &o); err != nil {
			return err
		}
		if o.Spec.Selector != nil && len(o.Spec.Selector.MatchLabels) > 0 {
			res.PDBs = append(res.PDBs, pdbRef{o.Name, ns(o.Namespace), o.Spec.Selector.MatchLabels})
		}
		return nil
	}

	w, err := workload(src, node, raw, doc, tm)
	if err != nil {
		return err
	}
	if w == nil {
		res.Skipped++
		return nil
	}
	res.Workloads = append(res.Workloads, w)
	return nil
}

func decode(src Source, node *yaml.Node, raw []byte, into any) error {
	if err := sigsyaml.Unmarshal(raw, into); err != nil {
		return &Error{File: src.Name, Line: node.Line, Msg: err.Error()}
	}
	return nil
}

//nolint:gocyclo // one case per workload kind reads better than a reflection trick
func workload(src Source, node *yaml.Node, raw []byte, doc *yamlpos.Doc, tm typeMeta) (*model.Workload, error) {
	base := func(spec corev1.PodSpec, podPath []any, meta metav1.ObjectMeta) *model.Workload {
		return &model.Workload{
			Kind:        tm.Kind,
			Name:        tm.Metadata.Name,
			Namespace:   ns(tm.Metadata.Namespace),
			File:        src.Name,
			Doc:         doc,
			PodPath:     podPath,
			Spec:        spec,
			PodLabels:   meta.Labels,
			Annotations: meta.Annotations,
			Replicas:    1,
		}
	}
	tmplPath := []any{"spec", "template", "spec"}

	switch tm.Kind {
	case "Pod":
		var o corev1.Pod
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		w := base(o.Spec, []any{"spec"}, o.ObjectMeta)
		return w, nil

	case "Deployment":
		var o appsv1.Deployment
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		w := base(o.Spec.Template.Spec, tmplPath, o.Spec.Template.ObjectMeta)
		if o.Spec.Replicas != nil {
			w.Replicas, w.ReplicasSet = *o.Spec.Replicas, true
		}
		w.Strategy = string(o.Spec.Strategy.Type)
		if w.Strategy == "" {
			w.Strategy = string(appsv1.RollingUpdateDeploymentStrategyType)
		}
		if ru := o.Spec.Strategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
			w.MaxUnavailable = ru.MaxUnavailable
			w.MaxUnavailablePath = []any{"spec", "strategy", "rollingUpdate", "maxUnavailable"}
		}
		return w, nil

	case "StatefulSet":
		var o appsv1.StatefulSet
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		w := base(o.Spec.Template.Spec, tmplPath, o.Spec.Template.ObjectMeta)
		if o.Spec.Replicas != nil {
			w.Replicas, w.ReplicasSet = *o.Spec.Replicas, true
		}
		w.Strategy = string(o.Spec.UpdateStrategy.Type)
		if ru := o.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
			w.MaxUnavailable = ru.MaxUnavailable
			w.MaxUnavailablePath = []any{"spec", "updateStrategy", "rollingUpdate", "maxUnavailable"}
		}
		return w, nil

	case "DaemonSet":
		var o appsv1.DaemonSet
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		w := base(o.Spec.Template.Spec, tmplPath, o.Spec.Template.ObjectMeta)
		w.Replicas, w.ReplicasSet = 0, false // one per node; unknown from a manifest
		w.Strategy = string(o.Spec.UpdateStrategy.Type)
		if ru := o.Spec.UpdateStrategy.RollingUpdate; ru != nil && ru.MaxUnavailable != nil {
			w.MaxUnavailable = ru.MaxUnavailable
			w.MaxUnavailablePath = []any{"spec", "updateStrategy", "rollingUpdate", "maxUnavailable"}
		}
		return w, nil

	case "ReplicaSet":
		var o appsv1.ReplicaSet
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		w := base(o.Spec.Template.Spec, tmplPath, o.Spec.Template.ObjectMeta)
		if o.Spec.Replicas != nil {
			w.Replicas, w.ReplicasSet = *o.Spec.Replicas, true
		}
		return w, nil

	case "Job":
		var o batchv1.Job
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		return base(o.Spec.Template.Spec, tmplPath, o.Spec.Template.ObjectMeta), nil

	case "CronJob":
		var o batchv1.CronJob
		if err := decode(src, node, raw, &o); err != nil {
			return nil, err
		}
		path := []any{"spec", "jobTemplate", "spec", "template", "spec"}
		return base(o.Spec.JobTemplate.Spec.Template.Spec, path, o.Spec.JobTemplate.Spec.Template.ObjectMeta), nil
	}
	return nil, nil
}

func link(res *Result) {
	for _, w := range res.Workloads {
		for _, s := range res.Services {
			if s.Namespace == ns(w.Namespace) && subset(s.Selector, w.PodLabels) {
				w.Services = append(w.Services, s.Name)
			}
		}
		for _, p := range res.PDBs {
			if p.Namespace == ns(w.Namespace) && subset(p.Selector, w.PodLabels) {
				w.HasPDB = true
				w.PDBs = append(w.PDBs, p.Name)
			}
		}
	}
}

func subset(selector, labels map[string]string) bool {
	if len(selector) == 0 {
		return false
	}
	for k, v := range selector {
		if labels[k] != v {
			return false
		}
	}
	return true
}

func ns(s string) string {
	if s == "" {
		return "default"
	}
	return s
}

// IntOrPercent renders an IntOrString the way it was written, for messages.
func IntOrPercent(v *intstr.IntOrString) string {
	if v == nil {
		return ""
	}
	if v.Type == intstr.String {
		return v.StrVal
	}
	return strconv.Itoa(int(v.IntVal))
}
