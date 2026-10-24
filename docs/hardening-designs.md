# Hardening designs: workload recovery, cron recovery, transport security

Designs for Tasks 5, 7 and 8 of
[`claude-implementation-handoff.md`](claude-implementation-handoff.md). Each one
changes a protocol or a recovery guarantee, so it is written down and reviewed
before it is implemented. Decisions that need the maintainer are marked
**Decision**, each with a recommendation.

Status: **implemented 2026-10-24** (§A, §B, §C; see each section). Decisions, all as recommended:

- §A restart policy: reconciler-enforced `RestartPolicy`, default `always`.
- §A fencing: operator-only by default; `--node-dead-after` opt-in (off);
  workloads with volumes need `relocatable: true`; replicas exempt.
- §B at-most-once + `unknown`: mark `Failed` ("not started"), no retry.
- §C: keep certificate pinning; deploy with a coordinated full-cluster restart.

Note: [`control-plane-worker-handoff.md`](control-plane-worker-handoff.md) later
replaces §A's "agent reads ownership from local Raft" with a durable assignment
cache on workers. §A uses local Raft for now (every node is still a Raft peer);
keep ownership lookup behind one function so that swap stays local.

---

## A. Workload recovery and idempotent placement (Task 5)

### Current failure modes

1. **Stranded `Scheduled` workloads.** `scheduleAndPlace`/`tryPlace` commit
   `Scheduled` + `NodeID`, then call `PlaceWorkload`. If the leader dies between
   the two, the record stays `Scheduled`, and the reconciler only acts on
   `Pending`, `Failed` and `Running`, so nothing ever moves it again.
2. **Agent amnesia.** `Agent.workloads` is an in-memory map, empty after a
   process restart. Containers are still found by the `orchestrator.workload-id`
   label, but stacks are polled only from that map, so a surviving stack is not
   reported. The reconciler then marks it `Failed` and re-places it, possibly
   on another node.
3. **Existence is treated as health.** `ListContainers` uses `ps -a`, so an exited
   container counts as present and its workload stays `Running` indefinitely.
4. **Placement is not idempotent.** A repeated `PlaceWorkload` for a running
   workload stops and recreates it.
5. **Teardown deletes the files a retry needs.** `ComposeDown` removes the
   project directory (holding the compose file) even when `compose down` fails,
   so a retry cannot finish the teardown.
6. **Stacks don't self-heal.** Service containers that vanish are not detected,
   because a stack with zero services is still reported as present.

### Design

**Durable identity.** The agent's set of workloads it owns becomes
`{wl ∈ Raft state : wl.NodeID == self}`, merged with runtime discovery: containers
carry `orchestrator.workload-id`, and compose services carry
`com.docker.compose.project` plus a new `orchestrator.workload-id` label that
`ComposeUp` injects into each service. The in-memory map stays only as a cache
for the resolved placement payload. A restarted agent therefore reports
everything it runs, without needing the leader.

**Observed status, not just existence.** `ActualContainer` gains `State`
(`running`/`exited`/`restarting`/...) and `ExitCode`. Stack reports include each
service's state; a stack with zero running services counts as not running.

**Spec hash.** At placement the agent labels runtime objects with
`orchestrator.spec-hash` (a hash of the spec, port allocations and the *names*
of referenced secrets/configs, never their values). `PlaceWorkload` becomes:

| Runtime state | Action |
|---|---|
| absent | create |
| present, same hash, running | no-op, `Accepted` |
| present, same hash, stopped | `nerdctl start` / `compose up -d` (no recreate) |
| present, different hash | recreate |

Resolved secret values change without the hash changing; picking up a rotated
secret is the rotation policy's job (roadmap), not placement's.

**Reconciling `Scheduled`.** A workload `Scheduled` for longer than one
reconcile interval is checked against its assigned node's report. If it is
running there, mark it `Running`. If it is absent and the node is healthy,
re-place it **on the same node** (idempotent by the table above). If the node
is not healthy, the fencing rule below applies. Placement re-resolves
secret/config references every time; the Raft record only ever holds the refs.

**Restart policy.** **Decision:** add `ContainerSpec.RestartPolicy`
(`always` | `on-failure` | `never`, default `always`), enforced by the
reconciler. *Recommendation:* reconciler-enforced, because it works the same for
containers and stacks and needs no nerdctl restart-monitor support in rootless
mode. An exited workload is restarted in place per the policy. `never`/success
moves it to `Stopped`, never left `Running`.

**Fencing (stateful workloads).** A workload whose node is unreachable is
*ambiguous*: it may still be running. **Decision:** what may move it?
*Recommendation:* nothing automatic by default. It moves only when the node is
drained or removed by an operator, or after the node has been missing for longer
than an operator-set `--node-dead-after` (off by default), and never for
workloads that declare volumes unless they opt in with `relocatable: true`.
Replicas are exempt (losing one replica is the case they exist for).

**Recoverable teardown.** `ComposeDown` keeps the project directory and staged
secret files until `compose down` succeeds; only then are both deleted. A
failed removal keeps the Raft record (as `RemoveWorkload` already does), and
the reconciler retries removals of workloads in a new `Removing` phase, so the
API call can return while cleanup continues. Secret files sit on tmpfs, so a
reboot clears them even if cleanup never runs.

**Stack self-heal.** This follows directly from observed status: a stack
reported with fewer running services than its compose file declares is
re-`compose up`'d in place. This can land on its own, before the rest.

### Test plan

Fake-nerdctl tests (in the style of `internal/nerdctl/cron_output_test.go`) for
spec-hash placement, restart policy and teardown retry. Control-package tests
with an in-memory Peer and fake nodes (`internal/control/replica_test.go`) for:
leader death after `Scheduled` and before runtime creation, leader death after
runtime creation, agent restart discovering containers and stacks, and repeated
placement leaving a running workload untouched. Live (scratch namespace): agent
restart with a running stack; teardown retry after an injected `compose down`
failure.

### Rollout order

(1) teardown recoverability ✅ (2026-10-24), (2) stack self-heal via observed status ✅ (2026-10-24),
(3) durable identity on the agent ✅ (2026-10-24), (4) spec-hash idempotent placement ✅ (2026-10-24),
(5) `Scheduled` reconciliation ✅ (2026-10-24), (6) restart policy ✅ (2026-10-24), (7) fencing knobs ✅ (2026-10-24). No operator command removes a node record today, so "removed by an operator" covers only records already absent; drain plus two minutes of silence is the operator path.

---

## B. Cron recovery across leadership changes (Task 7)

Extends [`crond-design.md`](crond-design.md).

### Current failure modes

1. A new leader starts from a forward-only baseline and never looks at
   committed `Claimed`/`Running` firings. `hasLiveFiring` then skips that job
   forever.
2. `ExecuteCronFiring` runs on the RPC's context. When the leader dies, the RPC
   is cancelled, the `nerdctl` client is killed, and the container **keeps
   running** (verified live: killing the client leaves a `--rm` container up)
   with nobody recording its outcome.
3. A result that fails to commit after leadership loss is dropped.
4. `cmdApplyCronFiringResult` overwrites any status, so a stale result can
   rewrite a terminal firing.
5. `latestFiring` picks by `ScheduledAt` only. Retries share it, so the retry
   cap check can read attempt 1 and allow attempts beyond the cap.

### Design

**Agent-owned execution with a journal.** `ExecuteCronFiring` starts the run in
an agent goroutine bound to the job timeout, *not* to the RPC context, and
waits for it. Before starting the container, the agent writes
`<data-dir>/cron/<firing-id>.json` (`started`, attempt, claim info) with
fsync. On completion it rewrites the file with the result. The journal is pruned
after the leader has committed the result, and otherwise after 7 days.

**Deduplication.** A second `ExecuteCronFiring` for a firing ID the journal
knows never starts a second run: it attaches to the in-progress run or returns
the stored result.

**Recovery RPC.** Add `GetCronFiring(firing_id) → unknown | running | finished(result)`.
On the first tick as leader, and every tick after, each `Claimed`/`Running`
firing is resolved against its assigned node:

| Node answer | Action |
|---|---|
| `finished` | commit the stored result (no rerun) |
| `running` | keep waiting; re-attach |
| `unknown` (journal is written before start, so it never started) | at-least-once: mark `Lost` (retry path); at-most-once: see Decision |
| unreachable past `timeout + slack + grace` | at-least-once: `Lost`; at-most-once: `Failed` with reason "outcome unknown" |

**Decision:** at-most-once plus `unknown`. The journal makes "never started"
reliable unless the agent's data dir was lost. *Recommendation:* treat it as
`Failed` ("not started") rather than retrying. That keeps at-most-once trivially
safe, and the next scheduled firing proceeds normally.

**Fencing.** The FSM enforces transitions: `Claimed → Running → terminal` and
`Claimed → terminal`. A terminal firing is final, and results for unknown or
terminal firings are rejected (deterministically, via `RejectedError`). Result
commands carry the firing's attempt, so a late result from attempt 1 cannot
complete attempt 2.

**Retry selection.** `latestFiring` orders by `(ScheduledAt, Attempt, ID)`, the
same total order as history pruning, so the cap holds when attempts share a
timestamp.

**Implemented 2026-10-24.** Beyond the above: a journal entry that says
"started" with no run attached (agent restarted mid-run) is reported as a
fourth state, `interrupted`, and handled like the unreachable case. A node
refuses to start a firing its local Raft state already shows as terminal,
which narrows the deposed-leader dispatch race. The FSM forces new claims to
`Claimed`, and terminal-status checks make the attempt-number fence
redundant, since each attempt has its own firing ID.

**Guarantees, stated precisely.** A committed claim plus the agent journal means
the orchestrator *starts* a given firing at most once per attempt. External
effects are exactly-once only for at-most-once jobs whose outcome was
recovered. At-least-once jobs can run their effects up to `1 + maxCronAutoRetries`
times, and the docs must say so.

### Test plan

Control tests with an in-memory Peer and a fake node implementing
`ExecuteCronFiring`/`GetCronFiring`, covering: leader loss after the claim,
during execution, and before the result commit (new scheduler instance against
the same Peer); a recovered result committed without rerunning; unreachable
nodes expiring per delivery tag; equal-timestamp retries obeying the cap; stale
results rejected by the FSM. Agent tests for journal dedupe. Live: SIGKILL the
leader mid-job and confirm a single run and a recovered result.

---

## C. Transport security for Raft and the CLI (Task 8)

### Current state

- Raft uses `raft.NewTCPTransport`: plain, unauthenticated TCP. Anyone who can
  reach the Raft port can read replicated state (OpenBao config, config values,
  node certs) or inject into consensus.
- `ctl` dials with `InsecureSkipVerify: true` and sends the admin bearer token to
  whoever answers.
- A joining node trusts the seed's certificate on first use (TOFU), so a MITM on
  the first heartbeat captures the join token.

### Design

**Identity stays pinning.** Node identities remain the existing self-signed
per-node certificates pinned in Raft state. **Decision:** pinning vs a cluster
CA. *Recommendation:* keep pinning. It is already the gRPC trust model, needs
no CA key custody, and the work below only extends it to Raft. A CA would be a
bigger migration for little gain at this cluster size.

**Raft over mTLS.** Implement `raft.StreamLayer` over TLS and build the
transport with `raft.NewNetworkTransport`. Both directions present the node
cert and require a peer cert. A peer is accepted if its cert is pinned in the
FSM state *or* in the node's local bootstrap trust set (below). `types.Node`
gains `RaftAddress`, so a dialer can pin the expected cert per address.

**Admission order.** Node B joins via leader A:

1. B heartbeats A over gRPC. B verifies A's cert using the join pin (next
   paragraph), not TOFU.
2. A commits `RegisterNode(B)`, so B's cert is now pinned in A's state.
3. A runs `AddVoter(B)`. A dials B's Raft port; A accepts B's server cert
   because it is pinned in A's state, and B accepts A because A's cert is in
   B's bootstrap trust set (persisted from the authenticated heartbeat).
4. B receives the log/snapshot and from then on trusts every pinned node.

A peer whose cert B has not applied yet is refused, and B just doesn't vote for
it; liveness is unaffected.

**Authenticated join.** Bootstrap prints a join string
`<token>@sha256:<pin of the bootstrap node's cert>`. `--join-token` accepts it
(a bare token keeps working, with a warning that the first contact is TOFU).
The joining node verifies the seed's certificate against the pin before sending
the token. Leader redirects carry the leader's cert inside the
already-authenticated response.

**CLI verification.** `ctl` verifies by default, with three sources in order:
`--server-pin sha256:...`, a pin stored by `ctl login --server HOST:PORT
--pin sha256:...` in `~/.config/orchestrator/ctl.json` (0600), or the local
node's cert read from `<data-dir>/tls.crt` when talking to localhost. Any other
cert is rejected **before** the token is sent. `--insecure-skip-verify` stays
available as an explicit, loudly warned opt-out. Pins are per server, with no
hostname verification, since node certs are self-signed and not issued for
hostnames.

**Migration.** Plain TCP and TLS Raft cannot talk to each other.
**Decision:** coordinated restart vs dual-protocol transition. *Recommendation:*
coordinated full-cluster restart (stop all nodes, upgrade, start). Raft data and
pins are preserved, downtime is one restart, and nothing claims a rolling
compatibility that hasn't been tested. Before starting, nodes registered
without `RaftAddress` fill it in from Raft configuration on the first leader
tick.

**Implemented 2026-10-24**, with these differences from the text above:
`types.Node` did not gain `RaftAddress`; both ends accept any pinned member
certificate (members already trust each other), so there is nothing to
backfill. A local `trusted-peers.json` (every member cert seen, plus the
leader cert learned at join) covers a restarted node that has not replayed
its log yet. Joining nodes record verified seed pins in `known-seeds.json`
(SSH `known_hosts` style), so bare-token restarts are verified too. Each node
writes `<data-dir>/join-string`. ctl auto-pins any address of the local
machine, not only localhost, and `ctl login` without `--pin` shows the
presented pin rather than saving it. The heartbeat response gained
`leader_tls_cert`, which also fixes a pre-existing bug: a follower redirect
pinned the follower's certificate for the leader, failing every later
heartbeat. Live-verified on two local nodes: wrong pin refused before the
token, join over mTLS Raft, leadership moving both ways, replication after a
restart, certless clients refused on the Raft port, ctl refusing a
mismatched server.

**Certificate rotation.** Out of scope for the first cut. Document instead that
a node with a new cert must be removed and rejoined under a new ID. A
`ctl node rotate-cert` flow (old cert signs over the new one, committed through
Raft) can follow.

### Test plan

In-process tests with three real Raft peers over the TLS stream layer on
loopback: bootstrap, join, replicate, restart a node, kill the leader and elect
a new one. An unknown cert is refused at the Raft layer. A `ctl` client against
a test server: wrong pin fails before any token is sent (the server records no
authorization header); right pin succeeds; localhost auto-pin works. Live: a
3-node cluster on the real hosts, upgraded with the documented coordinated
restart.
