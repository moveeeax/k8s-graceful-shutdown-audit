package kustomize

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestBuildWrapsRendererOutput(t *testing.T) {
	run := func(_ context.Context, dir string) ([]byte, error) {
		if dir != "overlays/prod" {
			t.Fatalf("dir = %q", dir)
		}
		return []byte("kind: Pod\n"), nil
	}
	src, err := Build(context.Background(), "overlays/prod", run)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if src.Name != "kustomize://overlays/prod" {
		t.Errorf("source name = %q", src.Name)
	}
	if src.Data != "kind: Pod\n" {
		t.Errorf("source data = %q", src.Data)
	}
}

func TestBuildPropagatesRendererFailure(t *testing.T) {
	want := errors.New("accumulating resources: no such file")
	_, err := Build(context.Background(), "nope", func(context.Context, string) ([]byte, error) {
		return nil, want
	})
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestDefaultRunnerFailsLoudlyWithoutATool(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := DefaultRunner(context.Background(), ".")
	if !errors.Is(err, ErrNoKustomize) {
		t.Fatalf("err = %v, want ErrNoKustomize", err)
	}
	if !strings.Contains(err.Error(), "kubectl") {
		t.Errorf("the error should name both renderers: %v", err)
	}
}
