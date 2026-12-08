// Package rules holds the shutdown checks. Every rule is a pure function from
// a normalised Workload to findings, which is why they are easy to table-test
// against fixtures and why none of them needs a cluster.
package rules

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/model"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/timeline"
	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/yamlpos"
)

// DrainsEndpointsAnnotation marks a pod whose app removes itself from load
// balancing on SIGTERM, so it genuinely does not need a preStop sleep.
const DrainsEndpointsAnnotation = "shutdown-audit.k8s.io/drains-endpoints"

// Config is the cluster-specific arithmetic the rules depend on. Both defaults
// are guesses that every cluster gets to override, because endpoint
// propagation and real drain time are properties of a deployment, not of YAML.
type Config struct {
	MinDrain    int
	Propagation int
	Ignore      map[string]bool
}

// DefaultConfig matches the flag defaults.
func DefaultConfig() Config {
	return Config{MinDrain: 5, Propagation: 5, Ignore: map[string]bool{}}
}

// Rule is one check plus the metadata SARIF consumers want.
type Rule struct {
	ID       string
	Severity model.Severity
	Title    string
	Help     string
	check    func(*model.Workload, Config) []model.Finding
}

// All returns every rule in a stable order.
func All() []Rule {
	return []Rule{
		{
			ID:       "NO_PRESTOP",
			Severity: model.SevWarning,
			Title:    "Service-backed container has no preStop hook",
			Help: "Endpoint removal and SIGTERM start at the same instant, so without a preStop " +
				"sleep the container is torn down while kube-proxy is still routing to it. Add a " +
				"preStop sleep of at least the endpoint propagation delay, or annotate the pod with " +
				DrainsEndpointsAnnotation + ": \"true\" if the app drains itself.",
			check: noPreStop,
		},
		{
			ID:       "GRACE_TOO_SHORT",
			Severity: model.SevError,
			Title:    "terminationGracePeriodSeconds leaves no room to drain",
			Help: "The grace period has to cover the preStop hook, the endpoint propagation delay " +
				"and the time the app needs to finish in-flight requests. When it does not, the " +
				"kubelet SIGKILLs mid-request.",
			check: graceTooShort,
		},
		{
			ID:       "GRACE_SHORTER_THAN_PRESTOP",
			Severity: model.SevError,
			Title:    "preStop hook runs past the grace period",
			Help: "The preStop hook is counted inside terminationGracePeriodSeconds. A sleep at or " +
				"beyond the grace period means the hook is cut off and the app never receives a " +
				"usable SIGTERM window at all.",
			check: graceShorterThanPreStop,
		},
		{
			ID:       "READINESS_COARSER_THAN_GRACE",
			Severity: model.SevWarning,
			Title:    "readiness probe cannot fail before SIGKILL",
			Help: "periodSeconds x failureThreshold is how long it takes a failing readiness probe " +
				"to pull the pod out of endpoints. When that exceeds the grace period, the pod is " +
				"still Ready at the moment it dies.",
			check: readinessCoarser,
		},
		{
			ID:       "SIDECAR_EXITS_FIRST",
			Severity: model.SevWarning,
			Title:    "sidecar has no preStop hook and can exit before the app drains",
			Help: "Regular containers are signalled together, so a proxy or log shipper without its " +
				"own preStop can exit while the app is still finishing requests through it. Give the " +
				"sidecar a preStop sleep at least as long as the app's drain.",
			check: sidecarExitsFirst,
		},
		{
			ID:       "MAXUNAVAILABLE_TOO_HIGH",
			Severity: model.SevError,
			Title:    "rolling update can take every replica down at once",
			Help: "maxUnavailable at or above the replica count removes the whole fleet in one step, " +
				"so a shutdown race becomes a full outage instead of a few dropped requests.",
			check: maxUnavailableTooHigh,
		},
		{
			ID:       "NO_PDB",
			Severity: model.SevWarning,
			Title:    "no PodDisruptionBudget for a multi-replica service",
			Help: "Rolling updates respect the deployment strategy, but node drains and evictions do " +
				"not. Without a PodDisruptionBudget a drain can evict every replica at once.",
			check: noPDB,
		},
		{
			ID:       "SIGTERM_IGNORED_IMAGE",
			Severity: model.SevWarning,
			Title:    "shell entrypoint swallows SIGTERM",
			Help: "A shell-form entrypoint makes PID 1 a shell, which does not forward SIGTERM to the " +
				"child. The app never learns it is shutting down and the grace period is spent " +
				"waiting for a signal nobody handled. Use exec form, or prefix the command with exec.",
			check: sigtermIgnored,
		},
	}
}

// Evaluate runs every enabled rule over every workload.
func Evaluate(workloads []*model.Workload, cfg Config) []model.Finding {
	var out []model.Finding
	for _, r := range All() {
		if cfg.Ignore[r.ID] {
			continue
		}
		for _, w := range workloads {
			for _, f := range r.check(w, cfg) {
				f.Rule = r.ID
				f.Severity = r.Severity
				f.Level = r.Severity.String()
				f.Workload = w.Ref()
				f.Target = w.Target()
				f.File = w.File
				if f.Snippet == "" {
					f.Snippet = w.Snippet(f.Line)
				}
				out = append(out, f)
			}
		}
	}
	model.SortFindings(out)
	return out
}

// Lookup finds a rule by ID.
func Lookup(id string) (Rule, bool) {
	for _, r := range All() {
		if r.ID == id {
			return r, true
		}
	}
	return Rule{}, false
}

// IDs lists every rule ID, for --help and for validating --ignore-rule.
func IDs() []string {
	rs := All()
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.ID)
	}
	return out
}

// TimelineFor builds the shutdown timeline of a workload from its main
// container's hook. Endpoint propagation only applies when a Service actually
// selects the pod -- nothing is routing traffic at a CronJob.
func TimelineFor(w *model.Workload, cfg Config) timeline.Timeline {
	t := timeline.Timeline{
		Ref:      w.Ref(),
		Grace:    w.Grace(),
		MinDrain: cfg.MinDrain,
	}
	if w.ServiceBacked() {
		t.Propagation = cfg.Propagation
		t.Routed = true
	}
	for _, c := range w.Containers() {
		if c.Role == model.RoleMain {
			t.Hook = timeline.HookFor(c.Container)
			break
		}
	}
	return t
}

func graceLine(w *model.Workload) int {
	return w.Doc.FirstLine(w.PodLine(),
		yamlpos.Path(w.PodPath, "terminationGracePeriodSeconds"),
		w.PodPath,
	)
}

func containerLine(w *model.Workload, c model.Container, rel ...any) int {
	paths := [][]any{}
	if len(rel) > 0 {
		paths = append(paths, yamlpos.Path(c.Path, rel...))
	}
	paths = append(paths, yamlpos.Path(c.Path, "name"), c.Path)
	return w.Doc.FirstLine(w.PodLine(), paths...)
}

func noPreStop(w *model.Workload, _ Config) []model.Finding {
	if !w.ServiceBacked() {
		return nil
	}
	if strings.EqualFold(w.Annotations[DrainsEndpointsAnnotation], "true") {
		return nil
	}
	var out []model.Finding
	for _, c := range w.Containers() {
		if c.Role != model.RoleMain {
			continue
		}
		if timeline.HookFor(c.Container).Present() {
			continue
		}
		out = append(out, model.Finding{
			Line: containerLine(w, c),
			Message: fmt.Sprintf(
				"container %q serves %s but has no preStop hook: endpoint removal races SIGTERM, "+
					"so requests keep arriving at a container that is already shutting down",
				c.Name, serviceList(w)),
		})
	}
	return out
}

func graceTooShort(w *model.Workload, cfg Config) []model.Finding {
	t := TimelineFor(w, cfg)
	// A hook that outlives the grace period is a different, worse bug; the
	// dedicated rule reports it and this one would only add noise.
	if t.HookStarved() || !t.KillCutsDrain() {
		return nil
	}
	detail := fmt.Sprintf("grace is %ds", t.Grace)
	if !w.GraceExplicit() {
		detail = fmt.Sprintf("terminationGracePeriodSeconds is unset, so the kubelet default of %ds applies", t.Grace)
	}
	return []model.Finding{{
		Line: graceLine(w),
		Message: fmt.Sprintf("%s but the shutdown path needs %ds: %s. %s",
			detail, t.DrainDeadline(), budgetBreakdown(t), t.Verdict()),
	}}
}

func budgetBreakdown(t timeline.Timeline) string {
	parts := []string{}
	if t.PreStop() > 0 {
		parts = append(parts, fmt.Sprintf("preStop %ds", t.PreStop()))
	}
	if t.Propagation > 0 {
		parts = append(parts, fmt.Sprintf("endpoint propagation %ds", t.Propagation))
	}
	parts = append(parts, fmt.Sprintf("drain %ds", t.MinDrain))
	return strings.Join(parts, " + ")
}

func graceShorterThanPreStop(w *model.Workload, cfg Config) []model.Finding {
	t := TimelineFor(w, cfg)
	if !t.HookStarved() {
		return nil
	}
	var out []model.Finding
	for _, c := range w.Containers() {
		if c.Role != model.RoleMain {
			continue
		}
		out = append(out, model.Finding{
			Line: containerLine(w, c, "lifecycle", "preStop"),
			Message: fmt.Sprintf(
				"preStop sleeps %ds inside a %ds grace period, so the hook is cut off at %ds and "+
					"container %q never gets a usable SIGTERM window: the app is killed without "+
					"being asked to stop",
				t.PreStop(), t.Grace, t.Grace, c.Name),
		})
	}
	return out
}

func readinessCoarser(w *model.Workload, _ Config) []model.Finding {
	if !w.ServiceBacked() {
		return nil
	}
	grace := w.Grace()
	var out []model.Finding
	for _, c := range w.Containers() {
		p := c.ReadinessProbe
		if p == nil {
			continue
		}
		period, failures := int(p.PeriodSeconds), int(p.FailureThreshold)
		if period == 0 {
			period = 10 // kubelet default
		}
		if failures == 0 {
			failures = 3
		}
		detect := period * failures
		if detect <= grace {
			continue
		}
		out = append(out, model.Finding{
			Line: containerLine(w, c, "readinessProbe"),
			Message: fmt.Sprintf(
				"readiness takes up to %ds to fail (periodSeconds %d x failureThreshold %d) but the "+
					"grace period is %ds, so container %q is still Ready when it is killed",
				detect, period, failures, grace, c.Name),
		})
	}
	return out
}

func sidecarExitsFirst(w *model.Workload, cfg Config) []model.Finding {
	t := TimelineFor(w, cfg)
	// Only interesting when the main container really does take time to drain.
	if !t.Hook.Present() && !w.ServiceBacked() {
		return nil
	}
	var out []model.Finding
	for _, c := range w.Containers() {
		if c.Role == model.RoleMain {
			continue
		}
		if timeline.HookFor(c.Container).Present() {
			continue
		}
		out = append(out, model.Finding{
			Line: containerLine(w, c),
			Message: fmt.Sprintf(
				"%s %q has no preStop hook while the app drains for up to %ds: it can exit first and "+
					"take the proxy or exporter the app is still using with it",
				c.Role, c.Name, t.DrainDeadline()),
		})
	}
	return out
}

func maxUnavailableTooHigh(w *model.Workload, _ Config) []model.Finding {
	if w.Kind == "Deployment" && strings.EqualFold(w.Strategy, string(appsRecreate)) {
		if w.Replicas > 1 && w.ReplicasSet {
			return []model.Finding{{
				Line: w.Doc.FirstLine(w.PodLine(), []any{"spec", "strategy", "type"}, []any{"spec", "strategy"}),
				Message: fmt.Sprintf(
					"strategy Recreate stops all %d replicas before starting any new one: every "+
						"shutdown race becomes a full outage window", w.Replicas),
			}}
		}
		return nil
	}
	mu := w.MaxUnavailable
	if mu == nil {
		return nil
	}
	line := w.Doc.FirstLine(w.PodLine(), w.MaxUnavailablePath)
	if mu.Type == intstr.String && strings.HasSuffix(mu.StrVal, "%") {
		if !w.ReplicasSet {
			// DaemonSets have no replica count in the manifest; only an
			// unambiguous 100% can be judged offline.
			if pct, err := intstr.GetScaledValueFromIntOrPercent(mu, 100, false); err == nil && pct >= 100 {
				return []model.Finding{{
					Line: line,
					Message: fmt.Sprintf("maxUnavailable %s takes every pod of this %s down at once",
						mu.StrVal, w.Kind),
				}}
			}
			return nil
		}
	}
	if !w.ReplicasSet {
		return nil
	}
	allowed, err := intstr.GetScaledValueFromIntOrPercent(mu, int(w.Replicas), false)
	if err != nil {
		return nil
	}
	if allowed < int(w.Replicas) {
		return nil
	}
	return []model.Finding{{
		Line: line,
		Message: fmt.Sprintf(
			"maxUnavailable %s of %d replicas allows %d pods down at once, which is all of them: "+
				"there is no healthy replica left to take traffic during the shutdown window",
			intOrStr(mu), w.Replicas, allowed),
	}}
}

const appsRecreate = "Recreate"

func noPDB(w *model.Workload, _ Config) []model.Finding {
	if w.Kind != "Deployment" || !w.ServiceBacked() || w.HasPDB {
		return nil
	}
	if !w.ReplicasSet || w.Replicas <= 1 {
		return nil
	}
	return []model.Finding{{
		Line: w.Doc.FirstLine(w.PodLine(), []any{"spec", "replicas"}, []any{"metadata", "name"}),
		Message: fmt.Sprintf(
			"%d replicas behind %s with no matching PodDisruptionBudget: a node drain can evict "+
				"every replica at once, and no grace period saves you from that",
			w.Replicas, serviceList(w)),
	}}
}

var shells = map[string]bool{"sh": true, "bash": true, "ash": true, "dash": true, "zsh": true, "busybox": true}

func sigtermIgnored(w *model.Workload, _ Config) []model.Finding {
	var out []model.Finding
	for _, c := range w.Containers() {
		cmd := c.Command
		if len(cmd) == 0 {
			continue // the image entrypoint is not visible from a manifest
		}
		if !shells[shellName(cmd[0])] {
			continue
		}
		script := shellScript(c.Container)
		if script == "" || hasExec(script) {
			continue
		}
		out = append(out, model.Finding{
			Line: containerLine(w, c, "command"),
			Message: fmt.Sprintf(
				"container %q runs %q, so PID 1 is a shell that does not forward SIGTERM to %s: "+
					"prefix the command with exec",
				c.Name, shellName(cmd[0]), firstWord(script)),
		})
	}
	return out
}

func shellScript(c corev1.Container) string {
	joined := strings.Join(c.Command, " ")
	if i := strings.Index(joined, " -c "); i >= 0 {
		return strings.TrimSpace(joined[i+4:])
	}
	if len(c.Command) >= 2 && c.Command[len(c.Command)-1] == "-c" && len(c.Args) > 0 {
		return strings.TrimSpace(strings.Join(c.Args, " "))
	}
	if len(c.Command) == 1 && len(c.Args) > 1 && c.Args[0] == "-c" {
		return strings.TrimSpace(strings.Join(c.Args[1:], " "))
	}
	return ""
}

func hasExec(script string) bool {
	for _, part := range strings.Split(script, "&&") {
		for _, sub := range strings.Split(part, ";") {
			sub = strings.TrimSpace(strings.Trim(strings.TrimSpace(sub), "\"'"))
			if strings.HasPrefix(sub, "exec ") {
				return true
			}
		}
	}
	return false
}

func shellName(path string) string {
	if i := strings.LastIndex(path, "/"); i >= 0 {
		return path[i+1:]
	}
	return path
}

func firstWord(s string) string {
	s = strings.TrimSpace(strings.Trim(s, "\"'"))
	if i := strings.IndexAny(s, " \t"); i > 0 {
		return s[:i]
	}
	if s == "" {
		return "the app"
	}
	return s
}

func serviceList(w *model.Workload) string {
	switch len(w.Services) {
	case 0:
		return "no Service"
	case 1:
		return "Service " + w.Services[0]
	default:
		return "Services " + strings.Join(w.Services, ", ")
	}
}

func intOrStr(v *intstr.IntOrString) string {
	if v.Type == intstr.String {
		return v.StrVal
	}
	return fmt.Sprintf("%d", v.IntVal)
}
