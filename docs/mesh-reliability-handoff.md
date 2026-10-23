# Mesh reliability implementation handoff

Date: 2026-10-23. Status: implemented with automated regression coverage
(see "Implementation status" at the end); live two-node acceptance and the
release-time image rebuild are pending.

## Goal and user expectation

Complete the existing mesh so an orchestrator-managed container on node A can
reach a managed container on node B by a stable internal name and the target's
container port. Both standalone containers and Compose services are first-class
targets. Mesh attachment was already enabled in the user's deployment; do not
treat enabling the flag again as a fix.

Example: a client on node A connects to `api.shop.mesh:8080`, where `api` is a
Compose service in stack `shop` on node B. No IngressRule, Service, published
host port or application traffic through the orchestrator is required. The
server must listen on its container interface, such as `0.0.0.0:8080`.

Keep the current per-node subnet, managed `meshrouterd`, and WireGuard design.
Repair discovery, identity refresh, reconciliation and diagnostics before
considering a different networking architecture.

## Starting point and constraints

- Read [CLAUDE.md](../CLAUDE.md), [mesh-network.md](mesh-network.md),
  [mesh-wg-router.md](mesh-wg-router.md), and
  [mesh-egress-fix-plan.md](mesh-egress-fix-plan.md).
- The reviewed working tree contains uncommitted DNS, managed-service lifecycle,
  console sorting and other changes. Preserve them and their tests. Recheck
  findings against the current tree before editing.
- Container operations continue through rootless `nerdctl`. Do not add direct
  containerd calls, host root requirements, host firewall rules, or host routes.
- Retain the existing mesh-specific namespace boundary: TUN, `NET_ADMIN`,
  gateway DNS on port 53 and IP forwarding are confined to rootless-owned
  namespaces. This handoff does not extend privileges to the host process.
  The general constraints in CLAUDE.md predate this managed-router design;
  document the existing exception precisely rather than broadening it.
- Desired cluster changes go through Raft. Runtime observations and peer
  handshake counters are actual state, not a second desired-state database.
- Preserve Raft command numbers and protobuf field numbers. Add fields or
  commands compatibly and regenerate bindings from `.proto` sources.
- Respect intentionally stopped system services. Reconciliation must not undo
  a user's persisted Stop action.
- Mesh remains opt-in. Preserve ordinary egress through existing networks and
  existing `.svc.local`, Services and Ingress behavior.

Out of scope: replacing WireGuard, Kubernetes/CNI platform integration, service
VIPs, application-aware load balancing, automatic database clustering, NAT
relays, network policy/tenant isolation, or rescheduling individual Compose
services across nodes. Compose deployment units remain unchanged.

## Audit evidence and limits

Temporary Go overlay tests reproduced the following on the reviewed tree. They
asserted existing failures for audit purposes; replace them with permanent
regression tests asserting the corrected behavior.

| Finding | Evidence / code entry point |
|---|---|
| Compose joins mesh0 but lacks discovery identity | `ComposeUp` ignores its workload ID; generated YAML has mesh/DNS configuration but no `orchestrator.workload-id` label. See `internal/nerdctl/client.go`. |
| Compose services produce no mesh records | `BuildMeshEntries` only indexes `Containers` with a recognized workload ID. `ComposePS` does not populate mesh IPs or service identity. See `internal/meshidx/meshidx.go` and `internal/agent/agent.go`. |
| Replica-specific names are absent | The index emits the group name, such as `web`, without the instance name `web-0`. |
| Known-node mesh updates are ignored | An authenticated heartbeat advertising new mesh facts leaves the registered facts unchanged. `selfRegisterLoop` also returns immediately for an existing self entry. See `cmd/orchestrator/main.go`. |
| Troubleshooter DNS differs from workload DNS | `RunEphemeral` attaches networks without the resolver arguments used by managed workloads. |

Additional source findings to verify while implementing:

- Host `proxyd` prefers mesh addresses and uses ordinary `net.Dial`, while the
  bridge and mesh routes live inside the RootlessKit namespace. No deliberate
  host-to-mesh route or dialer is configured by this path.
- `meshNetworkLoop` skips reconciliation once the subnet/gateway/CIDR key is
  unchanged, so later network loss or drift is not repaired.
- A stale-network migration can remove workloads before discovering an
  unmanaged attachment. Managed `ingressd`, which now attaches to mesh0, is
  classified as unmanaged. Failed Compose re-ups are logged without retry.

A real TCP request/reply passed between two userspace WireGuard devices on
different virtual /24s using the repository's peer renderer. This verified
encrypted transport and peer configuration in isolation. It did **not** exercise
kernel TUN, CNI forwarding, RootlessKit UDP forwarding, or two physical nodes.
The development environment lacked `/dev/net/tun`; live acceptance is outstanding.

## Required behavior

### 1. DNS naming and identity

Use the following naming contract. Examples assume standalone workload `web`
and Compose stack `shop` containing service `api`.

| Target | Name | Answer |
|---|---|---|
| Standalone singleton | `web.mesh` | Its current mesh IP |
| Standalone replica group | `web.mesh` | Current eligible replica IPs |
| Standalone replica instance | `web-0.mesh` | That instance's current mesh IP |
| Compose service | `api.shop.mesh` | Current eligible instances of that service |
| Compose service instance | `api-1.shop.mesh` | Compose ordinal 1 in this stack instance |

For replicated stacks, aggregate service discovery under the parent group:
`api.shop.mesh` includes `api` instances from all `shop` stack replicas.
Also publish `api.shop-0.mesh` for instances in stack replica `shop-0`, and
`api-1.shop-0.mesh` for its ordinal 1. Do not publish a cross-stack instance alias
such as `api-1.shop.mesh` when it would identify multiple stack replicas.

Implementation requirements:

- Inject the authoritative workload ID into every managed Compose service.
  Read standard Compose project, service and container-number labels from
  inspect output; use the existing Compose project label constant. Do not parse
  identity from container names or generated container IDs.
- Extend actual container state with explicit Compose project, service and
  instance identity as needed. Carry it, together with mesh IP, through both
  protobuf conversion directions and state reports to every node.
- Audit consumers of `ActualContainer.WorkloadID`: labeled Compose containers
  must remain stack services, not become standalone placements or independent
  scheduler recovery targets. Test reconciliation with the new labels present.
- Prefer one canonical inspected container snapshot for discovery. If both
  `Containers` and `Stacks.Services` carry an instance, deduplicate by node and
  container ID before aggregating addresses. Preserve stack presentation data.
- Resolve labels against current Raft workloads and assigned nodes. A label
  alone must not cause an unrelated/manual container to be published.
- Never register a bare stack name with all of its heterogeneous service IPs.
  A database and API in the same stack must have separate records.
- Individual names identify logical instances, not permanent IP allocations.
  Container recreation may change an IP; subsequent DNS answers must reflect it.
- Preserve Compose-local networks and aliases. Do not make bare names such as
  `api.mesh` global aliases for arbitrary Compose services. Initially preserve
  the existing DNS search order; document explicit `.mesh` names for cross-node
  use instead of silently changing how existing short names resolve.
- Lowercase DNS lookup keys. Validate DNS label and full-name lengths. Do not
  silently rewrite invalid names or silently merge two logical owners into one
  record. Validate new conflicting names through the authoritative submission
  path, including the FSM where necessary to avoid races. For incompatible
  existing names, emit an actionable diagnostic and suppress the ambiguous
  record without renaming or stopping workloads.
- Preserve TTL 5, deterministic deduplication, NOERROR/empty for known names
  queried for unsupported types, and NXDOMAIN for unknown names. Multi-A answers
  provide discovery; they do not guarantee balanced traffic or application retry.
- Publish only running instances with a valid mesh address in the reporting
  node's assigned subnet. Exclude removed/unreachable nodes; draining nodes may
  continue serving running containers. Retain last good observations on a poll
  error only until the existing two-minute state expiry.

### 2. Peer identity refresh

Update registered nodes' mesh public keys and endpoints when their authenticated
self-reported facts change. Apply the same logic to the leader's self entry.

- Preserve certificate pinning, join-token admission rules and node identity
  checks. A different node or unregistered certificate cannot update an entry.
- Validate the public key and endpoint before committing. Treat a missing pair
  of fields from an older sender as no update; reject partially specified or
  malformed pairs. Mesh disable/identity clearing is not inferred from blanks.
- Preserve the assigned subnet/address, drain state, resources and other
  unrelated fields. Reusing whole-node registration must not reset them.
  A narrow Raft update command is preferable if existing registration semantics
  cannot guarantee this. Avoid a Raft write for unchanged facts.
- Do not use this change to silently replace gRPC/Raft membership addresses.
- Every node must derive and apply the updated peer configuration without
  restarting the cluster. Node removal removes the corresponding peer.
- Persist keys across ordinary restarts. Explicit key rotation is a distinct
  operation; test recovery from a changed key without implementing a new
  rotation UI in this work.

### 3. Network reconciliation and safe recovery

Recheck the actual mesh network on a bounded periodic cadence even when the
desired subnet key has not changed. Validate subnet, internal mode, mesh route,
gateway, MTU, router configuration and RootlessKit UDP mapping where observable.
Keep steady-state checks inexpensive and avoid replacing healthy containers.

- Readiness for new mesh placements requires the local network and gateway DNS
  configuration to be installed. Report failures clearly and retry them.
  Account for lazy CNI bridge creation on the first attachment: do not make
  placement wait for a bridge that can only exist after that placement. Expose
  post-attachment gateway/listener failures separately and keep retrying them.
- Do not require a recent remote handshake before permitting placement: the
  first workload may be needed to generate traffic. A one-node mesh is valid.
- Make migration a resumable reconciliation operation. Preflight attachments
  before removing any workload. Unmanaged pins must yield a useful error with
  names, without partially tearing down managed applications.
- Coordinate managed ingressd removal/recreation with the system-service
  controller. Restore it only if its persisted desired state is running.
  Do not identify arbitrary managed containers by name alone.
- Retry failed Compose recovery until the project has been restored or desired
  state removes it. Persist enough progress to recover after daemon restart.
  Do not return migration complete solely because the new network exists.
- Existing deployments must gain the required Compose identity labels and DNS
  configuration through a documented, controlled recreation. Do not assume
  editing saved YAML changes already running containers. Identify affected
  workloads and state which require restart; avoid cluster-wide destruction.
- Deleting or replacing a network must not leave placements attached to a
  partially configured replacement. Preserve the current placement gate and
  serialize migration with conflicting local lifecycle operations.

### 4. Host proxy compatibility

For this delivery, host `proxyd` must use its existing reachable backends:
local published loopback port or remote node's SystemPort. Stop selecting mesh
IPs merely because they appear in the config. Add regression coverage for the
case where mesh IPs and usable legacy backends are both present.

Preserve direct mesh dialing by ingressd where it is attached to mesh0, and
direct container-to-container mesh traffic. Do not remove Service allocations,
SystemPorts or existing forwarding RPCs in this change. If a legacy backend is
unavailable, report that condition rather than silently attempting a mesh
address the host cannot reach.

A future host-proxy mesh relay can be designed separately. Moving the host
listener into another namespace alone does not preserve host-facing bindings.
Namespace boundaries are explained in the
[WireGuard namespace documentation](https://www.wireguard.com/netns/).

### 5. Diagnostics

Expose enough local runtime status to distinguish configuration from working
traffic. At minimum include assigned subnet/gateway, network configuration
status, DNS listener status, expected/configured peer count, UDP-forward status,
last successful reconcile and last error. For each peer, expose last handshake
and transmitted/received counters, or an explicit unknown/unavailable state.

Use the existing node diagnostics surface where practical. If router-to-host
status transport is needed, use a bounded, atomically replaced local status
file alongside the existing mesh config, with an observation timestamp. Do not
introduce an unauthenticated network management endpoint. Parse runtime device
status into an explicit allowlist; never publish raw UAPI output, private keys
or preshared keys in status files, APIs, logs or test artifacts. Preserve the
existing protected private-key storage used by the router.

No recent handshake means unverified/idle unless an active probe fails; it does
not by itself prove an outage. Zero peers is valid for a one-node cluster.

Make troubleshooter probes on mesh0 use the same gateway resolver as managed
workloads. Keep probes on other networks unchanged. Separate DNS lookup and
direct-IP connection results so a resolution failure is not called a tunnel
failure. Apply timeouts and remove ephemeral probe containers on completion.

## Implementation map and delivery order

| Change | Primary entry points |
|---|---|
| Compose labels and inspected service identity | `internal/nerdctl/client.go`, `compose_rewrite.go`, `internal/agent/agent.go` |
| Actual-state protocol | `pkg/types/types.go`, `pkg/types/convert.go`, `proto/types.proto`, regenerated `internal/grpc/gen` |
| Service and instance records | `internal/meshidx/meshidx.go`, `internal/discovery`, `internal/proxycfg` and orchestrator config writers |
| Authenticated identity updates | `cmd/orchestrator/main.go`, `internal/raft`, `internal/meshd` |
| Resumable network recovery | `meshNetworkLoop`, `internal/nerdctl/mesh_conflist.go`, managed system-service controller |
| Host proxy compatibility | `cmd/proxyd/main.go` |
| Runtime diagnostics and probes | `cmd/meshrouterd/main.go`, `internal/meshd`, `internal/nettroubleshoot`, `RunEphemeral`, existing web/CLI diagnostics |

Deliver reviewable changes in this order: (1) host proxy regression protection;
(2) identity capture/protocol/DNS; (3) authenticated node fact refresh;
(4) reconciliation and migration; (5) diagnostics and live acceptance.
Add regression coverage with each change. Keep the parts compatible during a
rolling upgrade; do not mark the overall mesh complete until all acceptance
checks below pass.

## Automated verification

Use fake nerdctl executables, inspected-container fixtures, in-memory Raft,
local DNS/gRPC servers and controlled clocks where suitable. Test externally
observable behavior rather than merely checking helper implementations.

Required regression cases:

1. A Compose deployment receives identity labels; API and database instances
   yield separate service names. Another stack's `api` service does not collide.
2. Group and instance lookups return the intended IP sets, including replicated
   stacks, duplicate observations and container recreation with a changed IP.
3. Missing/invalid identity, invalid/out-of-subnet IPs, stopped instances,
   removed nodes and expired reports cannot produce usable records. A transient
   inspect error retains the last good snapshot only within its expiry.
4. DNS supports UDP and TCP, live record updates, known-name AAAA/unsupported
   queries and upstream forwarding. Check both sides of protobuf conversion.
5. Known-node and self updates preserve subnet, drain state and unrelated
   metadata. Invalid credentials/facts fail; unchanged facts do not write Raft.
   Existing admission/authentication tests continue to pass.
6. Drift after initial network success is detected. Migration preflight leaves
   workloads intact when blocked, honors stopped ingressd, retries a failed
   Compose re-up and resumes after daemon restart.
7. Host proxyd can serve a request when mesh records exist, using reachable
   local/remote published backends. Mesh probes receive the correct resolver.
8. Diagnostics distinguish unknown, configured and traffic-verified states;
   secrets never appear in serialized status or logs.

Run `go test ./...`, targeted race tests for changed concurrent packages, and
`go vet ./...`. Run `cd web && npm run build` if frontend changes are made.
An isolated userspace WireGuard TCP test is useful additional coverage, but
cannot substitute for the rootless two-node tests.

## Live two-node acceptance

Provide a repeatable script or runbook with explicit node/container names,
placement and cleanup. Use at least two Linux nodes with rootless nerdctl,
distinct assigned subnets and reachable configured WireGuard UDP endpoints.
Record versions, runtime layout, namespace, mesh CIDR and test timestamps.

Create test workloads without IngressRules, Services or published application
ports. Provide TCP and UDP echo targets on high container ports and a Compose
stack with at least two distinct services. Exercise these pairs in both
directions, with endpoints placed on different nodes:

| Source | Destination | Required checks |
|---|---|---|
| Standalone | Standalone | Direct mesh IP; workload DNS; TCP and UDP payload/reply |
| Standalone | Compose service | Direct IP; qualified service DNS; TCP and UDP payload/reply |
| Compose service | Standalone | Direct IP; workload DNS; TCP and UDP payload/reply |
| Compose service | Compose service in another stack | Direct IP; qualified service DNS; TCP and UDP payload/reply |
| Any managed client | Replica group and individual instances | Exact DNS answer sets and connection to each eligible instance |

Then repeat relevant checks after:

- Recreating a target and observing a changed IP.
- Restarting orchestrator, meshrouterd and a node, one at a time.
- Updating a node's advertised endpoint or test key, preserving its subnet.
- Removing a node; allowing a last-good report to expire after report failures.
- Controlled network drift/recovery in the test cluster, including unmanaged
  pins and a failed Compose recovery attempt.
- Stopping ingressd intentionally and restarting orchestrator: ingressd stays
  stopped while direct mesh traffic continues.

Also verify ordinary outbound DNS/internet access, Compose-local aliases,
existing `.svc.local` TCP Services and ingress through each node still work.
Gateway/DNS readiness and router restart recovery must be observable in status.

At default poll/reconcile intervals, healthy-state discovery changes should
converge within 45 seconds. After loss of reports alone, last-good records must
expire within the two-minute state limit plus config reload and TTL delay
(target at most 135 seconds with a fresh, non-sticky test resolver). Record the
actual timings and any client caching limitations. DNS expiry does not close
existing application connections or guarantee client reconnection.

Do not claim cross-node success from a local network attachment, a running
router container, a rendered peer file, or the isolated userspace test alone.
Capture payload/reply evidence and peer handshake/counter changes without
recording secrets. Failure output must distinguish discovery, route/gateway,
tunnel/UDP forwarding and destination-listener failures.

## Build, rollout and completion

- Document which saved Compose files and existing containers need recreation,
  how progress is tracked and retried, and what users should expect during the
  restart. Do not require manual deletion of active nerdctl name-store records.
- With mixed versions, keep existing standalone records working and treat
  absent new identity fields conservatively. Full new Compose discovery is
  available only after affected nodes and their containers have migrated.
- Preserve system-service desired state and all existing unrelated fixes.
  Do not replace or regenerate WireGuard keys as an upgrade shortcut.
- Rebuild changed system images **before** the full binary. Use the Makefile's
  `REBUILD_IMAGES=1` path for relevant images, then build
  `dist/orchestrator-full`; ordinary builds can reuse committed image tars.
  Verify the bundled image digests/binaries contain the changes and report
  which architectures were built and tested. Verify the separately deployed
  proxyd binary is updated when its code changes.
- Update `production.md`, mesh design/status docs and roadmap claims to match
  the delivered behavior. Include commands for diagnostics and migration.
- Provide test results, live two-node evidence, artifact checksums, and remaining
  limitations in the implementation handoff. If live hosts are unavailable,
  explicitly leave that acceptance item pending; do not label the mesh verified.

Definition of done: corrected regression tests pass, existing ingress/Service
and ordinary egress behavior is preserved, the complete two-node matrix and
recovery scenarios pass, and the documented release artifact contains the
tested binaries and managed images.

## Implementation status (2026-10-23)

| Part | Where | Tests |
|---|---|---|
| 1. Host proxy uses legacy backends only | `cmd/proxyd/main.go` `resolveBackends` | `TestResolveBackendsIgnoresMeshIPs`, `TestProxyServesLocalBackendWhenMeshRecordsExist` |
| 2. Compose identity label + inspected identity, protocol fields 7–9 | `internal/nerdctl` (`ComposeUp`, `ListContainers`, `applyInspect`), `proto/types.proto`, `pkg/types` | `identity_test.go`, `actual_state_test.go` |
| 2. Naming contract, ownership conflicts, DNS validation | `internal/meshidx` (`Build`, `NameConflict`), leader check in `control.scheduleAndPlace` | `meshidx_test.go`, `TestQualifiedComposeNames` |
| 3. Narrow mesh identity update (heartbeat + leader self) | `cmd/orchestrator` `refreshMeshFacts`, `raft.Peer.UpdateNodeMesh` (flag on `cmdRegisterNode`, no new command number) | `TestHeartbeatRefreshesKnownNodeMeshIdentity`, `node_mesh_test.go`, meshd peer tests |
| 4. Periodic drift check, preflighted resumable migration, controller-coordinated system services | `internal/nerdctl/mesh_migrate.go`, `cmd/orchestrator/mesh_runtime.go`, `systemservices.Controller.Suspend` | `mesh_migrate_test.go`, `TestSuspend*` |
| 5. Diagnostics, router status file, probe resolver and stages | `internal/meshd/status.go`, `cmd/meshrouterd`, `internal/nettroubleshoot`, `cmd/nettest`, web troubleshooter | `status_test.go`, `TestFailureStagesAreDistinct`, `TestRunEphemeral*` |

Decisions worth knowing:

- Name conflicts for new submissions are rejected on the leader under a mutex,
  not in the FSM: replaying older log entries under a new FSM rule would drop
  existing workloads, and pre-upgrade followers would not apply it. Existing
  conflicts are suppressed at index time with a logged diagnostic.
- The mesh identity update reuses `cmdRegisterNode` with a `mesh_update_only`
  flag so pre-upgrade followers apply the leader's full node copy instead of
  ignoring an unknown command.
- Ingress and host proxy config still look up standalone records only; stack
  ingress backends keep using SystemPort.

Remaining before the mesh can be called verified:

- Run [mesh-acceptance.md](mesh-acceptance.md) on two rootless hosts and fill
  in its results table.
- At the release tag, rebuild `meshrouterd` (status file, DNS listener status)
  and `nettest` (separate DNS stage) with `REBUILD_IMAGES=1` before
  `dist/orchestrator-full`, verify the bundled digests, and redeploy `proxyd`.
  Until then the committed images lack those two features: diagnostics show the
  router as "status unavailable" and probes report DNS and connect as one stage.
