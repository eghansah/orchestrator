# Worker roles: working plan

Design and requirements: [`control-plane-worker-handoff.md`](control-plane-worker-handoff.md).
This file tracks the order of work and where the code has moved since that
document was written (2026-10-24).

## Assessment against the code (2026-12-22, v0.6.0)

The handoff's design and stage order still hold. These points have changed.

Already in place:
- Idempotent placement by spec hash, stack ownership recovered from container
  labels, and revision checks against stale place/remove calls.
- A cron execution journal on each agent, and fencing of ambiguous workloads.
- Raft over mutual TLS; forwarding limited to ports allocated on the node.
- Workload secrets and registry logins arrive with each placement, so a worker
  needs no global secrets for them.
- Protocol version gating, and `ctl nodes rm` (voter removal and revocation).
- `ctl drain` moves workloads and `ctl undrain` exists, so revisit the handoff's
  Cordon/Drain split before the node UI stage.

Gaps the handoff misses or understates:
- **Joining requires the cluster admin token**, and `install.sh` writes it on the
  node. A worker must join without it (stage 3).
- **Any pinned node certificate may call `PlaceWorkload`, `RemoveWorkload`,
  `RestartWorkload` and `GetContainerLogs`** on any node. Fix this before the
  first worker is admitted (stage 2).
- **Only the leader restarts exited or unhealthy containers.** A disconnected
  worker restarts nothing, though the handoff expects local restarts (stage 2).
- **The revision check leans on the local replica.** A worker must persist the
  newest revision seen, removals included (stage 1, assignment cache).
- **Agents send reports to every node.** Workers should report to control-plane
  nodes only (stage 2).
- Resource limits and replicas sharing a node are new: a worker's snapshot and
  reports must carry them.

## Stage 1: separate the code, change no behaviour

Every node stays a Raft voter throughout this stage.

- [x] **Agent reads cluster state through `agent.Cluster`** (registry CAs,
      workload record, assigned stacks, cron firing). `*raft.Peer` implements it.
- [x] **Observed state owned by the control plane** (`internal/observed`). The
      reconciler, deployer, web console and mesh index read it; the agent holds
      only its own state.
- [x] **Assignments saved on the node** (`<data-dir>/agent/assignments.json`):
      revision, kind, name and ports, so names and stale-request checks survive
      a restart without a replica. Removed workloads keep their revision.
- [ ] **Node-scoped configuration.** `proxycfg`, `ingresscfg`, `meshidx` and the
      mesh runtime take the full `ClusterState`. Give each an input holding only
      what a node needs. `internal/agent` still imports `internal/raft` through
      `proxycfg` and `meshidx` until this is done.

Left for a worker (stage 3): refuse a request when the assignments cannot be
saved (today it is logged), prune old removal records, and tie revisions to a
cluster identity so a restored cluster is not refused.

## Stage 2: worker protocol and authorization

Must be done before any worker joins.

- [ ] Node-scoped snapshot/watch, carrying limits and replica placement.
- [ ] Only the current leader may place, remove, restart or read logs; today any
      pinned node certificate may.
- [ ] Workers restart their own exited and unhealthy containers while
      disconnected.
- [ ] Workers report to control-plane nodes only.

## Later stages

3. `--roles` flag, and enrollment without `AddVoter` or the admin token.
4. Worker-fed DNS, mesh, ingress and service ports.
5. Promotion and demotion of existing nodes.
6. Node roles in `ctl`, `--json`, MCP and the web console.
7. Multi-node acceptance and migration runbook.

Until stage 3 ships, every member still holds the whole cluster state: none of
this is a security boundary yet.
