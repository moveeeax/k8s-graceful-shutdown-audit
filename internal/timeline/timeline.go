// Package timeline models pod termination as what it actually is: two clocks
// started at the same instant, not a sequence of steps.
//
// When a pod is deleted, the kubelet begins the termination sequence (preStop
// hook, then SIGTERM, then SIGKILL at the end of the grace period) and, in
// parallel, the endpoints controller starts pulling the pod out of Service
// endpoints. Until every kube-proxy has caught up, new connections keep
// arriving. The arithmetic that has to close is:
//
//	grace >= max(preStop, endpointPropagation) + drain
//
// Everything in this package exists to make that inequality visible.
package timeline

import (
	"fmt"
	"io"
	"math"
	"regexp"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// BarWidth is the number of columns the ASCII timeline is drawn in.
const BarWidth = 30

// HookKind describes what a preStop hook actually does, because only a sleep
// has a duration we can put on the timeline.
type HookKind string

// The preStop handler forms a manifest can declare.
const (
	HookNone    HookKind = "none"
	HookSleep   HookKind = "sleep"
	HookExec    HookKind = "exec"
	HookHTTPGet HookKind = "httpGet"
	HookTCP     HookKind = "tcpSocket"
)

// Hook is a container's preStop hook, reduced to the two facts that matter:
// is there one, and how long does it hold the kubelet back.
type Hook struct {
	Kind     HookKind
	Seconds  int
	Measured bool // the duration is known (a sleep), not guessed
}

// Present reports whether the container has any preStop hook at all.
func (h Hook) Present() bool { return h.Kind != HookNone }

func (h Hook) String() string {
	switch {
	case h.Kind == HookNone:
		return "none"
	case h.Measured:
		return fmt.Sprintf("%s %ds", h.Kind, h.Seconds)
	default:
		return fmt.Sprintf("%s (unknown duration)", h.Kind)
	}
}

var sleepRe = regexp.MustCompile(`(?:^|[;&|(\s])sleep\s+(\d+(?:\.\d+)?)`)

// HookFor extracts the preStop hook of a container.
//
// Exec hooks are scanned for `sleep N`, including the shell forms charts
// actually use (`sh -c "sleep 5; nginx -s quit"`). Multiple sleeps are summed,
// since a shell runs them one after another.
func HookFor(c corev1.Container) Hook {
	if c.Lifecycle == nil || c.Lifecycle.PreStop == nil {
		return Hook{Kind: HookNone}
	}
	p := c.Lifecycle.PreStop
	switch {
	case p.Sleep != nil:
		return Hook{Kind: HookSleep, Seconds: int(p.Sleep.Seconds), Measured: true}
	case p.Exec != nil:
		script := strings.Join(p.Exec.Command, " ")
		if secs, ok := sumSleeps(script); ok {
			return Hook{Kind: HookExec, Seconds: secs, Measured: true}
		}
		return Hook{Kind: HookExec}
	case p.HTTPGet != nil:
		return Hook{Kind: HookHTTPGet}
	case p.TCPSocket != nil:
		return Hook{Kind: HookTCP}
	}
	return Hook{Kind: HookNone}
}

func sumSleeps(script string) (int, bool) {
	m := sleepRe.FindAllStringSubmatch(" "+script, -1)
	if len(m) == 0 {
		return 0, false
	}
	total := 0.0
	for _, g := range m {
		v, err := strconv.ParseFloat(g[1], 64)
		if err != nil {
			return 0, false
		}
		total += v
	}
	return int(math.Ceil(total)), true
}

// Timeline is the shutdown arithmetic for one workload.
type Timeline struct {
	Ref   string
	Grace int
	Hook  Hook
	// Propagation is the assumed endpoint-removal delay, which is zero for a
	// workload nothing routes traffic to.
	Propagation int
	MinDrain    int
	// Routed records whether a Service selects the pod, so the timeline can say
	// "n/a" instead of drawing a zero-length endpoint window.
	Routed bool
}

// PreStop is the hook duration the kubelet will actually wait, which is zero
// for a hook whose length we cannot know from a manifest.
func (t Timeline) PreStop() int {
	if t.Hook.Measured {
		return t.Hook.Seconds
	}
	return 0
}

// LastArrival is the latest moment a new request can still reach the pod.
func (t Timeline) LastArrival() int { return t.Propagation }

// DrainStart is when the app can be sure no more work is coming in.
func (t Timeline) DrainStart() int { return maxInt(t.PreStop(), t.Propagation) }

// DrainDeadline is when the last in-flight request would finish, given the
// drain budget the app is assumed to need.
func (t Timeline) DrainDeadline() int { return t.DrainStart() + t.MinDrain }

// Available is how much drain time the grace period actually leaves.
func (t Timeline) Available() int { return t.Grace - t.DrainStart() }

// HookStarved reports that the hook itself does not fit in the grace period, so
// the app never receives a usable SIGTERM.
func (t Timeline) HookStarved() bool { return t.Hook.Measured && t.PreStop() >= t.Grace }

// KillCutsDrain is the single predicate the grace-period rules are built on:
// SIGKILL lands at or before the moment the last response would be written.
func (t Timeline) KillCutsDrain() bool { return t.Grace <= t.DrainDeadline() }

// Span is the width of the whole picture in seconds.
func (t Timeline) Span() int {
	return maxInt(1, maxInt(t.Grace, maxInt(t.DrainDeadline(), t.Propagation)))
}

// Verdict is the one-line conclusion printed under the bars.
func (t Timeline) Verdict() string {
	switch {
	case t.HookStarved():
		return fmt.Sprintf("preStop %ds runs to the end of the %ds grace period: the app never gets SIGTERM",
			t.PreStop(), t.Grace)
	case t.Grace < t.DrainDeadline():
		return fmt.Sprintf("SIGKILL at %ds cuts a drain that needs %ds (last request can arrive at %ds, +%ds to finish)",
			t.Grace, t.DrainDeadline(), t.DrainStart(), t.MinDrain)
	case t.Grace == t.DrainDeadline():
		return fmt.Sprintf("SIGKILL at %ds lands exactly on the %ds drain deadline: the last response races the kill",
			t.Grace, t.DrainDeadline())
	default:
		return fmt.Sprintf("%ds of drain budget after the last request can arrive (%ds needed)",
			t.Available(), t.MinDrain)
	}
}

// Render draws the timeline: one row per concurrent window, so the overlap is
// visible instead of inferred.
func (t Timeline) Render(out io.Writer) error {
	span := t.Span()
	hook := "none"
	if t.Hook.Present() {
		hook = t.Hook.String()
	}
	prop := fmt.Sprintf("%ds(assumed)", t.Propagation)
	if t.Propagation == 0 {
		prop = "n/a"
	}
	_, err := fmt.Fprintf(out, "%s  grace=%ds  preStop=%s  propagation=%s  min-drain=%ds\n",
		t.Ref, t.Grace, hook, prop, t.MinDrain)
	if err != nil {
		return err
	}
	right := fmt.Sprintf("%ds", span)
	pad := BarWidth - 2 - len(right)
	if pad < 1 {
		pad = 1
	}
	fmt.Fprintf(out, "  %-11s  0s%s%s\n", "", strings.Repeat(" ", pad), right)
	if t.Propagation > 0 {
		fmt.Fprintf(out, "  %-11s [%s]\n", "endpoints", bar(0, t.Propagation, span))
	} else {
		fmt.Fprintf(out, "  %-11s [%s]  n/a, no Service selects this pod\n",
			"endpoints", strings.Repeat(" ", BarWidth))
	}
	if t.Hook.Measured {
		fmt.Fprintf(out, "  %-11s [%s]\n", "preStop", bar(0, t.PreStop(), span))
	} else if t.Hook.Present() {
		fmt.Fprintf(out, "  %-11s [%s]  %s\n", "preStop", strings.Repeat("?", BarWidth), t.Hook.Kind)
	} else {
		fmt.Fprintf(out, "  %-11s [%s]  missing\n", "preStop", strings.Repeat(" ", BarWidth))
	}
	fmt.Fprintf(out, "  %-11s [%s]\n", "app drain", bar(t.PreStop(), t.DrainDeadline(), span))
	fmt.Fprintf(out, "  %-11s [%s]  t=%ds\n", "SIGKILL", marker(t.Grace, span), t.Grace)
	_, err = fmt.Fprintf(out, "  -> %s\n", t.Verdict())
	return err
}

func col(sec, span int) int {
	c := int(math.Round(float64(sec) / float64(span) * float64(BarWidth)))
	if c < 0 {
		c = 0
	}
	if c > BarWidth {
		c = BarWidth
	}
	return c
}

func bar(from, to, span int) string {
	start, end := col(from, span), col(to, span)
	if end <= start {
		end = start + 1
	}
	if end > BarWidth {
		end = BarWidth
		if start >= end {
			start = end - 1
		}
	}
	return strings.Repeat(" ", start) + strings.Repeat("#", end-start) + strings.Repeat(" ", BarWidth-end)
}

func marker(at, span int) string {
	c := col(at, span)
	if c >= BarWidth {
		c = BarWidth - 1
	}
	return strings.Repeat("-", c) + "X" + strings.Repeat(" ", BarWidth-c-1)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
