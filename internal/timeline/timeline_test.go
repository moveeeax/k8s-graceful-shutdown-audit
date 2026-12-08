package timeline

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

func exec(cmd ...string) corev1.Container {
	return corev1.Container{
		Name: "app",
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: cmd}},
		},
	}
}

func TestHookFor(t *testing.T) {
	cases := []struct {
		name     string
		c        corev1.Container
		kind     HookKind
		seconds  int
		measured bool
	}{
		{"no lifecycle", corev1.Container{Name: "app"}, HookNone, 0, false},
		{
			"lifecycle without preStop",
			corev1.Container{Name: "app", Lifecycle: &corev1.Lifecycle{
				PostStart: &corev1.LifecycleHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}},
			}},
			HookNone, 0, false,
		},
		{"bare sleep", exec("sleep", "15"), HookExec, 15, true},
		{"shell sleep", exec("/bin/sh", "-c", "sleep 5"), HookExec, 5, true},
		{"shell sleep then command", exec("sh", "-c", "sleep 5; nginx -s quit"), HookExec, 5, true},
		{"two sequential sleeps are summed", exec("sh", "-c", "sleep 2; drain; sleep 3"), HookExec, 5, true},
		{"fractional sleep rounds up", exec("sh", "-c", "sleep 2.5"), HookExec, 3, true},
		{"exec without a sleep", exec("/app/drain", "--wait"), HookExec, 0, false},
		{"sleep inside a word is not a sleep", exec("sh", "-c", "nosleep 9"), HookExec, 0, false},
		{
			"sleep action",
			corev1.Container{Name: "app", Lifecycle: &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{Sleep: &corev1.SleepAction{Seconds: 12}},
			}},
			HookSleep, 12, true,
		},
		{
			"httpGet",
			corev1.Container{Name: "app", Lifecycle: &corev1.Lifecycle{
				PreStop: &corev1.LifecycleHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/drain"}},
			}},
			HookHTTPGet, 0, false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := HookFor(tc.c)
			if h.Kind != tc.kind {
				t.Errorf("kind = %q, want %q", h.Kind, tc.kind)
			}
			if h.Seconds != tc.seconds {
				t.Errorf("seconds = %d, want %d", h.Seconds, tc.seconds)
			}
			if h.Measured != tc.measured {
				t.Errorf("measured = %v, want %v", h.Measured, tc.measured)
			}
			if want := tc.kind != HookNone; h.Present() != want {
				t.Errorf("Present() = %v, want %v", h.Present(), want)
			}
		})
	}
}

func TestArithmetic(t *testing.T) {
	cases := []struct {
		name          string
		t             Timeline
		drainStart    int
		drainDeadline int
		available     int
		killCuts      bool
		hookStarved   bool
	}{
		{
			name:          "propagation dominates a short hook",
			t:             Timeline{Grace: 30, Hook: Hook{Kind: HookSleep, Seconds: 2, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			drainStart:    5,
			drainDeadline: 10,
			available:     25,
		},
		{
			name:          "the exact-fit case still races the kill",
			t:             Timeline{Grace: 10, Hook: Hook{Kind: HookExec, Seconds: 5, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			drainStart:    5,
			drainDeadline: 10,
			available:     5,
			killCuts:      true,
		},
		{
			name:          "a hook longer than the grace period starves the app",
			t:             Timeline{Grace: 30, Hook: Hook{Kind: HookSleep, Seconds: 30, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			drainStart:    30,
			drainDeadline: 35,
			available:     0,
			killCuts:      true,
			hookStarved:   true,
		},
		{
			name:          "no hook: the app drains from t=0 but traffic arrives until propagation ends",
			t:             Timeline{Grace: 30, Hook: Hook{Kind: HookNone}, Propagation: 5, MinDrain: 5, Routed: true},
			drainStart:    5,
			drainDeadline: 10,
			available:     25,
		},
		{
			name:          "unrouted workload has no propagation to wait for",
			t:             Timeline{Grace: 20, Hook: Hook{Kind: HookSleep, Seconds: 10, Measured: true}, MinDrain: 5},
			drainStart:    10,
			drainDeadline: 15,
			available:     10,
		},
		{
			name:          "an unmeasurable hook contributes nothing to the arithmetic",
			t:             Timeline{Grace: 8, Hook: Hook{Kind: HookHTTPGet}, Propagation: 5, MinDrain: 5, Routed: true},
			drainStart:    5,
			drainDeadline: 10,
			available:     3,
			killCuts:      true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.t.DrainStart(); got != tc.drainStart {
				t.Errorf("DrainStart() = %d, want %d", got, tc.drainStart)
			}
			if got := tc.t.DrainDeadline(); got != tc.drainDeadline {
				t.Errorf("DrainDeadline() = %d, want %d", got, tc.drainDeadline)
			}
			if got := tc.t.Available(); got != tc.available {
				t.Errorf("Available() = %d, want %d", got, tc.available)
			}
			if got := tc.t.KillCutsDrain(); got != tc.killCuts {
				t.Errorf("KillCutsDrain() = %v, want %v", got, tc.killCuts)
			}
			if got := tc.t.HookStarved(); got != tc.hookStarved {
				t.Errorf("HookStarved() = %v, want %v", got, tc.hookStarved)
			}
		})
	}
}

func TestVerdictWording(t *testing.T) {
	cases := []struct {
		name string
		t    Timeline
		want string
	}{
		{
			"starved hook",
			Timeline{Grace: 30, Hook: Hook{Kind: HookSleep, Seconds: 30, Measured: true}, MinDrain: 5},
			"never gets SIGTERM",
		},
		{
			"kill inside the drain",
			Timeline{Grace: 10, Hook: Hook{Kind: HookSleep, Seconds: 8, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			"cuts a drain that needs 13s",
		},
		{
			"kill exactly on the deadline",
			Timeline{Grace: 10, Hook: Hook{Kind: HookSleep, Seconds: 5, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			"lands exactly on the 10s drain deadline",
		},
		{
			"healthy",
			Timeline{Grace: 45, Hook: Hook{Kind: HookSleep, Seconds: 10, Measured: true}, Propagation: 5, MinDrain: 5, Routed: true},
			"35s of drain budget",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.t.Verdict(); !strings.Contains(got, tc.want) {
				t.Fatalf("Verdict() = %q, want it to contain %q", got, tc.want)
			}
		})
	}
}

func TestRenderShowsTheKillInsideTheDrain(t *testing.T) {
	tl := Timeline{
		Ref:         "Deployment default/api",
		Grace:       10,
		Hook:        Hook{Kind: HookExec, Seconds: 8, Measured: true},
		Propagation: 5,
		MinDrain:    5,
		Routed:      true,
	}
	var b strings.Builder
	if err := tl.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := b.String()
	for _, want := range []string{"Deployment default/api", "endpoints", "preStop", "app drain", "SIGKILL", "t=10s"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output is missing %q:\n%s", want, out)
		}
	}
	drain := row(t, out, "app drain")
	kill := row(t, out, "SIGKILL")
	k := strings.IndexByte(kill, 'X')
	if k < 0 {
		t.Fatalf("no SIGKILL marker in %q", kill)
	}
	first := strings.IndexByte(drain, '#')
	last := strings.LastIndexByte(drain, '#')
	if k < first || k > last {
		t.Fatalf("SIGKILL marker at column %d is outside the drain span [%d,%d]:\n%s", k, first, last, out)
	}
}

func TestRenderLabelsAnUnroutedWorkload(t *testing.T) {
	tl := Timeline{Ref: "CronJob default/report", Grace: 60, Hook: Hook{Kind: HookNone}, MinDrain: 5}
	var b strings.Builder
	if err := tl.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := b.String()
	if !strings.Contains(out, "propagation=n/a") {
		t.Fatalf("want propagation=n/a for an unrouted workload:\n%s", out)
	}
	if !strings.Contains(out, "no Service selects this pod") {
		t.Fatalf("want the endpoints row explained:\n%s", out)
	}
	if !strings.Contains(out, "missing") {
		t.Fatalf("want the missing preStop called out:\n%s", out)
	}
}

func TestRenderBarsStayInsideTheField(t *testing.T) {
	// A grace period far beyond the drain deadline used to push the SIGKILL
	// marker one column past the end of the field.
	tl := Timeline{Ref: "Deployment default/slow", Grace: 600, Propagation: 5, MinDrain: 5, Routed: true}
	var b strings.Builder
	if err := tl.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	for _, label := range []string{"endpoints", "preStop", "app drain", "SIGKILL"} {
		if got := len(row(t, b.String(), label)); got != BarWidth {
			t.Errorf("%s row is %d columns, want %d", label, got, BarWidth)
		}
	}
}

// row returns the bracketed bar field of a labelled row.
func row(t *testing.T, out, label string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.Contains(line, label) {
			continue
		}
		open := strings.IndexByte(line, '[')
		shut := strings.IndexByte(line, ']')
		if open < 0 || shut < open {
			continue
		}
		return line[open+1 : shut]
	}
	t.Fatalf("no %q row in:\n%s", label, out)
	return ""
}
