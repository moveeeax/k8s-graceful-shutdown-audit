// Package app is the CLI, kept out of main so the whole thing can be tested
// through Run() with real fixtures and a real exit code.
package app

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/cluster"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/kustomize"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/report"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/rules"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/waiver"
)

// Version is overridden at build time with -ldflags.
var Version = "dev"

// Exit codes. Anything that is not a finding is a 2, so CI can tell "your
// manifests are wrong" apart from "the tool could not read them".
const (
	ExitClean    = 0
	ExitFindings = 1
	ExitError    = 2
)

type options struct {
	format       string
	minDrain     int
	propagation  int
	severity     string
	failSeverity string
	ignore       stringList
	timelineOnly bool
	stdin        bool
	kustomizeDir string
	useCluster   bool
	namespace    string
	kubeconfig   string
	kubecontext  string
	configPath   string
	noWaivers    bool
	listRules    bool
	showVersion  bool
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if p := strings.TrimSpace(part); p != "" {
			*s = append(*s, p)
		}
	}
	return nil
}

// Deps are the seams the tests replace.
type Deps struct {
	Lister    cluster.Lister
	Kustomize kustomize.Runner
	Stdin     io.Reader
	WorkDir   string
}

// Run executes one audit and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer, deps Deps) int {
	var opt options
	fs := flag.NewFlagSet("k8s-graceful-shutdown-audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opt.format, "format", "table", "output format: table, json or sarif")
	fs.IntVar(&opt.minDrain, "min-drain", 5, "seconds the app needs to finish in-flight requests")
	fs.IntVar(&opt.propagation, "endpoint-propagation", 5, "assumed seconds for endpoint removal to reach every kube-proxy")
	fs.StringVar(&opt.severity, "severity", "info", "minimum severity to report: info, warning or error")
	fs.StringVar(&opt.failSeverity, "fail-severity", "warning", "minimum severity that makes the run exit 1")
	fs.Var(&opt.ignore, "ignore-rule", "rule ID to skip (repeatable, comma-separated)")
	fs.BoolVar(&opt.timelineOnly, "timeline-only", false, "print the shutdown timeline per workload and nothing else")
	fs.BoolVar(&opt.stdin, "stdin", false, "read manifests from stdin (helm template | ...)")
	fs.StringVar(&opt.kustomizeDir, "kustomize", "", "render a kustomize directory and audit the result")
	fs.BoolVar(&opt.useCluster, "cluster", false, "audit live workloads from the current kubecontext")
	fs.StringVar(&opt.namespace, "namespace", "", "namespace for --cluster (default: all namespaces)")
	fs.StringVar(&opt.kubeconfig, "kubeconfig", "", "explicit kubeconfig path for --cluster")
	fs.StringVar(&opt.kubecontext, "context", "", "kubecontext for --cluster")
	fs.StringVar(&opt.configPath, "config", "", "waiver file (default: .k8s-shutdown-audit.yml if present)")
	fs.BoolVar(&opt.noWaivers, "no-waivers", false, "ignore the waiver file")
	fs.BoolVar(&opt.listRules, "list-rules", false, "print the rule table and exit")
	fs.BoolVar(&opt.showVersion, "version", false, "print the version and exit")
	fs.Usage = func() { usage(stderr, fs) }

	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return ExitClean
		}
		return ExitError
	}
	if opt.showVersion {
		fmt.Fprintf(stdout, "k8s-graceful-shutdown-audit %s\n", Version)
		return ExitClean
	}
	if opt.listRules {
		listRules(stdout)
		return ExitClean
	}

	minSev, err := model.ParseSeverity(opt.severity)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return ExitError
	}
	failSev, err := model.ParseSeverity(opt.failSeverity)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return ExitError
	}
	switch opt.format {
	case "table", "json", "sarif":
	default:
		fmt.Fprintf(stderr, "error: unknown format %q (want table, json or sarif)\n", opt.format)
		return ExitError
	}
	if opt.timelineOnly && opt.format == "sarif" {
		fmt.Fprintln(stderr, "error: --timeline-only has no SARIF representation; use --format table or json")
		return ExitError
	}
	if opt.minDrain < 0 || opt.propagation < 0 {
		fmt.Fprintln(stderr, "error: --min-drain and --endpoint-propagation cannot be negative")
		return ExitError
	}

	cfg := rules.Config{MinDrain: opt.minDrain, Propagation: opt.propagation, Ignore: map[string]bool{}}
	known := map[string]bool{}
	for _, id := range rules.IDs() {
		known[id] = true
	}
	for _, id := range opt.ignore {
		if !known[id] {
			fmt.Fprintf(stderr, "error: unknown rule %q (see --list-rules)\n", id)
			return ExitError
		}
		cfg.Ignore[id] = true
	}

	sources, err := gather(opt, deps, fs.Args())
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return ExitError
	}
	if len(sources) == 0 {
		fmt.Fprintln(stderr, "error: no YAML manifests found")
		return ExitError
	}

	res, err := parse.Parse(sources)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return ExitError
	}

	findings := rules.Evaluate(res.Workloads, cfg)

	var unused []report.WaiverOut
	if !opt.noWaivers {
		path := opt.configPath
		if path == "" {
			dir := deps.WorkDir
			if dir == "" {
				dir = "."
			}
			path = waiver.Find(dir)
		}
		if path != "" {
			set, err := waiver.Load(path, rules.IDs())
			if err != nil {
				fmt.Fprintf(stderr, "error: %v\n", err)
				return ExitError
			}
			set.Apply(findings)
			for _, w := range set.Unused() {
				unused = append(unused, report.WaiverOut{Rule: w.Rule, Workload: w.Target(), Reason: w.Reason})
			}
		}
	}

	findings = filterSeverity(findings, minSev)
	sum := report.Summarise(findings, len(sources), res.Documents, len(res.Workloads))

	if err := emit(stdout, opt, cfg, res, findings, unused, sum); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return ExitError
	}

	for _, f := range findings {
		if !f.Waived && f.Severity >= failSev {
			return ExitFindings
		}
	}
	return ExitClean
}

func emit(stdout io.Writer, opt options, cfg rules.Config, res *parse.Result,
	findings []model.Finding, unused []report.WaiverOut, sum report.Summary) error {
	timelines := timelineOuts(res, cfg)

	switch {
	case opt.timelineOnly && opt.format == "json":
		return report.JSON(stdout, nil, timelines, unused, sum)
	case opt.timelineOnly:
		for _, w := range res.Workloads {
			t := rules.TimelineFor(w, cfg)
			if err := t.Render(stdout); err != nil {
				return err
			}
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		_, err := fmt.Fprintln(stdout, sum.Line())
		return err
	case opt.format == "json":
		return report.JSON(stdout, findings, timelines, unused, sum)
	case opt.format == "sarif":
		return report.SARIF(stdout, findings, Version)
	default:
		return report.Table(stdout, findings, sum)
	}
}

func timelineOuts(res *parse.Result, cfg rules.Config) []report.TimelineOut {
	out := make([]report.TimelineOut, 0, len(res.Workloads))
	for _, w := range res.Workloads {
		t := rules.TimelineFor(w, cfg)
		out = append(out, report.TimelineOut{
			Workload:      t.Ref,
			Grace:         t.Grace,
			PreStop:       t.PreStop(),
			PreStopKind:   string(t.Hook.Kind),
			Propagation:   t.Propagation,
			MinDrain:      t.MinDrain,
			DrainStart:    t.DrainStart(),
			DrainDeadline: t.DrainDeadline(),
			Available:     t.Available(),
			KillCutsDrain: t.KillCutsDrain(),
			Verdict:       t.Verdict(),
		})
	}
	return out
}

func gather(opt options, deps Deps, paths []string) ([]parse.Source, error) {
	modes := 0
	for _, on := range []bool{opt.stdin, opt.kustomizeDir != "", opt.useCluster} {
		if on {
			modes++
		}
	}
	if modes > 1 {
		return nil, fmt.Errorf("--stdin, --kustomize and --cluster are mutually exclusive")
	}

	switch {
	case opt.stdin:
		in := deps.Stdin
		if in == nil {
			in = os.Stdin
		}
		src, err := parse.ReadStream("<stdin>", in)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(src.Data) == "" {
			return nil, fmt.Errorf("stdin was empty")
		}
		return []parse.Source{src}, nil

	case opt.kustomizeDir != "":
		src, err := kustomize.Build(context.Background(), opt.kustomizeDir, deps.Kustomize)
		if err != nil {
			return nil, err
		}
		return []parse.Source{src}, nil

	case opt.useCluster:
		lister := deps.Lister
		if lister == nil {
			c, err := cluster.New(opt.kubeconfig, opt.kubecontext)
			if err != nil {
				return nil, err
			}
			lister = c
		}
		return lister.List(context.Background(), opt.namespace)

	default:
		if len(paths) == 0 && deps.WorkDir != "" {
			paths = []string{deps.WorkDir}
		}
		return parse.Collect(paths)
	}
}

func filterSeverity(findings []model.Finding, minSev model.Severity) []model.Finding {
	if minSev == model.SevInfo {
		return findings
	}
	out := make([]model.Finding, 0, len(findings))
	for _, f := range findings {
		if f.Severity >= minSev {
			out = append(out, f)
		}
	}
	return out
}

func listRules(out io.Writer) {
	rs := rules.All()
	sort.Slice(rs, func(i, j int) bool { return rs[i].ID < rs[j].ID })
	for _, r := range rs {
		fmt.Fprintf(out, "%-28s %-8s %s\n", r.ID, r.Severity, r.Title)
	}
}

func usage(out io.Writer, fs *flag.FlagSet) {
	fmt.Fprint(out, `k8s-graceful-shutdown-audit - audit the pod shutdown path in Kubernetes manifests

Pod termination is concurrent: endpoint removal and SIGTERM start at the same
instant. This tool checks that the arithmetic closes --

    terminationGracePeriodSeconds >= max(preStop, endpoint propagation) + drain

-- and prints the timeline so the overlap is visible instead of inferred.

Usage:
  k8s-graceful-shutdown-audit [flags] [path ...]

Examples:
  k8s-graceful-shutdown-audit ./manifests
  k8s-graceful-shutdown-audit --min-drain 10 --format sarif > shutdown.sarif
  helm template ./chart | k8s-graceful-shutdown-audit --stdin --timeline-only

Exit codes:
  0  no findings at or above --fail-severity
  1  findings
  2  unreadable YAML, bad flags or a rejected waiver

Flags:
`)
	fs.PrintDefaults()
}
