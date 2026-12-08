// Command k8s-graceful-shutdown-audit audits the pod shutdown path in
// Kubernetes manifests and prints the termination timeline.
package main

import (
	"os"

	"github.com/moveeeax/k8s-graceful-shutdown-audit/internal/app"
)

func main() {
	os.Exit(app.Run(os.Args[1:], os.Stdout, os.Stderr, app.Deps{Stdin: os.Stdin}))
}
