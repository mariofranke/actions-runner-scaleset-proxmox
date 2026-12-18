# Architecture

## The job lifecycle

The service implements the [`actions/scaleset`](https://github.com/actions/scaleset)
`Scaler` interface and long-polls GitHub for runner-demand signals. When a
runner is needed it either:

1. takes a fully-booted VM from the **hot pool**,
2. starts a pre-cloned, powered-off VM from the **warm pool**, or
3. clones a new one from the template VMID.

The JIT runner configuration is injected via the QEMU guest agent — there is no
SSH into runner VMs. A systemd path-unit inside the VM watches for the config
file, picks it up, and starts the runner. The runner takes exactly one job.
When the job finishes, the runner unit's `ExecStopPost=poweroff` shuts the VM
down; the orchestrator's power-state poller observes the transition to
`stopped` and queues destruction.

```mermaid
flowchart TD
    job["GitHub job queued"] --> scaler["scaler receives demand signal"]
    scaler --> hot{"Hot pool<br/>has a VM?"}
    hot -->|yes| ready["VM booted, agent ready"]
    hot -->|no| warm{"Warm pool<br/>has a VM?"}
    warm -->|yes| poweron["Power on the VM"]
    warm -->|no| clone["Clone from template VMID"]
    poweron --> agent["Wait for qemu-guest-agent"]
    clone --> agent
    agent --> ready
    ready --> inject["Write JIT config via<br/>guest-agent file-write"]
    inject --> pathunit["gh-runner.path fires"]
    pathunit --> service["gh-runner.service starts the runner"]
    service --> onejob["Runner takes exactly ONE job"]
    onejob --> stop["Job finishes:<br/>ExecStopPost=poweroff"]
    stop --> poller["Power-state poller observes 'stopped'"]
    poller --> destroy["Destroy the VM"]
    destroy --> refill["Pool reclones back to size"]
    refill -.-> hot
```

## VM state machine

Every VM the orchestrator tracks sits in exactly one state:

| State | Meaning |
| --- | --- |
| `provisioning` | Clone issued, VM not yet usable |
| `warm` | Cloned and configured, powered off |
| `booting` | Powered on, waiting for the guest agent |
| `hot` | Booted, idle, ready to accept a job |
| `assigned` | Paired with a job, runner not yet reporting work |
| `running` | Runner is executing the job |
| `draining` | Shutting down gracefully |
| `destroying` | Destroy in flight |
| `poison` | Failed to boot `pool.boot_max_attempts` times; left in place for inspection |

## The two control loops

**The scaleset listener** is the fast path. It receives `JobStarted` and
`JobCompleted` callbacks from GitHub and drives the normal lifecycle.

**The GitHub REST reconciler** is the backstop. The listener occasionally drops
callbacks or delivers them with empty fields, so the reconciler periodically
lists the GitHub runners API and joins the result against local state. It
force-destroys:

- rows stuck in `assigned` past `assigned_grace`,
- `running` rows whose runner went idle past `running_idle_grace`,
- runners that registered and then went offline past `assigned_offline_grace`.

With `github.running_offline_grace: 5m`, forced recovery of a running
job requires at least two complete polls spanning five minutes **and**
a row age of at least `running_idle_grace`. Missing and offline observations
share one window. Idle observations have a separate window. A busy signal,
a failed or partial list, a different registration or a new job resets it.
For example, with a 35-minute minimum and a first offline observation at
minute 10, recovery starts no earlier than minute 35. A first idle observation
at minute 120 cannot trigger recovery before minute 125. The default value
of zero disables the extra window. Normal job completion remains immediate.
This adapts the consecutive-observation guard from
[Translatent's change 252a90e](https://github.com/Translatent/actions-runner-scaleset-proxmox/commit/252a90e600016450c9143b1da23047a6fef6cdd0)
with a single opt-in duration and an identity per running job.

In shared-budget mode, unknown VMs and idle registrations without local
rows are logged for review after `orphan_grace`. They are never removed
by the orphan sweeps. Busy registrations are left alone.

Both loops' timings are configurable under `github:` and `pool:` in
[config.example.yaml](../config.example.yaml).

## State model and crash recovery

State lives in-process in
[hashicorp/go-memdb](https://github.com/hashicorp/go-memdb). There is no
on-disk database and no migrations.

A new leader reads the inventory before starting a listener. A failed
node query, failed or truncated GitHub list, unknown power state or failed
store update aborts the pass. The supervisor retries with a new store.

With a shared runner ceiling, all configured scale sets must finish that
pass before any new clone can reserve resources. A running VM must have
a matching GitHub registration. Even if the first poll says idle, it
inherits the full running-job grace period. A stopped guest with a busy
registration blocks recovery. Other verified stopped guests enter the
warm tier in destroy mode. Each guest counts against the budget.

The manager checks allocated IDs against live cluster resources, local
rows, existing reservations, active deletes and the reuse cooldown. The
check and the clone are separate requests. Every successful managed clone
receives a random `gh-scaleset-instance-<uuid>` tag alongside its owner.
An old name and VMID alone never establish ownership. A delete checks the
live identity before shutdown and again before the final delete. An
unconfirmed clone is quarantined, including after a timeout or ID conflict.
See [pilot recovery](profiles-and-scaling.md#optional-shared-runner-memory-ceiling)
for the operational limits.

## Package map

| Package | Purpose |
| --- | --- |
| `cmd/scaleset` | Binary entrypoint and Cobra CLI (`run`, `version`) |
| `internal/app` | Process wiring — config load, leader election, worker supervision |
| `internal/config` | YAML configuration, validation, env-var expansion |
| `internal/githubauth` | GitHub App and PAT authentication |
| `internal/scaler` | `scaleset.Scaler` implementation; job-to-profile routing |
| `internal/router` | Label-matching that maps a job's `RequestLabels` to a profile |
| `internal/pool` | Pool manager, VM state machine, reconcile loop |
| `internal/store` | In-memory state via `hashicorp/go-memdb` |
| `internal/provisioner` | Proxmox client wrapper, clone/start/stop/destroy, guest-agent JIT injection |
| `internal/nodeselector` | Proxmox node placement (`single` / `round_robin` / `least_loaded`) plus affinity rules |
| `internal/ipam` | IP allocation for runner NICs (`noop` / `static`) |
| `internal/schedule` | Cron-driven hot/warm pool-size overrides |
| `internal/canary` | Template canary rollouts and auto-revert |
| `internal/quotas` | Per-org / per-repo concurrency accounting |
| `internal/priority` | Priority-class matching and preemption eligibility |
| `internal/tags` | Proxmox tag schema identifying VMs owned by this scale set |
| `internal/gh` | GitHub REST reconciler — backstop for missed listener callbacks, orphan sweeps |
| `internal/adminapi` | Token-protected admin HTTP API |
| `internal/cluster` | Raft leader election and admin-API reverse-proxy to the leader |
| `internal/observability` | Structured logging, Prometheus metrics, OTLP/HTTP tracing, health probes |
| `internal/fileperm` | Permission checks on operator-supplied secret files |
| `internal/testutil` | Fake Proxmox and fake GitHub servers used by tests |

The source under `internal/...` is the canonical reference for behaviour;
package-level doc comments cover each subsystem's contract and design
rationale.
