# Single-binary control-plane and worker role handoff

Date: 2026-10-24. Status: design and implementation plan; not implemented.

## Objective and decisions

Keep one `orchestrator` node-daemon binary that can run the control-plane role,
the worker role, or both in one process. Separate responsibilities and cluster
membership without creating separate manager and agent executables. Existing
`ctl`, proxyd and managed system-image artifacts remain supported.

Use Kubernetes terminology in the frontend wherever the underlying behavior
matches: Control Plane, Worker, Nodes, Ready, Cordon, Uncordon, Drain, Services,
NodePorts, Headless Services and Ingress. Preserve the orchestrator's rootless
nerdctl runtime and first-class Compose support. This is terminology alignment,
not Kubernetes API, manifest or workload-controller compatibility.

This handoff extends [mesh reliability](mesh-reliability-handoff.md) and
[Services navigation](services-menu-spec.md). Coordinate recovery and fencing
with [hardening-designs.md](hardening-designs.md); replace its assumption that
an agent can reconstruct ownership by reading local Raft with the durable
assignment cache specified here. Preserve current implemented behavior and
uncommitted work; recheck code before implementing.

The intended legacy-application preparation workflow is specified in
[Linux workspaces and image capture](linux-workspaces-handoff.md): browser
terminal with optional SSH, custom ports, retained mutable rootfs, then image
capture/publication. Workspace lifetime must not use destructive ordinary
container replacement or automatic relocation; the owning worker executes
terminal/capture operations while the control plane handles authorization and
desired state. Account for this use case in assignment recovery and Drain.

## Role and startup model

Proposed flag: `--roles=control-plane,worker`, accepting either or both roles.
Role order is immaterial; duplicates, empty lists and unknown roles are errors.
During the compatibility release, omitted roles preserve the current combined
behavior. Installation examples for new nodes must always set roles explicitly.

| Invocation | Starts | Does not start |
|---|---|---|
| `orchestrator --roles=control-plane ...` | Raft, management API/UI, scheduler and cluster controllers | Local workload agent, runtime probe, mesh/ingress/NodePort runtime |
| `orchestrator --roles=worker ...` | Node agent, configuration connection, local reconciliation and configured networking components | Raft voter/transport, scheduler, management API/UI |
| `orchestrator --roles=control-plane,worker ...` | Both sets in the same process | No second node identity or second daemon |

- Bootstrap requires the control-plane role. A worker-only node cannot bootstrap
  a cluster, participate in elections, or automatically become control plane.
- A control-plane-only node must start without nerdctl, containerd, RootlessKit
  or `/dev/net/tun`. It can serve embedded image artifacts when configured, but
  does not start runtime containers to do so.
- A worker needs manager addresses for initial enrollment and reconnect, plus
  persisted trusted control-plane discovery data. Control-plane nodes use Raft
  membership; workers never use Raft as a configuration-subscription mechanism.
- Roles in local flags express requested capabilities. Persisted, administrator-
  authorized membership defines effective roles; a local flag or heartbeat
  cannot grant control-plane authority. Show configuration mismatches clearly.
- Combined mode has one node ID, certificate, data directory and health record.
  It uses the same assignment semantics as remote workers. Avoid a privileged
  local execution path that bypasses authorization or generation checks.
- Runtime services such as meshrouterd, gateway DNS, proxyd and ingressd run on
  worker-capable nodes when configured. Control-plane-only nodes do not promise
  NodePort/Ingress listeners. Keep system-service Stop/Start desired state.
- Reject explicitly incompatible startup options. Default runtime options must
  not accidentally initialize worker components on a control-plane-only node.
- Do not change roles solely by restarting with different flags. Role removal
  needs the membership workflow below; never abandon running workloads or an
  active voting member because a startup flag changed.

## Responsibilities and interfaces

Control-plane nodes replicate authoritative desired state through Raft. The
leader performs placement, replica reconciliation, job scheduling, node health
decisions and membership changes. Followers serve authenticated management
requests using existing forwarding behavior and participate in failover.

Workers execute committed assignments through nerdctl, report actual state and
maintain local runtime/networking. Workers receive only configuration needed to
do those jobs, not a copy of the whole Raft FSM. In particular, do not distribute
global LDAP bind credentials, OpenBao administrative credentials, unrelated
workload secrets or administrative tokens to workers.

Refactor the existing dependencies before adding worker-only startup:

| Current dependency | Required boundary |
|---|---|
| `agent.Config.Peer` and direct `peer.State()` reads | Narrow node configuration/trust provider and durable local assignment inventory |
| `control.Reconciler` using `agent.Agent` as the cluster observation store | Control-plane-owned actual-state store, independent of a local agent |
| Per-node config writers reading full cluster state | Control-plane-generated node configuration; worker validates and installs it |
| Heartbeat admitting every caller as a Raft voter | Distinct node enrollment and explicit voting-member admission |
| Agent reports sent to every peer | Reports to the active control plane; derived endpoint/config updates published to workers |
| Any pinned node certificate authorizing execution RPCs | Caller role, node identity, target ownership and assignment generation authorization |

Keep desired state and cluster configuration in Raft. High-frequency reports,
metrics and peer counters remain observed state. Rebuild observations promptly
from workers after a leader change; do not write every report into Raft. Do not
interpret an initially empty observation store as evidence that all workloads
have disappeared and immediately replace them.

## Worker protocol and local persistence

Use authenticated gRPC with a versioned, node-scoped snapshot/watch protocol.
Extending the current service or adding a worker-session service is acceptable;
document concrete messages and authorization before implementation. The minimum
contract is:

1. **Enrollment and heartbeat:** bind the presented certificate to the node ID,
   admitted roles, addresses, runtime capabilities, resources and mesh identity.
   Keep worker enrollment distinct from control-plane admission.
2. **Complete initial snapshot:** assigned workloads and generations; explicit
   removal intents; trusted control-plane identities; node-local trust material;
   mesh subnet/peers; applicable DNS, Headless Service, NodePort and Ingress
   configuration; protocol version and cluster identity.
3. **Ordered changes and acknowledgements:** carry configuration revision,
   observation publication sequence and leadership/session epoch. A worker
   acknowledges installed configuration and separately reports runtime outcome;
   acknowledgement is not proof a container is healthy.
4. **Actual-state reports:** workloads, Compose service identity, runtime status,
   resources and local networking diagnostics. Authenticate the reporting node
   and reject reports claiming another node's identity or assignment.
5. **Reconnect:** retry known control-plane endpoints with bounded backoff,
   timeouts and jitter. Resolve the active leader, request a fresh complete
   snapshot when history is missing, and reconcile before becoming Ready.

The wire design must reject old-cluster messages, stale sessions, reordered
updates and duplicate commands. Do not use the Raft config index alone as the
revision for endpoint updates: observed addresses can change without a new
desired-state write. An incremental stream gap requires resynchronization;
truncated or failed snapshots must never be applied as empty desired state.

Persist local assignment IDs, specifications without unnecessary plaintext,
generations, acknowledged configuration and removal progress atomically under
the node's data directory. Recover ownership of running containers and Compose
projects after daemon restart before reporting absence or recreating them.
Runtime inspection corroborates ownership; labels alone do not grant it.

Keep resolved secrets out of Raft, ordinary cached configuration, logs and status
APIs. Deliver only assigned secrets over authenticated channels and use existing
protected runtime staging. Define restart behavior when reboot clears staging
and the control plane is unavailable: keep surviving workloads running; mark
recreation requiring unavailable secrets as blocked rather than inventing values
or restarting unrelated workloads.

Assign each desired workload operation an ownership generation and stable
operation ID. Replays with the same generation must not restart a healthy
container. Persist removal tombstones until cleanup succeeds. CronJob execution
also needs durable firing-ID deduplication; this role split must not claim
exactly-once external effects. Reuse the recovery design rather than creating a
second incompatible execution protocol.

## Security and leadership

- Use distinct enrollment authorization for workers and control-plane members,
  while preserving certificate pinning and authenticated join behavior. The
  existing general-purpose join token must not silently become a worker's path
  to voting membership. Existing voters remain authorized during migration.
- Node identity, role and scheduling eligibility are separate. Workers may
  report their own observations and receive their own configuration; they may
  not mutate cluster roles or instruct other agents to place/remove workloads.
- Execution/removal requires committed assignment ownership and leadership
  fencing. A control-plane certificate alone is insufficient for a partitioned
  former leader to issue fresh mutations. Specify the session/generation fence
  and test delayed commands across leadership changes.
- Preserve deny-by-default checks for unary and streaming RPCs. Scope legacy
  forwarding/log/exec/probe requests to authorized workloads and allocated ports;
  do not retain unrestricted peer-to-localhost access as an accidental shortcut.
- Distribute only trust and network metadata needed by workers. Send ingress
  private keys only to configured ingress nodes. Never serialize raw private
  WireGuard keys or raw device UAPI into diagnostics/configuration broadcasts.
- Workers expose no management web console or ControlService mutation API.
  Management requests go to control-plane endpoints. Preserve authenticated
  remote diagnostics through the control plane.
- Coordinate with the transport-security design: control-plane Raft traffic and
  role-changing RPCs need authenticated transport. Role flags do not establish
  security isolation on an unauthenticated consensus transport.

## Scheduling, Cordon and Drain

Store roles, observed health, administrative scheduling eligibility and drain
progress separately. A heartbeat must not clear Cordon or reset an administrator's
role decision. A control-plane follower is healthy; it is not NotReady merely
because it is not leader.

- New applications and scheduled jobs require effective worker capability,
  usable runtime, Ready state and scheduling enabled. Apply the same filter to
  standalone placement, Compose stacks, replicas, CronJobs and manual run paths.
- **Cordon:** prevent new placement; retain current workloads and local restart
  of their existing assignments. **Uncordon:** permit new placement after worker
  readiness checks. Neither action changes Raft membership.
- **Drain:** cordon first, then gracefully remove/relocate eligible application
  assignments, tracking observable progress and failures. Do not report completion
  until confirmed cleanup. Preserve configured node networking/system services
  while needed; draining application work does not demote the control plane.
- Local volumes, pinned placements, insufficient destination capacity, ambiguous
  shutdown and unavailable required secrets must appear as explicit blockers.
  Do not automatically relocate unsafe stateful workloads. Respect application
  shutdown timeouts; no force eviction or data deletion by default.
- Current `DrainNode` only changes node status and blocks scheduling. Keep that
  legacy RPC compatible and present its behavior as Cordon in the new frontend.
  Add a separately specified resumable operation for actual Drain; until it is
  implemented, do not offer a misleading Drain action.
- Map legacy draining nodes to scheduling disabled while preserving their
  independently observed health. Add fields compatibly instead of reinterpreting
  stored enum numbers. Full taints/tolerations and PodDisruptionBudgets are out
  of scope; do not imply they exist in help text.

## Control-plane outage and partition behavior

| Condition | Required behavior |
|---|---|
| One control-plane node fails with quorum remaining | Elect/locate the leader; workers reconnect without recreating healthy applications |
| Quorum is lost | Reject new cluster mutations/placements; existing containers and networking processes continue |
| Worker disconnects from the control plane | Preserve acknowledged assignments, routes and peer configuration; reconnect and expose degraded connectivity |
| Worker restarts while disconnected | Restore validated local configuration, inspect and adopt owned runtime objects; no new unassigned work |
| Old leader sends a delayed mutation | Reject it according to the session/ownership generation fence |
| Worker returns after reassignment/removal | Reconcile with committed ownership and tombstones; do not resurrect superseded assignments |

Do not treat stream closure, a timeout or a lost majority as a removal command.
Existing assignments may reconcile locally under their restart policy; workers
cannot schedule new CronJob firings or allocate new workloads themselves.

A disconnected worker may still run its applications. Loss of heartbeat alone
does not prove termination. Preserve the conservative fencing/recovery rules for
stateful work; do not place a replacement singleton on another node without the
required stop acknowledgement, fencing or explicit recovery policy.

Networking continuity has a specific limit: keep gateway DNS, tunnels and proxy
processes running from the last installed desired configuration. Preserve the
existing two-minute observed-state expiry for remote mesh endpoint publication.
Without fresh observations, remote DNS records expire even though cached tunnel
routes still exist; known headless aliases may have empty answers. Surface this
as stale discovery and test it. Do not refresh endpoint timestamps merely because
a cached snapshot was reloaded. Do not promise uninterrupted discovery throughout
an arbitrary control-plane outage. Extending that guarantee requires a separate
endpoint-liveness design; a role split must not silently introduce immortal stale
IP records.

## Frontend nomenclature and scope

| Area | Required terminology / behavior |
|---|---|
| Node Roles | `control-plane`, `worker`; a combined node displays both badges |
| Node health | Ready / NotReady / Unknown, with reasons and observation time |
| Scheduling | Scheduling enabled/disabled, independent of Ready and roles |
| Node actions | Cordon, Uncordon; Drain only when real eviction/recovery exists |
| Control-plane detail | Leader / Follower and quorum/member health in an advanced section |
| Services menu | Keep Headless Services, NodePorts and Ingress from the existing spec |
| ClusterIP | Remains deferred until virtual-IP allocation and forwarding are implemented |
| Workloads | Retain Workloads, Containers, Replicas and Compose stacks where accurate |
| Kubernetes controllers | Do not rename ordinary containers/stacks to Pods, Deployments, ReplicaSets or StatefulSets without their semantics |
| System processes | Keep System Services separate from application Services |

Add Role, Ready, Scheduling and connection/configuration freshness to Nodes and
node detail. Make unavailable actions explain why, such as a control-plane-only
node having no application runtime. Keep table sorting by name and existing deep
links, API names and export/import compatibility. Do not introduce unrelated
navigation changes, Kubernetes-only resources or a Kubernetes API translation layer.

This terminology follows Kubernetes' separation of
[control-plane and node components](https://kubernetes.io/docs/concepts/overview/components/),
[unschedulable nodes](https://kubernetes.io/docs/concepts/architecture/nodes/#manual-node-administration),
and [Drain](https://kubernetes.io/docs/tasks/administer-cluster/safely-drain-node/).
Use familiar terms while documenting this orchestrator's actual guarantees.

## Membership and migration

Recommended production topology: three control-plane voters plus worker nodes;
combined nodes remain supported where appropriate. One combined node remains a
valid development deployment without high availability. Worker count does not
change the voting majority. Never attempt to preserve quorum by automatically
promoting workers after a partition.

Upgrade in these stages:

1. **Refactor with unchanged behavior.** Decouple local agents/configuration from
   Raft, add durable assignment recovery, and keep existing nodes combined voters.
   Exercise the new interfaces locally before changing topology.
2. **Upgrade every existing voting node.** Add compatible role/capability fields,
   protocol negotiation and node-scoped configuration, retaining the old RPCs as
   needed. Freeze role changes until all voters understand the protocol. Absent
   role fields mean legacy combined membership, not an implicit worker downgrade.
3. **Add workers.** Test fresh worker enrollment without a Raft listener/directory.
   Confirm tasks and all networking modes work through published configuration.
   Require minimum control-plane versions; do not send worker-only enrollment to
   an old leader that unconditionally calls `AddVoter`.
4. **Select the retained control-plane set.** Record its health, data backups,
   membership and quorum requirements. Add/catch up replacements before removing
   existing voters. Back up using a documented node-consistent procedure; never
   copy another live node's Raft directory as a membership shortcut.
5. **Demote excess voters one at a time.** Verify remaining quorum, transfer
   leadership first when needed, commit a resumable role transition and remove
   the member through the Raft configuration API. Confirm the removal, then stop
   its Raft component and retain its worker identity/cache/runtime assignments.
   Reuse node ID, certificates, mesh key/subnet, service IDs, ports and volumes.
6. **Optionally dedicate control-plane nodes.** Cordon/drain application work
   before removing worker capability. Withdraw runtime/network listeners only
   after their traffic has an intended destination. Do not stop a needed ingress
   endpoint merely because Raft membership changed.

Role changes are administrator operations recorded through the control plane.
Promotion must authenticate control-plane admission and catch up a non-voting
member before voting membership is granted. Specify the concrete promotion,
demotion and restart state machines, including crash recovery between each step.
Use quorum checks from actual Raft configuration, not just node-table role labels.
Refuse removal of the last control-plane member or transitions that cannot be
committed safely. Stopping a process is not equivalent to removing a voter.

Retain retired Raft data as a protected backup during the migration window, but
never open it in worker-only mode. Mark the completed transition durably so a
restart or omitted flag cannot reactivate an obsolete voter. Workers that once
held full Raft state still have historical sensitive data in their backups;
document retention/cleanup separately from live role authorization.

Do not automatically roll a migrated worker back to an older binary that assumes
every node is a voter. Support rollback before membership changes; after that,
restore roles through the supported transition workflow. Document per-stage
rollback limits and a resumable migration status visible to operators.

## Implementation order and review boundaries

| Phase | Deliverable | Primary entry points |
|---|---|---|
| 1 | Role/schema design, narrow configuration interfaces and recovery invariants | `pkg/types`, `proto`, `internal/agent`, `internal/control`, `internal/raft` |
| 2 | Node-scoped snapshot/watch, durable cache, idempotent assignments and role-aware authorization | `proto/node.proto`, `internal/tlsutil`, agent/control wiring and new session/cache packages |
| 3 | Single-binary startup gates, pure control-plane operation and worker enrollment | `cmd/orchestrator/main.go`, system-service registration, installers/configuration |
| 4 | Worker-fed DNS/mesh/Ingress/NodePort configuration and observations | Config writers, `internal/meshidx`, `internal/meshd`, worker network reconciliation |
| 5 | Membership transition workflow, compatibility and fault recovery | `internal/raft/peer.go`, control RPCs, CLI and persisted migration state |
| 6 | Kubernetes-aligned node UI, Cordon/Uncordon and accurate maintenance actions | Web API, `web/src/api.ts`, Nodes/NodeDetail, relevant CLI help |
| 7 | Multi-node acceptance, migration runbook and release artifacts | Tests, docs, installer/Makefile configuration |

Append protobuf fields and Raft command types; do not reuse numbers or hand-edit
generated bindings. A new worker feature must not depend on an old follower
silently interpreting an unknown command. Feature-gate new commands/topology
changes on a fully capable control plane. Persist roles in snapshots and include
them in backup/export inspection without pretending that importing desired state
automatically reconstructs live consensus membership.

One build must contain all role implementations. Existing plain/full packaging
variants may remain; neither may become a role-specific binary. Full bundles
continue embedding the configured system images. Rebuild changed image artifacts
before the full binary and identify which companion binaries require redeployment.

## Verification and definition of done

Automated regression coverage must establish:

- All startup combinations and legacy defaults; pure control-plane operation
  without nerdctl; workers opening no Raft listener or management API.
- Scheduling, manual execution and job paths rejecting non-worker/cordoned nodes;
  existing work surviving Cordon; health remaining independent of scheduling.
- Enrollment role checks, cross-node impersonation denial, control-plane-only
  mutations, streaming authorization and obsolete-leader command rejection.
- Complete snapshots, stream gaps, reordering, duplicate updates, reconnect,
  secret redaction and atomically persisted local state.
- Agent restart with surviving standalone/Compose objects; repeated assignments
  causing no restart; durable removal and firing-ID recovery.
- Worker-installed mesh DNS, headless pinned/group targets, legacy `.svc.local`,
  Ingress and NodePorts with no direct Raft dependency. Preserve aliases' currently
  documented name-binding behavior; do not change it incidentally during this split.
- Quorum-aware promotion/demotion, leader transfer, process crashes between
  transition steps, old-version admission rejection and inability to self-promote.
- UI terminology, maintenance actions, role badges, old links and sorted tables.

Run relevant Go tests, race tests for changed concurrent components, `go vet
./...`, and the frontend build. Include a single-process combined-mode smoke
test plus multi-process integration tests; mocks alone cannot verify consensus.

Live acceptance needs at least three control-plane instances and two workers,
with dedicated control-plane nodes and combined mode both exercised. Record the
failure domains; three processes on one host do not demonstrate host-failure HA.
Test fresh enrollment, migration from combined voters, leader loss, quorum loss,
worker/agent restart, partition/reconnect and a crash during demotion. Verify
container identities, ports, volumes and pinned DNS targets remain correct.
Repeat the [mesh acceptance matrix](mesh-acceptance.md), including configuration
expiry during a prolonged control-plane outage and recovery afterwards.

Completion requires one deployable binary for every role, workers independent
of Raft, exclusive control-plane consensus membership, scoped authentication,
durable local recovery, safe migration and live acceptance evidence. Report
untested scenarios explicitly; writing this plan or passing unit tests alone
does not complete the role split.
