// Package kustomize renders an overlay by shelling out, rather than vendoring
// kustomize as a library. The library pulls in a large dependency tree and
// drifts from whatever version CI actually uses; the binary on PATH is the one
// the team's pipeline runs.
package kustomize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/parse"
)

// Runner renders a kustomize directory to YAML.
type Runner func(ctx context.Context, dir string) ([]byte, error)

// ErrNoKustomize is returned when neither renderer is installed.
var ErrNoKustomize = errors.New("neither kustomize nor kubectl found on PATH")

// DefaultRunner prefers the standalone kustomize binary and falls back to
// `kubectl kustomize`, which every cluster operator already has.
func DefaultRunner(ctx context.Context, dir string) ([]byte, error) {
	candidates := [][]string{
		{"kustomize", "build", dir},
		{"kubectl", "kustomize", dir},
	}
	var lastErr error
	for _, argv := range candidates {
		if _, err := exec.LookPath(argv[0]); err != nil {
			continue
		}
		var out, errb bytes.Buffer
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Stdout = &out
		cmd.Stderr = &errb
		if err := cmd.Run(); err != nil {
			lastErr = fmt.Errorf("%s: %w: %s", argv[0], err, bytes.TrimSpace(errb.Bytes()))
			continue
		}
		return out.Bytes(), nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrNoKustomize
}

// Build renders a directory into a parser source.
func Build(ctx context.Context, dir string, run Runner) (parse.Source, error) {
	if run == nil {
		run = DefaultRunner
	}
	b, err := run(ctx, dir)
	if err != nil {
		return parse.Source{}, err
	}
	return parse.Source{Name: fmt.Sprintf("kustomize://%s", dir), Data: string(b)}, nil
}
