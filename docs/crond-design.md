# Distributed Cron Design

> **Recovery follow-up:** failover recovery of claimed/running firings, result
> fencing and retry-cap ordering are designed in
> [`hardening-designs.md`](hardening-designs.md) §B.

> A plain-language design for running scheduled, image-based jobs across the
> cluster: "at 03:00 every day, pull this image and run it, on whichever node
> has room" — with a guarantee that a job never silently fires twice or
> silently never fires.

## The problem, in one picture

A cron job isn't a long-running workload like a container or a compose stack —
it's a one-shot task that only exists at the moment it fires:

```
03:00:00  ──►  pull image  ──►  run container  ──►  record exit code  ──►  gone
```

The hard part isn't running the container — `nerdctl pull` + `nerdctl run --rm`
already does that today. The hard part is **deciding, across a whole cluster of
nodes that can each go up and down independently, exactly which node runs this
job at this scheduled time, and making sure that decision only gets made once.**

If two nodes both think "nobody's claimed the 03:00 backup job yet" at the same
moment, you get it double-run. If the node that was *supposed* to run it is down
and nobody notices, you get it silently skipped. Both are bugs a cron system
has to design against, not just hope don't happen.

## The key idea: reuse the cluster's own consensus, don't add a database

An earlier version of this design reached for an external Postgres database:
job firings would be rows with a `UNIQUE(job_id, scheduled_at)` constraint, and
`INSERT ... ON CONFLICT DO NOTHING` would be the tie-breaker if two nodes raced
to claim the same firing.

That works, but it solves a problem this project doesn't have to import a
solution for. **The orchestrator already runs a Raft cluster whose entire job is
serializing writes so every node agrees on exactly one outcome** — that's the
same guarantee a unique constraint gives, and it's already running, already
replicated, and already what `ContainerSpec` / `ComposeStackSpec` go through.

So: **no new binary, no new database. Cron is a subsystem inside the existing
orchestrator process**, and a job "firing" is just another kind of Raft log
entry.

```
              ┌─────────────────────────────────────────┐
              │              Raft log (existing)         │
              │  ... ContainerSpec created ...            │
              │  ... ClaimFiring{job=backup, t=03:00} ... │  ← new entry kind
              │  ... FiringResult{backup, t=03:00, ok} ...│
              └─────────────────────────────────────────┘
```

If two nodes ever raced to claim the same `(job_id, scheduled_at)`, the FSM's
`Apply` rejects the second one — the same way it already rejects conflicting
state changes today. There's no window for a double-claim because Raft only
ever commits entries in one order, applied by one state machine.

## The pieces

| Piece | What it does | Where it lives |
|---|---|---|
| `CronJobSpec` | job definition: schedule, image, command, delivery tag, timeout, concurrency policy | Raft desired state, alongside `ContainerSpec`/`ComposeStackSpec` |
| Scheduler tick | on the leader: "is any job due? if so, claim it" | new loop next to the existing `Reconciler` |
| `ClaimFiring` | Raft entry: "job X, scheduled for T, assigned to node Y" | Raft log / FSM |
| Firing execution | `nerdctl pull` + `nerdctl run --rm`, capture exit code | node agent, same code path that runs containers today |
| `FiringResult` | Raft entry: "job X at T finished on node Y: exit 0 / failed / lost" | Raft log / FSM |
| Firing history | bounded, pruned list per job | Raft state, queryable via `ControlService` |

Nothing here is a new category of machinery — it's the existing desired
state / Raft log / agent execution / actual state pattern, applied to jobs
instead of containers.

## How a firing happens, step by step

1. **Leader's scheduler tick** (runs alongside the existing `Reconciler` loop)
   walks `CronJobSpec`s and computes each one's next due time from its
   schedule. When one is due:
2. **Pick a node.** Reuse the same `pickNodeExcluding` logic that already picks
   a node for a new container — any healthy node, not just the leader. This is
   what makes it "any-node execution" rather than "leader-only."
3. **Commit `ClaimFiring{job_id, scheduled_at, node_id}`** through Raft. This is
   the linearization point — whichever entry commits first for a given
   `(job_id, scheduled_at)` wins; a duplicate attempt (e.g. from a leader
   election race) is rejected by the FSM.
4. **Target node's agent** sees the claim addressed to it (same watch pattern
   used for placement decisions today), runs `nerdctl pull` (skipped if the
   image is already cached locally) then `nerdctl run --rm` with the job's
   timeout enforced.
5. **Agent reports the result** — exit code, duration, stdout/stderr tail — back
   through a `FiringResult` Raft entry (or a state-report RPC that the leader
   turns into one, matching how actual container state is reported today).
6. **History**: the firing's record — claimed, ran, node, exit code, timing —
   becomes visible immediately through `ControlService`, no separate query
   path.

```
  Leader                         Node B                        Raft log
  ──────                         ──────                        ────────
  tick: "backup" due
  pickNodeExcluding() → B
  commit ClaimFiring ──────────────────────────────────────►  [claimed: backup@03:00 → B]
                                 sees claim addressed to it
                                 nerdctl pull + run --rm
                                 job exits 0
  ◄───────────────────────────  reports result
  commit FiringResult ──────────────────────────────────────►  [result: backup@03:00 ok, 4.2s]
```

## Handling node failure (the part hash-based scheduling gets wrong)

This is the requirement that ruled out "just hash the job name to a node" —
that approach can't tell the difference between "node is slow" and "node is
gone," so it can't make a correct at-least/at-most-once decision. Reusing the
cluster's existing node-liveness tracking (the same heartbeat/membership state
that already drives `NodeHealthy` / `NodeUnreachable` and container
re-placement) fixes this for free:

| When | At-least-once | At-most-once |
|---|---|---|
| Node goes down **before** claiming | leader picks a different healthy node | same — no firing has happened yet, so it's free to reassign |
| Node goes down **after** claiming, before reporting | leader waits out the job's timeout, then treats the claim as lost and **reschedules** on another node | leader waits out the timeout, then marks the firing **failed** — never re-runs, since a re-run could double the effect |
| Orchestrator itself was down at the scheduled time | **catch-up**: fire once on restart if within a configurable catch-up window | **skip**: the missed window is gone, don't fire late |

The delivery tag is a per-job property, not global — a log-rotation job and a
payment-reconciliation job need different answers to "is it worse to skip a
run or to double-run it."

## Stability details worth deciding up front

- **Concurrency policy** (`Allow` / `Forbid` / `Replace`, per job): what happens
  if the previous firing of a job is still running when the next one comes due.
  Default `Forbid` — a slow job shouldn't pile up overlapping runs of itself.
- **Hard execution timeout** per job. Without one, a hung job occupies a node's
  capacity indefinitely and also blocks the leader from ever deciding the
  firing is "lost" for failover purposes.
- **Image pull reuse.** `nerdctl` already caches layers locally, so a job that
  runs every 5 minutes doesn't re-pull the full image each time — only new
  layers. No extra bookkeeping needed here beyond what nerdctl gives us.
- **History pruning.** Keep the last N firings per job (configurable) in Raft
  state so the log doesn't grow unbounded — old firing records are pruned by a
  follow-up Raft entry, the same way other bounded histories in this project
  work.
- **Errors propagate verbatim.** A failed firing's stderr tail is stored and
  surfaced as-is in the history record — consistent with how nerdctl errors are
  handled everywhere else in this project.

## What we're explicitly not doing

- **Not standing up Postgres or any external database.** The whole point of
  this design is that Raft already gives the exactly-once guarantee the
  earlier design needed a database for.
- **Not adopting Temporal.** It was reconsidered against the any-node-placement
  and delivery-semantics requirements, but those requirements are met by
  machinery this project already runs (Raft consensus + node liveness +
  placement). Pulling in a workflow engine would be new infrastructure to
  operate for a problem that's actually already solved here.
- **Not a separate `crond` binary.** Earlier notes proposed following the
  `proxyd`/`ingressd` pattern (a separate process managed by systemd). That
  made sense when coordination needed its own database connection independent
  of the orchestrator; it doesn't once coordination *is* the orchestrator's
  own Raft log. Cron becomes a subsystem of the one binary, like the
  scheduler/reconciler already are.

## Web UI

Follows the existing list/detail pattern already used for Ingress, Workloads,
etc. (`web/src/pages/*.tsx`) — a new `CronJobs.tsx` (list) and
`CronJobDetail.tsx` (detail) pair, not a new UI paradigm.

**`CronJobs` (list page)** — creation + overview:

- Table of jobs: name, schedule (human-readable, e.g. "every day at 03:00"),
  image, delivery tag (at-least-once / at-most-once), last result (✓/✗ + time),
  next run time.
- "Create job" form: name, image, command, cron expression (with a plain-
  language preview of what it means, same spirit as the mesh CIDR safety
  checks — don't let someone submit `* * * * *` without seeing "runs every
  minute" first), delivery tag, concurrency policy, timeout.
- Row actions: pause/resume, run now (manual trigger, still goes through the
  same `ClaimFiring` path so it's still deduped and recorded), delete.

**`CronJobDetail` (monitoring page)** — this is the "monitoring running
schedules" half:

- Header: schedule, image, delivery tag, concurrency policy, next scheduled
  run, currently-running firing (if any) with the node it's on and elapsed
  time.
- **Firing history table**: scheduled time, node it ran on, status
  (claimed / running / succeeded / failed / lost), duration, exit code —
  sourced directly from the `FiringResult` records in Raft state, same as
  `ContainerDetail` reads actual container state today.
- Expandable row per firing showing the captured stderr/stdout tail for failed
  runs, since errors are propagated verbatim rather than swallowed.
- Live-ish view of in-flight firings (poll, matching how `Workloads`/
  `NodeDetail` already refresh actual state — no new push/streaming mechanism
  needed for a first version).

`ctl` gets the same surface for scripting: `ctl cron create/list/delete/pause/
resume/run-now`, `ctl cron status <job>` for history.

## Rollout

1. **`CronJobSpec` + Raft plumbing.** Add the type, FSM `Apply` cases for
   `ClaimFiring`/`FiringResult`, `ctl cron create/list/delete`.
2. **Scheduler tick + claim/execute/report loop**, single node type (containers
   only — no compose stacks as cron targets initially).
3. **Failure handling**: timeout-based "claim lost" detection, at-least/
   at-most-once rescheduling.
4. **History + `ctl cron status`**, mirroring how workload status is already
   surfaced.
5. **Web UI**: `CronJobs` list/create page, `CronJobDetail` monitoring page —
   can land as soon as step 1-2 expose the gRPC surface; doesn't need to wait
   for failure handling to be useful.
6. **Concurrency policy + catch-up window**, once the basic path is proven.

## In one sentence

Treat a cron firing as just another Raft-committed state transition — reusing
the consensus, node-liveness, and placement machinery the orchestrator already
has — instead of importing a database or a workflow engine to solve a
uniqueness problem the cluster already solves for its own state.
