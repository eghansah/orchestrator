# Implementation handoff for Claude

Implement the repository review recommendations below in small, independently
reviewable changes. Prioritize authentication, Raft correctness, and recovery
before refactoring or adding features. Recheck each finding against the current
code before editing: this handoff describes the working tree reviewed on
2026-10-19, including uncommitted changes.

## Progress (branch `hardening`)

| Task | Status | Commit |
|---|---|---|
| In-flight work separated | done | `e3d1036` |
| 1. Authenticate every node RPC + join hardening | done | `14fad32` |
| 2. Propagate FSM rejections | done | `e404605` |
| 3. Immutable state snapshots | done | `6baf501` |
| 4. Deterministic cron pruning | done | `1bac125` |
| 5. Workload recovery | done — [`hardening-designs.md`](hardening-designs.md) §A, seven steps | `2fe47ac`…`be9af59` |
| 6. Replica reconciliation | done | `e6c4c57` |
| 7. Cron recovery | done (agent journal live-verified) — §B | `ecb8333` |
| 8. Raft/CLI transport security | done (live-verified on two local nodes) — §C; needs a full-cluster restart to deploy | `ab94b19` |
| 9. Bounded cron output | done (live-verified) | `1456347` |
| 10. Per-arch embedded images | done (arm64 ingressd image not buildable on the dev host) | `772d4dd` |
| 11. CI + doc refresh | done; the webui→control consolidation it deferred until 5/7/8 land is still to do (they have landed) | `6310daf` |

Still needs a live environment: cross-node cluster behavior (join, failover,
mesh traffic) after Task 1's join changes; `make release` with an arm64 Docker
builder; booting the arm64 bundle on arm64 hardware.

## Working constraints

- Read [CLAUDE.md](../CLAUDE.md) first (the repo has no `AGENTS.md`).
- Preserve existing uncommitted changes and untracked tests. Do not reset or
  overwrite them. **Before Task 1**, commit the in-flight work (service-name
  uniqueness, ControlService empty-token rejection, export/import, installer
  changes) as its own commit on a working branch. It touches the same files as
  Tasks 1–5 (`fsm.go`, `tlsutil/config.go`, `cmd/orchestrator/main.go`,
  `agent.go`, `nerdctl/client.go`), so per-task diffs are only attributable once
  it is separated.
- Tasks 5, 7 and 8 are protocol designs, not single changes. Per the repo's
  convention, write or extend a design document first (`docs/crond-design.md`
  for Task 7, a new design doc plus a `docs/roadmap.md` entry for Tasks 5 and 8)
  and implement from that design, not directly from this handoff.
- Container operations must continue through rootless `nerdctl`. Do not add
  direct containerd/OCI calls, privileged daemons, host networking rules, or
  privileged host operations. Preserve the existing managed mesh design.
- Desired-state mutations must go through Raft. Do not introduce a second
  database or coordination service for these fixes.
- Preserve existing persisted command numbers and protobuf field numbers.
  Append new Raft command types; regenerate protobuf bindings from their source
  when needed rather than editing generated Go files by hand.
- Add regression tests that exercise observable failures and recovery. Prefer
  in-memory Raft, fake `nerdctl` executables, and local test servers where suitable.
  Keep an explicit list of behavior that still needs a live rootless cluster.
- Finish each change with its relevant checks, documentation updates, and a
  short explanation of remaining limitations. Do not claim exactly-once external
  job effects merely because a claim was committed through Raft.

## Evidence and baseline

The existing checks passed during review:

```sh
go test ./...
go test -race ./...
go vet ./...
cd web && ./node_modules/.bin/tsc -b --noEmit
```

Passing tests do not cover the failures below. Temporary Go overlay tests,
outside the repository, reproduced these four issues:

1. The node authentication interceptor allowed unauthenticated `ForwardHTTP`
   and `ExecuteCronFiring` requests to reach a handler.
2. A previously returned `State()` changed after a subsequent FSM command;
   modifying that returned map also changed the FSM without a Raft command.
3. With a real in-memory Raft leader, a duplicate service name was rejected by
   the FSM while `Peer.ApplyService` returned `nil`.
4. Identical cron history and result commands produced different retained
   histories when the pruning boundary contained equal scheduled timestamps.

Other findings below were established by tracing the code, without a live
multi-node container deployment. Add regression coverage as part of the fixes.

## Recommended implementation order

1. Tasks 1–4: close the authentication bypass and repair Raft semantics.
2. Tasks 5–7: repair workload, replica, and cron recovery.
3. Task 8: complete transport security with a documented migration path. Treat
   this as a deployment blocker on untrusted networks, not optional polish.
4. Tasks 9–10: bound resource use and isolate release artifacts.
5. Task 11: establish continuous checks and consolidate shared application logic.

### 1. Critical: authenticate every protected node RPC

Start in:

- [`internal/tlsutil/config.go`](../internal/tlsutil/config.go):
  `ServerTLSConfig`, `NodeAuthInterceptor`.
- [`cmd/orchestrator/main.go`](../cmd/orchestrator/main.go): `grpc.NewServer`,
  `nodeServer.ForwardHTTP`, `nodeServer.ForwardTCP`.
- [`proto/node.proto`](../proto/node.proto): the complete node RPC surface.

Client certificates are optional at the TLS layer to support joining nodes.
The unary interceptor only protects three named methods, leaving
`ExecuteCronFiring` and `ForwardHTTP` unprotected. There is no authentication
stream interceptor for `ForwardTCP`. A caller without cluster credentials can
therefore request execution of container images or tunnel to localhost ports.

Implement a shared node identity check used by unary and stream interceptors.
Protect NodeService methods by default, with an explicit exception for the
existing join/heartbeat flow. Retain join-token validation on that exception.
Keep ControlService bearer authentication working for clients without node
certificates. Do not simply require client certificates globally and break join
or CLI access.

The heartbeat exception is itself an admission path and must be closed too:

- `resolveJoinToken` returns `""` on non-bootstrap nodes without a configured
  token, and `Heartbeat` then admits any caller (warn-only). If such a node
  becomes leader, anyone can register a node, pin a certificate of their choice,
  join as a Raft voter, and then pass every protected RPC. A node that can admit
  members must not do so without a join token.
- `req.TlsCert` is self-asserted. Bind it to the certificate actually presented
  on the TLS connection, so a token holder cannot pin a certificate it does not
  hold.
- Heartbeats from an already-registered node ID must come from that node's
  pinned certificate; a token holder must not be able to impersonate an
  existing node.

The server construction lives in `package main`. Extract the gRPC server
wiring (TLS config + interceptor chain) into a constructor that tests can use;
build on the existing untracked `cmd/orchestrator/main_test.go`.

Acceptance criteria:

- Missing and unregistered identities cannot reach any protected handler.
- Registered node certificates can use legitimate unary and stream methods.
- Join with a valid token still works before the node is registered; an invalid
  token fails, and a leader with no join token configured admits nobody.
- A join whose claimed certificate differs from the presented one is rejected;
  a heartbeat for an existing node ID with a different certificate is rejected.
- ControlService still rejects missing/incorrect bearer tokens and accepts the
  configured token.
- Tests cover the complete generated NodeService method surface so adding a new
  method cannot silently bypass authentication. Include actual server wiring,
  not only direct interceptor unit tests.

### 2. High: propagate FSM rejection errors through Peer.apply

Start in [`internal/raft/peer.go`](../internal/raft/peer.go), `Peer.apply`.

HashiCorp Raft returns FSM application results through `ApplyFuture.Response()`.
`ApplyFuture.Error()` reports Raft-level failures and does not propagate an
`error` returned by this repository's FSM. The wrapper currently checks only
`Error()`, so uniqueness violations, exhausted allocation pools, and rejected
cron claims can appear successful to callers.

Wait for the future's `Error()`, then inspect `Response()` and propagate FSM
errors. Audit callers that depend on rejection, particularly cron execution,
and map validation failures to appropriate API responses where practical.

Acceptance criteria:

- A real Raft-backed Peer returns an error for a duplicate service name and a
  conflicting cron claim; state remains unchanged by the rejected command.
- A rejected claim never launches an execution goroutine or execution RPC.
- Successful commands and leadership/transport failures retain their semantics.
- Tests exercise the Peer wrapper, not only direct `fsm.Apply` calls.
- Callers that deliberately treat a failure as non-fatal (for example
  `Heartbeat`'s `RegisterNode`/`AddVoter`, which only log) keep that behavior
  now that FSM rejections reach them.

Note: the in-flight `svcNameTaken` uniqueness check in `fsm.go` has no effect
through the API until this task lands.

### 3. High: stop exposing mutable FSM state

Start in [`internal/raft/fsm.go`](../internal/raft/fsm.go), `fsm.State`, and audit
callers of `Peer.State()`.

Returning the `ClusterState` struct copies map headers, pointers, and slice
headers, not the underlying data. The read lock is released before API handlers,
reconcilers, and config writers use those references. Concurrent FSM writes can
race with readers or cause concurrent-map panics. Callers can also mutate
replicated state without going through Raft.

Provide an isolated snapshot or explicit locked query methods. If retaining the
snapshot API, copy maps and their nested mutable values, including workload
specifications, slices, labels, references, certificates, and configuration
pointers. Choose a clear ownership model and document it. Avoid solving only the
top-level map aliasing while leaving nested pointers shared.

Preferred approach: copy-on-write. `State()` is called on hot paths (twice per
`Heartbeat`, every reconcile tick), so a full deep copy per call is costly.
Instead, treat the published `ClusterState` as immutable: each FSM command
clones only the map(s) and value(s) it changes and swaps them in under the
write lock, and readers receive references they must not mutate. Enforce the
"must not mutate" side with a race-detector test and by auditing writers, and
keep a deep `Clone()` for the few callers that need a mutable copy.

Acceptance criteria:

- A snapshot stays unchanged after subsequent applications.
- Mutating a snapshot's top-level maps or nested fields cannot alter the FSM.
- Concurrent applications and representative readers pass the race detector.
- Snapshot and restore behavior, including older persisted state, still works.

### 4. High: make cron history pruning deterministic

Start in [`internal/raft/fsm.go`](../internal/raft/fsm.go),
`cmdApplyCronFiringResult`.

Terminal firings are gathered from a Go map and sorted only by `ScheduledAt`.
Retry attempts share that timestamp. When equal entries straddle the retention
boundary, different peers can delete different entries for the same command.

Use a total deterministic ordering, for example scheduled time, attempt, then
unique firing ID. Do not use local time or original map iteration order as a
tie-breaker. Audit other FSM decisions for the same requirement.

Acceptance criteria:

- Identical commands applied to independently constructed FSMs produce identical
  retained IDs and snapshots.
- Cover two attempts for the same scheduled time at the history cutoff, with
  later firings filling the remaining history slots.
- Preserve the existing retention bound and normal unique-timestamp behavior.

### 5. High: make workload recovery resumable and placement idempotent

Start in:

- [`internal/control/reconciler.go`](../internal/control/reconciler.go):
  `reconcile`, `tryPlace`, `checkRunning`.
- [`internal/control/server.go`](../internal/control/server.go):
  `scheduleAndPlace`, `RemoveWorkload`.
- [`internal/agent/agent.go`](../internal/agent/agent.go): construction, polling,
  placement, and removal.
- [`internal/nerdctl/client.go`](../internal/nerdctl/client.go): runtime identity,
  `RunContainer`, `ComposeUp`, `ComposeDown`.

The reconciler ignores `Scheduled` workloads. A leader crash after recording an
assignment but before completing placement can leave the workload stranded.
Stack polling relies on `Agent.workloads`, which starts empty after a process
restart even though Compose workloads survive in the runtime. An absent stack
report can then trigger an unnecessary placement, potentially on another node.

Recover managed workload identities from durable assignments and runtime labels.
Reconcile incomplete placements by inspecting the assigned node before retrying.
Repeated placement of an already-correct workload should not stop and recreate
it. Reconcile observed runtime status as well as existence: `ps -a` also returns
exited containers.

Preserve recoverability on removal failures. In particular, review `ComposeDown`:
it currently deletes the project directory even when `down` fails, so retries may
lose the Compose file needed to finish teardown. Preserve required teardown
metadata while managing secret cleanup deliberately.

Acceptance criteria:

- Agent restart discovers existing containers and stacks without replacing them.
- Leader failure before placement and after runtime creation both converge
  without duplicate workloads.
- A repeated placement request does not restart an unchanged running workload.
- Exited workloads follow an explicit restart policy rather than remaining
  indefinitely classified as running merely because their IDs exist.
- Failed teardown remains retryable and eventual successful removal cleans up
  runtime objects and staged files.
- Retried placement still resolves current secret/config references and does
  not persist resolved secret plaintext in Raft.

Do not blindly move an ambiguously running stateful workload to another node.
Define the recovery and fencing behavior before enabling that action.

This task also covers the known gap that the reconciler re-places removed
single containers but does not self-heal compose stacks. Track it as a separate
sub-item so it can land independently of the restart-recovery work.

### 6. High: continuously reconcile replica count and placement

Start in [`internal/control/reconciler.go`](../internal/control/reconciler.go),
`tryFanOut`, `replicaChild`, and `tryPlace`.

Fan-out assigns distinct nodes to children, but subsequent placement chooses a
node again without honoring the assignment or spreading constraint. The parent
is also marked running when insufficient nodes prevented creation of all desired
children. Missing children are not subsequently replenished.

Reconcile desired child IDs against existing children on every relevant cycle.
Preserve valid assignments and account for already placed siblings when choosing
new nodes. Give parents explicit aggregate semantics rather than treating them as
ordinary running containers. Audit inherited port allocations: children must not
unintentionally reuse parent allocations or collide when placed on one node.

Acceptance criteria:

- Multiple replicas occupy distinct healthy nodes when capacity permits.
- Insufficient capacity is reported accurately; new capacity allows convergence
  to the desired count without resubmitting the parent.
- Reconciliation is idempotent and does not overwrite healthy child state.
- Replica parents are excluded from runtime-existence checks for leaf workloads.
- Parent removal and existing export/import behavior remain correct.

### 7. High: recover cron executions across leadership changes

Start in [`internal/control/cron_scheduler.go`](../internal/control/cron_scheduler.go),
the cron commands in [`internal/raft/fsm.go`](../internal/raft/fsm.go), and
[`internal/agent/agent.go`](../internal/agent/agent.go), `ExecuteCronFiring`.

The new leader establishes a scheduling baseline but does not recover committed
`Claimed` or `Running` firings. Those firings indefinitely block future runs.
The retry sweep handles only `Lost` firings, and a result that fails to commit
after leadership loss has no recovery path.

Introduce recovery of existing execution identity and outcome from the assigned
agent, with bounded expiry for unresolved firings. Persist enough agent-side
execution/result information to survive the failure windows being supported.
Deduplicate execution by firing identity. Fence stale result transitions and
perform replicated state transitions through Raft.

Preserve delivery policies: ambiguous at-most-once execution must not be retried
as a new execution; at-least-once execution may retry according to the configured
bound and must document possible duplicate external effects. Audit
`latestFiring`: when attempts share a scheduled timestamp, retry selection must
choose the latest attempt deterministically so the cap cannot be bypassed.

Acceptance criteria:

- Cover leader loss after claim, during execution, and before result commit.
- A completed firing's result can be recovered without rerunning the job.
- Unresolvable old firings eventually leave live status and unblock future runs.
- At-most-once recovery does not create a second attempt for ambiguous work.
- At-least-once retries obey the cap, including equal scheduled timestamps.
- Definite application failures remain distinct from lost execution outcomes.

### 8. High: authenticate replication and operator connections

Start in:

- [`internal/raft/peer.go`](../internal/raft/peer.go): `NewTCPTransport`.
- [`cmd/ctl/main.go`](../cmd/ctl/main.go): `dial`.
- [`internal/tlsutil`](../internal/tlsutil): identity and pinning.
- [`cmd/orchestrator/main.go`](../cmd/orchestrator/main.go): bootstrap and join.
- [`scripts/install.sh`](../scripts/install.sh) and deployment documentation.

Raft currently runs over unauthenticated plain TCP and replicates sensitive
cluster state. The CLI separately sets `InsecureSkipVerify: true` and transmits
the admin bearer token without authenticating the server, including when using
`--server` remotely.

Add an authenticated TLS Raft transport using the existing identities or an
explicit cluster trust mechanism. Make CLI server verification the default,
with a usable CA or certificate-pin configuration. Initial trust enrollment must
have a documented authenticity mechanism; silently trusting a remote certificate
on every invocation does not fix the problem.

Work through admission order carefully: a joining peer must establish trust
before Raft replication needs it. Document certificate rotation, existing-cluster
migration, and whether a coordinated restart is necessary. Do not claim rolling
compatibility between plain TCP and TLS transports without testing it.

Acceptance criteria:

- Legitimate peers bootstrap, join, replicate, restart, and elect a new leader.
- Unknown identities cannot participate in Raft transport.
- CLI calls reject an unexpected server certificate before sending credentials.
- A configured trusted CLI connection succeeds; hostname/pin semantics are clear.
- Installer flags and deployment instructions match the implemented trust flow.

### 9. Medium: bound cron output during collection

Start in [`internal/nerdctl/client.go`](../internal/nerdctl/client.go), `RunCronJob`.

The command currently writes all stdout/stderr into a `bytes.Buffer` and
truncates the resulting string only after completion. A noisy job can exhaust
orchestrator memory despite the small returned output tail.

Replace full buffering with a bounded tail collector. Continue draining output
so exceeding the retention bound does not block the process. Handle concurrent
writes safely and preserve useful combined stdout/stderr behavior.

Acceptance criteria:

- Output much larger than the limit retains the expected final bytes with
  bounded storage throughout execution.
- Concurrent stdout/stderr writes pass the race detector.
- Exit codes, timeout reporting, and command startup errors remain correct.
- Verify runtime cleanup on timeout using a live rootless test: terminating the
  `nerdctl` client alone must not be assumed to stop its container.

### 10. Medium: isolate embedded images by target architecture

Start in [`Makefile`](../Makefile), image embedding files under
[`internal/localregistry`](../internal/localregistry), and
[`cmd/build-image/main.go`](../cmd/build-image/main.go).

The ARM64 release recipe overwrites the same image tar paths used by AMD64.
Parallel releases or subsequent local builds can embed images for the wrong
architecture while the outer orchestrator binary has the requested architecture.

Give each platform separate image artifacts and staging paths. Ensure target
dependencies and embedding select the correct platform explicitly. Avoid a
solution that only serializes writes but leaves shared files containing whichever
architecture happened to build last.

Constraints from the current layout: the tars under
`internal/localregistry/images/` are committed and embedded with
`//go:embed images/<name>.tar`. Per-architecture files therefore need
per-architecture embed files selected by build tags (for example
`embed_ingressd_amd64.go` / `embed_ingressd_arm64.go`), and doubling the
committed blobs. Keep the existing policy: embedded tars are rebuilt and
committed only at release-tag time, never by a development `make build`.

Acceptance criteria:

- Inspect image manifests/configuration in both release bundles to verify their
  platform matches the outer executable.
- Building ARM64 followed by AMD64, and the reverse order, produces correct
  bundles without a manual clean.
- Parallel release builds cannot overwrite each other's inputs.
- Document which checks require Docker/build tooling or target hardware.

### 11. Follow-up: continuous checks and shared application logic

Add CI using the Go toolchain declared in `go.mod` and the frontend lockfile.
Run Go tests, race detection, vet, and the frontend production build. Add targeted
recovery tests from the preceding tasks; prioritize the currently untested agent
and control packages. Exercise release architecture validation where the runner
supports it, and make unsupported live-cluster checks explicit.

After behavioral fixes, consolidate duplicated validation and mutations from
[`internal/webui/server.go`](../internal/webui/server.go) into shared control or
application methods used by both REST and gRPC. Keep HTTP handlers responsible
for decoding, authentication context, response formatting, and status mapping.
Then split handlers by resource. Do not combine this refactor with unrelated
behavioral changes or change the public API unnecessarily.

Refresh documentation to match the resulting behavior. In particular, reconcile
the README's Go version requirement with `go.mod`, update the roadmap entries
that still describe implemented cron/mesh functionality as pending, and document
the actual recovery and transport guarantees.

## Final verification and delivery

For each completed task, report the original failure, implementation, regression
coverage, and any migration or deployment implications. Run the baseline checks
again after the relevant changes. Run `npm ci` before the frontend build when
dependencies are not installed; do not update the lockfile merely to validate it.

Keep source changes attributable to the task and preserve unrelated working-tree
edits. Deliver a concise list of completed tasks and outstanding live-cluster or
release checks. Do not describe the repository as production-ready solely because
the existing unit suite passes.
