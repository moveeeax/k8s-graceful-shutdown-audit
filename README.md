# k8s-graceful-shutdown-audit

[![ci](https://github.com/moveeeax/k8s-graceful-shutdown-audit/actions/workflows/ci.yml/badge.svg)](https://github.com/moveeeax/k8s-graceful-shutdown-audit/actions/workflows/ci.yml)
[![go](https://img.shields.io/badge/go-1.23%2B-00ADD8?logo=go&logoColor=white)](https://go.dev/dl/)
[![license](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Audits Kubernetes workloads for the shutdown-path misconfigurations that turn a routine
rolling update into dropped requests, and prints the pod termination timeline so the race
is visible instead of inferred.

Pod termination is concurrent, not sequential, and that is the part the documentation
buries. The moment a pod is deleted, two clocks start together: the kubelet begins the
termination sequence, and the endpoints controller begins removing the pod from Service
endpoints. Until every `kube-proxy` has caught up, new connections keep arriving at a
container that already received `SIGTERM`. The arithmetic that has to close is

```
terminationGracePeriodSeconds >= max(preStop, endpoint propagation) + drain
```

Every individual field in a broken manifest is valid, which is why `kubectl`, `kubeval`
and admission policies all pass it. The bug lives in the arithmetic between them.

## What it finds

| Rule | Severity | What it means |
| --- | --- | --- |
| `GRACE_TOO_SHORT` | error | The grace period does not cover the hook, the propagation delay and the drain. |
| `GRACE_SHORTER_THAN_PRESTOP` | error | The `preStop` sleep runs to the end of the grace period, so the app never gets a usable `SIGTERM` window. |
| `MAXUNAVAILABLE_TOO_HIGH` | error | A rolling update (or `Recreate`) can take every replica down at once. |
| `NO_PRESTOP` | warning | A Service-backed container has no `preStop` hook, so endpoint removal races `SIGTERM`. |
| `READINESS_COARSER_THAN_GRACE` | warning | `periodSeconds x failureThreshold` exceeds the grace period, so the pod is still `Ready` when it dies. |
| `SIDECAR_EXITS_FIRST` | warning | A sidecar without its own hook can exit while the app is still draining through it. |
| `NO_PDB` | warning | A multi-replica Service has no `PodDisruptionBudget`, so a node drain ignores the strategy. |
| `SIGTERM_IGNORED_IMAGE` | warning | A shell-form entrypoint makes PID 1 a shell, which never forwards `SIGTERM`. |

`--list-rules` prints the same table from the binary.

## Install

```sh
go install github.com/moveeeax/k8s-graceful-shutdown-audit/cmd/k8s-graceful-shutdown-audit@latest
```

Or build it from a checkout: `go build ./cmd/k8s-graceful-shutdown-audit`.

## Usage

```sh
k8s-graceful-shutdown-audit ./manifests
k8s-graceful-shutdown-audit --min-drain 10 --format sarif > shutdown.sarif
helm template ./chart | k8s-graceful-shutdown-audit --stdin --timeline-only
k8s-graceful-shutdown-audit --kustomize overlays/prod
k8s-graceful-shutdown-audit --cluster --namespace prod
```

A real run against the example in this repository:

```console
$ k8s-graceful-shutdown-audit examples/broken-deployment.yaml

examples/broken-deployment.yaml
  warning NO_PDB                       Deployment shop/checkout
          examples/broken-deployment.yaml:13
          3 replicas behind Service checkout with no matching PodDisruptionBudget: a node drain
          can evict every replica at once, and no grace period saves you from that
          | replicas: 3
  error   MAXUNAVAILABLE_TOO_HIGH      Deployment shop/checkout
          examples/broken-deployment.yaml:17
          maxUnavailable 100% of 3 replicas allows 3 pods down at once, which is all of them:
          there is no healthy replica left to take traffic during the shutdown window
          | maxUnavailable: 100%
  error   GRACE_TOO_SHORT              Deployment shop/checkout
          examples/broken-deployment.yaml:27
          grace is 10s but the shutdown path needs 10s: endpoint propagation 5s + drain 5s.
          SIGKILL at 10s lands exactly on the 10s drain deadline: the last response races the
          kill
          | terminationGracePeriodSeconds: 10
  ...

7 findings (2 error, 5 warning) in 1 workload across 1 file
```

And the timeline, which is the part worth keeping:

```console
$ k8s-graceful-shutdown-audit --timeline-only testdata/messy/api.yaml
Deployment default/api  grace=10s  preStop=exec 8s  propagation=5s(assumed)  min-drain=5s
               0s                         13s
  endpoints   [############                  ]
  preStop     [##################            ]
  app drain   [                  ############]
  SIGKILL     [-----------------------X      ]  t=10s
  -> SIGKILL at 10s cuts a drain that needs 13s (last request can arrive at 8s, +5s to finish)

5 findings (2 error, 3 warning) in 1 workload across 1 file
```

The `SIGKILL` marker sits inside the drain span. That is the 502 you were told was normal.

### Exit codes

| Code | Meaning |
| --- | --- |
| 0 | No findings at or above `--fail-severity` |
| 1 | Findings |
| 2 | Unreadable YAML (with file and line), bad flags, or a rejected waiver |

### Flags worth knowing

- `--min-drain` (default 5) is how long your app needs to finish in-flight requests.
  Measure it; the default is a guess.
- `--endpoint-propagation` (default 5) is how long endpoint removal takes to reach every
  node. This is a property of your cluster, not of your YAML, and the whole arithmetic
  depends on it.
- `--severity` filters what is printed; `--fail-severity` decides what fails the build.
  `--fail-severity error` is a reasonable way to adopt the tool on an existing repo.
- `--ignore-rule NO_PDB,SIDECAR_EXITS_FIRST` skips rules entirely.
- `--format table|json|sarif`. The JSON output includes the full timeline model per
  workload, so you can assert on it in your own tooling.

Everything is offline by default. `--cluster` is the only mode that talks to an API server.

## Waivers

Put known exceptions in `.k8s-shutdown-audit.yml` next to the manifests:

```yaml
waivers:
  - rule: GRACE_TOO_SHORT
    workload: deployment/default/legacy-api
    reason: "drain measured at 1s with a load test; grace 10s is deliberate"
  - rule: NO_PRESTOP
    workload: deployment/legacy/*
    reason: "namespace is being retired in Q1"
```

`workload` is `kind/namespace/name` and accepts a glob; omitting it waives the rule
everywhere. A waiver without a `reason` is rejected with exit 2 — a silent suppression is
how a linter turns into decoration. Waived findings are still printed, marked `waived`,
and emitted as SARIF suppressions. Waivers that match nothing are reported so stale
exceptions can be deleted.

## GitHub Action

```yaml
- uses: moveeeax/k8s-graceful-shutdown-audit@v0.1.0
  with:
    path: deploy/
    min-drain: "10"
    fail-severity: error
```

Upload the findings to code scanning instead of failing the build:

```yaml
- uses: moveeeax/k8s-graceful-shutdown-audit@v0.1.0
  with:
    path: deploy/
    format: sarif
    output-file: shutdown.sarif
    fail-on-findings: "false"
- uses: github/codeql-action/upload-sarif@v3
  with:
    sarif_file: shutdown.sarif
```

Inputs: `path`, `format`, `output-file`, `min-drain`, `endpoint-propagation`, `severity`,
`fail-severity`, `ignore-rule`, `timeline-only`, `config`, `fail-on-findings`,
`go-version`. Outputs: `exit-code`, `findings`.

## How it works

Every document is decoded twice, on purpose. `sigs.k8s.io/yaml` gives typed
`core/v1` and `apps/v1` structs, so the rules read real fields instead of
`map[string]any`; a parallel `gopkg.in/yaml.v3` node pass keeps positions, so every
finding carries a line number worth putting in a pull-request comment.

The pod-spec extractor flattens `Deployment`, `StatefulSet`, `DaemonSet`, `ReplicaSet`,
`Job`, `CronJob` and bare `Pod` into one `Workload` shape, so the same rules apply to
every kind. Services and PodDisruptionBudgets are matched by selector afterwards, because
"is anything routing traffic at this pod?" cannot be answered from a pod spec alone — and
several rules stay quiet without it.

Rules are pure functions from a `Workload` to findings, table-tested against the fixtures
in `testdata/`. The timeline model is the single source of truth for the grace-period
rules: one predicate, `KillCutsDrain`, decides both what the bars show and what
`GRACE_TOO_SHORT` reports. `client-go` is only linked for `--cluster`, behind an
interface, which is why the cluster path is covered by tests that never need a cluster.

## Development

```sh
go test ./...
go test ./internal/app -update   # refresh the golden table and timeline output
go vet ./...
```

## License

MIT. See [LICENSE](LICENSE).
