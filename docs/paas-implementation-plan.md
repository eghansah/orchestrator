# PaaS deployment: implementation plan

Date: 2026-12-17. Status: phases 0 to 5 implemented; the rest is proposed.
Design: [`paas-design.md`](paas-design.md).

The design's build order is mostly sound, but several things in the current code
need fixing before releases can be safe. Findings come from reading the code on
`feature/workload-secrets`, not from a live cluster. Line numbers will drift.

## Fix these first

1. **(Fixed by phase 1.) A slow placement can overwrite a newer spec.** `tryPlace` and
   `scheduleAndPlace` hold a workload copy across the placement RPC, then write
   all of it back (`internal/control/reconciler.go`, `server.go`). The state
   machine only protects the `removing` phase. A deploy landing during an image
   pull could be silently reverted.
2. **(Fixed by phase 0.) Older nodes silently ignore new Raft commands.** The switch in
   `internal/raft/fsm.go` `Apply` has no default case, and old nodes drop unknown
   JSON fields. In a mixed cluster their state diverges, and losses surface if one
   becomes leader.
3. **(Fixed by phase 1.) Replicas with volumes move without `relocatable`.** `mayRelocate` returns
   true for any replica before it checks volumes (`reconciler.go:414-417`).
   `production.md` says otherwise.
4. **(Fixed by phase 1.) A drained node can lose a relocatable workload's data from view.** If its
   container exits while the node is draining, `tryPlace` can start it elsewhere
   on an empty volume.
5. **(Removal added by phase 0; undrain still missing.) Nodes cannot be removed or
   undrained.** There was no command for either, so
   "removed from the cluster" in the fencing rules cannot happen.

## What already exists

| Area | Existing | Missing |
|---|---|---|
| Workloads | Submit, remove, self-heal, restart policy (`control/server.go`, `reconciler.go`) | Update in place; only replicated redeploy does it (`webui/server.go:2734`) |
| Rolling updates | One replica at a time (`reconcileReplicas`, `Workload.Rollout`) | Timeout, rollback, releases |
| Health | "Running" and compose service state (`observedHealthy`) | Any application check |
| Images | Pull by reference; registry browsing (`internal/registry/client.go`) | Tag-to-digest lookup; no use of stored registry passwords for node pulls was found |
| Domains and ingress | Domains, rules, HAProxy with TLS (`ingresscfg`, `cmd/ingressd`) | Domain commands in `ctl`; ownership |
| Certificates | Manual and OpenBao PKI, renewal loop (`internal/domaincert`, `cmd/orchestrator/domain_certificates.go`) | ACME, challenge serving |
| Secrets | Per-service files, Deleted items (`control/workload_secrets.go`, `lifetime.go`) | Not merged or released; needs HTTPS OpenBao on a non-loopback address |
| Builds | None (`cmd/build-image` builds the embedded images) | BuildKit, build jobs, durable registry |
| Volumes | List and inspect; removal keeps them (`nerdctl/client.go`) | Ownership, copy, backup |
| Scheduled jobs | Cron with an agent journal (`internal/agent/cron.go`) | Jobs cannot mount volumes or pin a node, so they can't do backups as is |
| Ownership | Only templates and workloads matched by name | No owner field anywhere |

## Decisions to make before coding

These are recommendations, not settled.

| # | Decision | Recommendation |
|---|---|---|
| D1 | How a release updates a workload | Update the same workload record, keeping its ID, node and ports. Don't remove and resubmit as the design suggests: that can move nodes and leaves a gap with no desired state. |
| D2 | Concurrent writers | Add a workload `Revision`. Writes are compare-and-swap, and agents reject an older revision than they have applied. |
| D3 | Concurrent deploys | One in flight per app. Reject a second; offer `ctl deploy cancel`. |
| D4 | Health | The node agent sends GET to the loopback port. 2xx or 3xx, three times running, within 5 minutes. Without `health:`, require 30 s running. It gates rollout only and does not restart containers. |
| D5 | Automatic rollback | To the last `live` release only, once. **For apps with a database, default to manual**, because old code may meet a migrated schema. |
| D6 | What rollback restores | Image digest and manifest. Secret and config values are current ones, not historical. Say so in the output. |
| D7 | Ownership | An `Owner{app, role}` field on workloads, domains, ingress rules, services and secrets. Direct edit or removal is refused unless detached. |
| D8 | Name collisions | Fail the deploy. Never adopt an existing object or volume. |
| D9 | Registry | An external persistent registry, configured by the admin, with credentials delivered to nodes. |
| D10 | Builds | One designated node, one build at a time, rootless BuildKit, exact commit SHA. |
| D11 | Certificates | ACME HTTP-01 run by the leader; challenge tokens in Raft so every ingress can answer. |
| D12 | Postgres | One instance, major version fixed at creation, image pinned by digest, never relocatable. |
| D13 | Backup destination | External S3-compatible storage. A copy on another cluster node shares too many failures. |
| D14 | Volume move scope | Single-replica containers with named volumes. No bind mounts or compose stacks at first. |
| D15 | Raft upgrades | Nodes advertise a capability version; the leader refuses new commands until every node has it. From then on, an unknown command stops the node loudly. |

## Phases

### First milestone: deploy an existing image, with releases and rollback (phases 0–5)

This needs no builds, Postgres, ACME or workload secrets. A domain uses an
imported or OpenBao certificate.

#### 0. Upgrade safety

**Implemented 2026-12-17; unit-tested only, not checked on a cluster.** The
leader gates newer commands in `Peer.apply`, refuses older nodes joining, and
nodes can be removed (`ctl nodes rm`). A new command must be listed in
`internal/raft/protocol.go`. Still open: undrain, and join-token rotation.

- **Packages:** `raft`, `pkg/types`, `proto`, `cmd/orchestrator`.
- **State/API:** node protocol version in state reports, the join heartbeat and
  the node record; a narrow update for it; an unknown command stops the node.
- **CLI:** `ctl nodes` shows the version.
- **Tests:** mixed versions refused; snapshot round trip; unknown command.
- **Recovery:** a rolling upgrade is enough for this phase. Back up `raft/`
  first; downgrade is unsupported once new commands are written.
- **Accept:** a cluster with one old node refuses new features and existing
  behaviour is unchanged.

#### 1. Safe workload updates and relocation

**Implemented 2026-12-17.** Unit-tested; upgrade and restart checked on one
node, not on a multi-node cluster. `Workload.Revision` is the Raft log index of
the last checked write (`Peer.CreateWorkload`/`UpdateWorkload`, protocol 2).
Still open:

- An agent forgets removals when it restarts, so a very late placement for a
  removed workload is only refused while the agent has stayed up.

- **Packages:** `raft`, `control`, `agent`, `nerdctl`.
- **State/API:** `Workload.Revision`, compare-and-swap command, revision in
  placement requests; apply the volume check to replicas.
- **CLI:** none.
- **Tests:** spec changed during a slow placement; late RPC from a deposed
  leader; replica with a volume on a lost node; crash on a drained node.
- **Recovery:** a rejected write is re-read and reconciled.
- **Accept:** none of those scenarios reverts a spec or starts on an empty volume
  without `relocatable`.

#### 2. App and release records

**Implemented 2026-12-17**, unit-tested. Records, pruning, digest pinning,
`ctl app list|releases` and the MCP equivalents (protocol 3). Moved to later
phases, so that nothing can leave a release pending with no one to run it:

- The `Deploy` RPC, `GetRelease` and `ctl deploy cancel` go with the controller
  in phase 3. `control.Server.CreateRelease` is ready for it.
- Export and import of apps goes with ownership in phase 5.

- **Packages:** `raft`, `pkg/types`, `proto`, `control`, `registry`,
  `pkg/export`.
- **State/API:** `App`; `Release{number, digest, manifest, status, error,
  deadline}`; keep 20 per app plus the current live one; `Deploy` returns at
  once, then `GetRelease` and `ListApps`.
- **CLI:** `ctl app list`, `ctl app releases NAME`.
- **Tests:** numbering, pruning, snapshot, one deploy in flight, tag resolved to
  digest.
- **Recovery:** everything needed to resume is in the release record.
- **Accept:** records survive leader change and restart.

#### 3. Deploy controller and `ctl deploy` with `image:`

**Implemented 2026-12-17.** The app file is Compose, not `app.yaml` (see
[`apps.md`](apps.md)). Unit-tested, and deployed and updated on one node from
Docker Hub. The controller (`control.Deployer`) only writes workloads; the
reconciler places them. Not checked on a multi-node cluster. Left for later:

- Live means running, with no minimum time (phase 4).
- A failed release is not rolled back and keeps being retried (phase 4).
- Nothing stops direct edits of an app's workload (phase 5).
- A slow image pull delays other placements, as it did before.

- **Packages:** `control`, `cmd/ctl`.
- **State/API:** strict Compose parsing (unsupported settings, `build` and databases
  rejected for now); release states `deploying`, `live`, `failed`.
- **CLI:** `ctl deploy [-f compose.yaml]`, following progress. Ctrl-C detaches and
  does not cancel.
- **Tests:** first deploy, update, no capacity, leader change at each transition,
  failed placement.
- **Recovery:** the controller is idempotent and runs apart from the 30 s
  reconcile loop.
- **Accept:** two releases deploy in turn with the same workload ID.

#### 4. Health, timeout and rollback

**Implemented 2026-12-17.** Unit-tested; a failing health check, the automatic
rollback and a manual one were run on one node. Partial replica rollout is
covered by unit tests only. The release a container runs, and its health path,
travel as container labels (protocol 4). Differences from the plan above:

- Without a health check, "30 s running" is counted by the controller, so a new
  leader starts counting again.
- A release waits, and is not failed, while its only unfinished instances are on
  silent nodes.
- Rollback is automatic for every app. It should default to manual once apps can
  have a database (D5, phase 6 onwards).

- **Packages:** `agent`, `control`, `proto`, `cmd/ctl`.
- **State/API:** agent reports health with the release revision, so stale reports
  are ignored; deadline stored in the release.
- **CLI:** `ctl rollback NAME [--to N]`, creating a new release.
- **Tests:** unhealthy app, crash loop, partial replica rollout, silent node,
  rollback that also fails.
- **Recovery:** a failed rollback stops and reports; no looping. A silent node is
  "unknown", not proof of failure.
- **Accept:** a broken image with two replicas leaves one serving and returns to
  the previous release. With one replica, downtime is bounded by the deadline
  plus restart.

#### 5. Domain wiring and ownership

**Implemented 2026-12-17.** Ownership is not stored as a field: an app owns the
workload and ingress rule with the ID `app-<name>`, until it is detached or
removed. Domains are referenced, never created or owned. Unit-tested only for
removal across failing nodes; not checked on a multi-node cluster. Services and
secrets will need their own ownership when app files can declare them.

- **Packages:** `control`, `raft`, `webui`, `ingresscfg`.
- **State/API:** `Owner` fields; move ingress creation out of the web handler
  into shared control code.
- **CLI:** `ctl app rm NAME` (lists what will go first), `ctl app detach`.
- **Tests:** collisions, direct edits refused in gRPC, web and import, partial
  creation, partial removal.
- **Recovery:** each owned object has a deterministic ID, so retries create no
  duplicates. Removal is a resumable state.
- **Accept:** the app answers on its domain, and removing it leaves no orphans
  and touches nothing it didn't create.

### Secrets as env vars (phase S)

Independent of phases 0–5. It needs workload secrets merged and released, and
must land before app files accept `secrets`. See
[`workload-secrets-design.md`](workload-secrets-design.md#env-delivery-proposed).

- **Packages:** `pkg/types`, `proto`, `nerdctl`, `agent`, a new static helper
  under `cmd/`, `cmd/ctl`, `webui`, `pkg/export`.
- **State/API:** an `as: env` flag on a secret declaration, omitted from JSON
  when unset so existing spec hashes do not change. Placement is refused on a
  node whose agent cannot deliver it.
- **CLI:** a flag to mark a declared secret as an env var; `as: env` in
  app files.
- **Tests:** image with entrypoint only, command only and both; distroless image;
  compose service; non-root user; multi-line value; reboot; value absent from
  `inspect` and logs.
- **Recovery:** if the image's command cannot be determined or a file is missing,
  the container does not start and the error is reported.
- **Accept:** an app that only reads `DATABASE_URL` from the environment starts
  with it, and file delivery is unchanged.

### Later phases

#### 6. Let's Encrypt

**Built (HTTP-01, named hosts).** `internal/acmecert`, the leader loop in
`cmd/orchestrator/acme_certificates.go`, challenge serving in `ingresscfg` and
`ingressd`, `ctl domain` and the web console. Differences from the plan below:
the challenge lives on the `Domain` record (one order per domain at a time), a
stored order is not resumed (a new order starts), renewal is 30 days early
through `domaincert.RenewalDueFor`, the account key is per domain, and the
cluster protocol is 6. Still open: wildcard certificates (DNS-01), MCP tools for
domains, and the acceptance run against Let's Encrypt staging on a real host.
Operator documentation is in `production.md`.

- **Packages:** `domaincert`, `ingresscfg`, `cmd/ingressd`, `cmd/orchestrator`.
- **State/API:** ACME account, pending order and token; certificate source
  `acme`. `golang.org/x/crypto` is already a dependency.
- **CLI:** `ctl domain cert NAME --acme --email ...`, `ctl domain status`.
- **Tests:** against Pebble; challenge not redirected to HTTPS; leader change
  mid-order; rate-limit backoff.
- **Recovery:** resume the stored order; keep the old certificate on failure.
- **Accept:** staging issue and renewal on a real host. Renew 30 days early; the
  current 7-day window is too short here.

#### 7. Durable registry and build node

**Partly built (pull side).** Registry credentials are delivered to nodes: the
existing registry records (`types.Registry`, `ctl registry`) are matched to
images by host, and the leader sends the login with the placement, to that node
only. The password is kept in OpenBao when it is configured. Unlike Kubernetes
there is no per-workload `imagePullSecrets` reference; matching by image host
gives the same node-level scoping with no new field. The build node, the durable
registry and pushing are still open.

- **Packages:** `nerdctl`, `agent`, `systemservices`, `scripts`.
- **State/API:** build-node designation and readiness; registry credentials on
  pull and push.
- **CLI:** `ctl node set-builder`.
- **Tests:** feature detection, credentials never in arguments or logs, pull from
  a second node.
- **Recovery:** an unready builder rejects builds before a release is created.
- **Accept:** a private image pushed on one node runs on another.

#### 8. Build from GitHub

- **Packages:** `agent`, `control`, `proto`, `cmd/ctl`.
- **State/API:** release state `building`; idempotent `StartBuild` and
  `GetBuild` backed by an agent journal, like cron; token in OpenBao.
- **CLI:** clean tree and pushed commit required; streamed logs, stored outside
  Raft.
- **Tests:** leader change mid-build, agent restart, timeout, full disk, archive
  path traversal.
- **Recovery:** an interrupted build fails and can be retried; the live release
  is untouched.
- **Accept:** `ctl deploy` builds and runs a private repository's commit.

#### 9. Volume copy primitive (no cutover)

- **Packages:** `nerdctl`, `agent`, `proto`, a new embedded helper image.
- **State/API:** target-pulls-from-source stream over pinned mTLS, run by a
  helper container so subordinate UIDs can be read. Manifest of path, type, mode,
  numeric owner, size, SHA-256, links and xattrs.
- **CLI:** none.
- **Tests:** live rootless hosts with different subuid ranges, sparse files,
  truncation, disk full.
- **Recovery:** write only into a new volume tagged with the move ID; discard and
  restart on failure.
- **Accept:** manifests match, and a corrupted byte is detected.

#### 10. Planned move

- **Packages:** `raft`, `control`, `agent`, `cmd/ctl`.
- **State/API:** a volume claim `{node, epoch}` and a move record; see
  [Volume migration](#volume-migration).
- **CLI:** `ctl volume move WORKLOAD --to NODE`, `move status`, `move abort`,
  `volume purge`.
- **Tests:** kill the leader, source and target at every step.
- **Recovery:** the table below.
- **Accept:** a written dataset moves intact, and no test ever has two running
  writers.

#### 11. Postgres add-on

- **Packages:** `control`, `pkg/types`, `cmd/ctl`.
- **State/API:** database record with its own lifetime, a unique volume name and
  an owned Service.
- **CLI:** `databases:` under `x-orchestrator`, `ctl db list`; destroying data needs its
  own command.
- **Tests:** crash between credential writes and first start, app removal,
  redeploy, refused major-version change.
- **Recovery:** before the first start, regenerate both credentials. After it,
  never regenerate silently.
- **Accept:** the app connects through `DATABASE_URL_FILE`, and data survives
  redeploy and app removal. **Don't release this without phases 12 and 13.**

#### 12. Backups

- **Packages:** `agent`, `control`, `proto`.
- **State/API:** schedule, retention, bounded history; `pg_dump -Fc` run inside
  the database container, plus role definitions.
- **CLI:** `ctl db backup`, `ctl db backups`.
- **Tests:** upload failure, leader change, size and checksum verification.
- **Recovery:** never prune older backups until a newer one is verified.
- **Accept:** a missed or failed backup is visible without reading logs.

#### 13. Restore

- **Packages:** as for phase 12.
- **State/API:** restore into a **new** database and volume, then repoint the app.
- **CLI:** `ctl db restore BACKUP --into NEW`, then `ctl db attach`.
- **Tests:** restore on another node, corrupt backup, interrupted restore.
- **Recovery:** the original is untouched; discard the partial target.
- **Accept:** a drill restores after the database node is powered off.

Deploy tokens and webhooks come after these, as the design says.

## Volume migration

### Why `relocatable` is not enough

It only permits the scheduler to abandon a volume after failure or drain. It:

- copies and verifies nothing;
- does not confirm the old writer stopped;
- records neither where the data is nor which copy is current;
- lets the target create an empty volume;
- triggers no cleanup of the old container when its node returns (none was
  found).

### Planned move (both nodes healthy)

| Step | Action | If it fails or the leader changes |
|---|---|---|
| 1. Preflight | Check space, image, ports and that the target volume is absent | Abort; nothing changed |
| 2. Fence source | Commit a new epoch; source persists the fence, then stops the writer | Retry. If the stop can't be confirmed, do not copy |
| 3. Copy | Into a new target volume | Discard partial data and recopy |
| 4. Verify | Compare manifests | Stay on source; never cut over |
| 5. Cut over | One Raft command moves both claim and workload | Either committed or not; the new leader reads which |
| 6. Start target | Start with the new epoch and check health | Stay on target and report. No automatic return |
| 7. Retain | Keep the source volume, fenced | Deleted only by explicit purge |

Preventing two writers:

- The fence is a file on the source node that survives restarts.
- Every start path must check it: placement, reuse, and the console's Start and
  Restart.
- A claim on the volume stops any other workload mounting it.
- The new leader resumes from the move record and asks agents for status. It
  never assumes a step finished.

Abort before step 5 removes the partial copy, clears the fence and restarts the
source. After the target may have written, going back needs a new reverse move,
or an explicit command that states those writes will be lost.

### Recovery after node failure

This is not a move. The source cannot be fenced or copied.

- The default is to wait for the node.
- Otherwise restore a backup into a new volume, with an explicit
  `--accept-data-loss` that reports the backup's age.
- The operator must confirm the old node is powered off. Silence does not prove
  that, and `--node-dead-after` must never apply to databases.
- When the old node returns, its agent stops containers with an old epoch and
  keeps the volume.

## Dependencies and risks

### Dependencies

- 0 → 1 → 2 → 3 → 4 → 5.
- 6 follows 5.
- 7 → 8.
- 9 → 10, independent of builds.
- 11 needs 1, 5 and released workload secrets; it does not need 10.

### Risks

| Risk | Detail | Mitigation |
|---|---|---|
| Raft compatibility | Divergence on mixed versions; command numbers are append-only; `feature/workload-secrets` already adds some | Phase 0; release workload secrets first |
| Data loss | Empty-volume starts, name reuse, rollback after migrations, unverified backups | Phase 1, D5, D8, phase 13 drill |
| Secrets at rest | TLS keys and registry passwords are already plaintext in Raft; ACME keys join them | Protect and encrypt Raft backups |
| Build security | A Dockerfile is arbitrary code running as the orchestrator's user | Dedicated build node or separate user; trusted repositories only |
| Database exposure | A Service listens on every node's data IP, without TLS | Restrict the network, or accept it explicitly |
| Downtime | One replica: stop to healthy. Move: stop, copy, verify, start | Show it before confirming; report copy progress |
| Disk | Build cache, retained source volumes, images | Preflight checks and explicit cleanup |

## Open questions

1. Which registry, and which backup store? These block phases 7 and 12.
2. How much data loss and restore time are acceptable? This sets the backup
   schedule; daily backups can lose a day.
3. How will the app reach Postgres across nodes? A TCP Service is suggested,
   since cross-node mesh verification is still pending. Is LAN exposure
   acceptable?
4. Does public port 80 reach every ingress that DNS points at? HTTP-01 depends on
   it, through the root-managed host HAProxy.
5. Is undrain needed? Node removal was added with phase 0.
6. Should `health:` also restart an app that stops answering later? The plan
   assumes not.

## Assumptions

- One admin user.
- Images are built for the same architecture they run on.
- Existing non-app workloads keep their current behaviour, except for the replica
  volume fix.
- The proxy-hash and port-retry changes that were uncommitted on 2026-12-17 get
  committed first; redeploys benefit from both.
