# Roadmap — features not yet implemented

A running list of planned features that are **designed or intended but not yet
built**. Implemented features live in the code and `production.md`; this file is
only for what's still ahead. Keep it current: when a feature ships, remove it
here (and document the shipped behavior in `production.md`).

Status legend: 🟢 designed (doc exists) · 🟡 sketched (notes only) · 🔴 idea (not yet thought through)

---

## 🟡 Workload mTLS: what is not built or verified

Shipped behaviour is in [workload-mtls.md](workload-mtls.md). Still open:

- Compose stacks behind proxies (today `unsupported`, and refused when opt-outs
  are prohibited).
- Verification on two physical hosts; upgrade, rotation, failure and ingress
  checks in the two-node script.
- Live verification of headless services and TLS health checks.
- Shorter outage for callers on other nodes when a proxy is added (6–12 s).
- Outside mTLS: the ingress publish loop, and containers stuck in `created`
  after containerd restarts (see workload-mtls.md).
- UDP workloads, cron jobs as callers, the built-in Go ingress.
- Certificate issuance from OpenBao PKI.
- Lower proxy memory (about 50 MiB idle) and new-connection CPU cost.

---

## 🟢 Per-service workload secrets

One OpenBao AppRole and path per service, fetched into `/run/secrets` by a
small init binary, so values no longer pass through the leader.

- **Design:** [`workload-secrets-design.md`](workload-secrets-design.md)
- **Status:** built for containers and compose stacks (`ctl`, web console,
  installer, export/import); released in v0.2.0. Remaining: env delivery and
  retiring `--secret ENV=name`. Later items are in the design doc.

## 🟢 PaaS-style app deployment

`ctl deploy` from a Compose file: build from GitHub, roll out, serve on a domain,
attach a database, roll back.

- **Design:** [`paas-design.md`](paas-design.md)
- **Status:** deploying an existing image works, see [`apps.md`](apps.md).
- **Needs:** rootless BuildKit, Postgres add-on, deploy tokens.

## 🟢 Multi-service apps

`ctl deploy` takes one service today. We want to support a whole Compose file,
running as one stack on one node, so a web app with a worker and a cache behaves
as it does locally. Placing services separately across nodes can follow.

- **Status:** wanted; not designed. Comes after the phases in
  [`paas-implementation-plan.md`](paas-implementation-plan.md). Until then,
  `ctl stack` runs multi-service files without releases.

## 🟡 App files: secrets, volumes and service names

An app file (`ctl deploy`) holds one service. Several things a real app needs are
not there yet. The workarounds use `ctl stack`, which has no releases or rollback.

- **Secrets.** App files mount secrets as files ([`apps.md`](apps.md)). Want:
  delivery as environment variables, generated values, and a console view. See
  [`app-secrets-design.md`](app-secrets-design.md). Rotating a secret that signs
  sessions (such as a JWT key) logs everyone out; see the rotation policies below.
- **Volumes and databases.** Apps cannot have volumes, so there is no Postgres as
  an app. Use an external database, or a `ctl stack` workload with a volume
  pinned to one node. The Postgres add-on under PaaS-style app deployment is the
  same gap.
- **A stable internal address.** An app cannot register itself as a named
  service. `ctl service create` by hand gives it a port from 40000–42767, which
  you learn afterwards. Want: a line in the app file that registers the service,
  with a name and port known in advance.

## 🟡 App releases: ordering

- **Pre-deploy step and ordering.** There is no migration job before a release
  and no ordering between apps, so sequence deploys yourself, or run migrations
  when the app starts.

## 🟢 Control-plane and worker roles in one binary

Run the same `orchestrator` binary as control plane, worker, or both. Keep Raft
voting membership on control-plane nodes; deliver authenticated, node-scoped
configuration and durable assignments to workers. Align node UI terminology
with Kubernetes where behavior matches (Control Plane, Worker, Ready, Cordon,
Uncordon and actual Drain).

- **Handoff:** [`control-plane-worker-handoff.md`](control-plane-worker-handoff.md)
- **Status:** stage 1 (internal refactor) started; no worker role yet. Progress:
  [`worker-roles-plan.md`](worker-roles-plan.md).
- **Needs:** agent/Raft decoupling, versioned worker protocol, scoped role
  authorization, safe membership migration and multi-node acceptance. Preserve
  combined-mode compatibility and existing mesh/Services behavior.

## 🟢 Linux workspaces and image capture

Create an editable Linux container, access it through a browser terminal or
optional SSH, install/test a legacy app through custom ports, then capture and
publish an image for fresh deployments.

- **Handoff:** [`linux-workspaces-handoff.md`](linux-workspaces-handoff.md)
- **Status:** proposed; runtime implementation and live compatibility pending.
- **Needs:** non-destructive mutable-container lifecycle, authenticated PTY
  sessions, ports that can change without losing edits, capture/publication
  recovery and a durable registry. Systemd-dependent app compatibility is not
  yet established.

## 🟢 Mesh network (userland cross-node private network)

Give every container its own cluster-routable private address over an
unprivileged WireGuard overlay, so containers can listen on a real network
instead of `localhost` and reach each other directly across nodes.

- **Design:** [`mesh-network.md`](mesh-network.md)
- **Reliability completion spec:** [`mesh-reliability-handoff.md`](mesh-reliability-handoff.md)
  (Compose and instance discovery, peer refresh, recovery, proxy compatibility,
  diagnostics: implemented and unit-tested, see "Mesh discovery names" and
  following sections in `production.md`). **Pending:** the live two-node
  acceptance in [`mesh-acceptance.md`](mesh-acceptance.md) and the
  `meshrouterd`/`nettest` image rebuild at the next release tag.
- **Unlocks:** multiple replicas of a workload spread across nodes; clustered /
  stateful apps that need to advertise their own address.
- **Default address range:** `100.64.0.0/10` (configurable; must not overlap the
  host LAN — this cluster's hosts use `10.*` and `192.168.*`).
- **Build order:**
  1. ✅ `Mesh*` fields on `types.Node` (pubkey, endpoint, subnet, addr) + proto/convert plumbing
     (Node + HeartbeatRequest carry `mesh_pub_key`/`mesh_endpoint`; subnet/addr leader-assigned).
  2. ✅ Leader-side `/24` allocator from the mesh CIDR (`allocMeshSubnet` in `internal/raft/fsm.go`,
     assigned on `cmdRegisterNode`, stable across re-registration).
  3. ◑ `meshd` reconcile loop (`internal/meshd`): persistent keypair + publish pubkey/endpoint via
     self-register/heartbeat; bring up a userland WireGuard device and sync peers from Raft state on a
     2 s loop (`--mesh` flag, off by default). **Done:** keypair, publish, peer sync, netstack-backed
     device (no privileges). **Deferred to step 4:** the real kernel-TUN inside the rootlesskit netns so
     *containers* (not just the orchestrator process) ride the mesh — `meshd.Device` is an interface, so
     this is a second `DeviceFactory` alongside `NewNetstackDevice`.
  4. ◑ Per-node `mesh0` nerdctl network on the node's `/24`; attach containers. **Done:** `meshNetworkLoop`
     waits for the leader-assigned subnet, then `nc.EnsureMeshNetwork` creates/recreates `mesh0`
     (subnet=node's /24, gateway=node's MeshAddr); single-container runs attach via `--network mesh0`
     (`buildRunArgs`); compose stacks attach via `injectMeshNetwork` (rewrites YAML: adds
     `mesh0: {external: true}` to top-level networks, appends `mesh0` to each service — preserving
     `default` when the service had no prior networks key); all paths tested.
     **Remaining (needs a live rootless host — untestable in CI):** the cross-node data path — put
     `wg0` + a `<meshCIDR>→wg0` route inside the RootlessKit netns and forward inbound WireGuard UDP
     into it, so a `mesh0` container on node A reaches node B's containers (the netstack device only
     gives the *orchestrator process* mesh reachability). Approach: a managed WireGuard router
     container (`meshrouterd`, `--network host` = RootlessKit netns) — design + tasks (4b) in
     [`mesh-wg-router.md`](mesh-wg-router.md).
     **Shipped since:** `meshrouterd` (embedded image) and the `--internal` mesh0 + conflist route
     injection fix; verified on a single host. **Still pending:** verification of cross-node container
     traffic on a real multi-node cluster.
  5. ✅ `Replicas` field on `Workload` + reconciler fan-out across distinct nodes (continuously
     reconciled; see "Replicas" in `production.md`).
  6. ◑ `*.mesh` DNS → standalone workload/replica-group/instance names and
     Compose service/ordinal names (`api.shop`, `api-1.shop`, `api.shop-0`),
     multi-A. Implemented; awaiting live two-node acceptance.
  7. Retire east-west `ForwardHTTP` tunneling + internal `SystemPort` remaps after
     direct mesh reachability is verified for each caller. The reliability
     completion spec preserves reachable published-port backends for host proxyd.
- **Open questions:** load-balancing style (multi-A DNS by default vs. optional
  `--vip`); NAT traversal / relay for nodes behind routers (deferred); MTU
  default (~1380); kernel-WireGuard fast path when the module is present.

## 🟡 OpenBao secret rotation policies

The Level 1 foundation (token auth, KV v2, orchestrator-mediated injection) has
shipped. What remains is the per-secret rotation policy system:

- **Rotation = per-secret policy (no global default; chosen at `ctl secret create`):**
  | Policy | Behavior | For |
  |---|---|---|
  | `manual` | store new version, report stale set; no auto restart | config / non-critical |
  | `restart` | rolling restart of dependents | secrets where old & new can briefly coexist, or values only read at boot |
  | `cutover` | stop dependents → run self-rotation hook → start them | mutual shared credentials (e.g. DB password) the system can rotate itself |
  | `external` | rotated out-of-band; watch the OpenBao path, restart/reload dependents on change | credentials the user genuinely cannot change |
  - **DB secrets default to `cutover`.** No DB root, but a login user can change its
    **own** password (`ALTER ROLE CURRENT_USER PASSWORD …` / `ALTER USER USER() …`), so
    the hook connects *as the app user* and self-rotates, then updates OpenBao, then
    restarts dependents. The user controls timing → tight window, not a surprise.
  - **Why not the elegant options:** `dynamic` (per-instance leases) and overlapping
    credentials both need `CREATE ROLE`/admin on the DB, which the user lacks — off the
    table. `cutover` is a single shared credential, so a brief window where un-restarted
    apps hold the old password is unavoidable (no zero-downtime overlap without CREATEROLE).
- **Caveats:** self-password-change breaks under external/IAM auth and some managed DBs;
  replicas exist, but there is no rolling-restart orchestration across them yet, so
  `restart`/`cutover` would be a brief blip per instance rather than a coordinated roll.
- **Needs:** design doc; rolling-restart support across replicas.

## 🟡 Local users (sign-in without a directory)

Console and `ctl login` users exist only as an LDAP/AD allowlist today: the
password is checked against the directory, and the one other login is the shared
`admin` password, which stops working once any user exists. A site with no
directory has no way to give people their own accounts.

- **Idea:** local users as a second, **opt-in** provider next to LDAP. Same
  accounts list and MFA; passwords set with `ctl user create` / `ctl user passwd`
  (with `--json`); the shared `admin` login stays as first-run and break-glass.
- **Open decision, where the hash lives:**
  - *In the cluster state* (argon2id, salted): simple, but the hash is on every
    node, in the Raft log and in snapshots and backups, and an old hash stays in
    the log until compaction. Needs a new Raft command (and a protocol bump), so every
    node is upgraded first; check how an older binary handles an unknown command
    before shipping.
  - *In OpenBao userpass*: no hash ever enters the cluster state, but nobody can
    sign in with a password while OpenBao is sealed (after every reboot), and it
    is a single instance that not every cluster has.
- **Also wanted either way:** send logins to the leader. The failed-attempt
  limiter and the sessions live in each node's memory, so guesses spread across N
  nodes get N times the allowance. This applies to LDAP logins today too.
- **Must not leak:** the hash stays out of the API, the export bundle and logs;
  an unknown user takes as long to refuse as a wrong password.
- **Status:** discussed, not designed. No design doc yet. Local accounts also
  lose the directory's central lockout and instant offboarding, so disabling a
  leaver becomes a manual step; the docs would have to say so.

## 🔴 Network isolation (per-workload network segmentation)

Let a user create named networks and assign a workload to one at creation
time, so unrelated workloads aren't reachable from each other by default.

- **Current state:** no isolation exists. Every container that joins `mesh0`
  shares one flat cluster-wide overlay; compose stacks only get whatever
  default network `nerdctl compose` creates per project (unmanaged).
- **Split into two different problems:**
  - Local isolation (a workload not on `mesh0`, or on a second nerdctl bridge
    network) is cheap: a `Network` field on `ContainerSpec`/`ComposeStackSpec`
    plus `nerdctl network create`.
  - Cross-node isolation is the hard part — rootless mode has no
    iptables/`CAP_NET_ADMIN`, so segmenting the WireGuard overlay itself means
    either per-network mesh subnets/keys or an allow-list layer in
    `meshrouterd`, not just a flag.
- **Needs:** decide scope (local-only first vs. full mesh segmentation);
  design doc once scoped.

**Wanted: DMZ / server farm / database segmentation.** The usual three tiers as
a real security boundary. Isolation above is only part of it; it also needs:

- choosing nodes for a workload by label (not designed);
- DMZ nodes that hold no cluster secrets and cannot command other nodes (the
  worker role below). Today every member gets the whole cluster state;
- the same for a database zone, including managed databases from the PaaS plan.

Node labels alone would look like segmentation without protecting anything.
Until then, keep the DMZ and the database outside the cluster. Revisit after the
PaaS phases.

## 🟢 Log forwarding (live)

Ship each workload's log lines, as produced, to a cluster-configured
destination — Grafana/Loki, syslog, or a generic webhook — instead of the
current per-node, on-demand `nerdctl logs` fetch.

- **Design:** [`log-forwarding-design.md`](log-forwarding-design.md)
- **Settled:** agent-local `nerdctl logs -f` tail per forwarding-enabled
  container, best-effort delivery (never blocks the container), three sink
  types (`syslog`, `webhook`, `loki` — `loki` direct-pushes to Grafana's
  usual log backend without needing Promtail/Alloy as a middle hop).
  Directly relevant to [crond](crond-design.md), whose firing history
  currently only stores a captured stderr/stdout *tail* per firing.
- **Scope note:** explicitly live-forwarding only. Long-term/archival storage
  (e.g. rotating per-workload-per-day files periodically copied somewhere
  like SharePoint) is a **separate** future problem with a different
  reliability bar — see the next entry.
- **Needs:** implementation, following the rollout order in the design doc.

## 🔴 Log archival (long-term retention)

Durable, queryable-later storage of logs beyond what a live log-forwarding
destination (e.g. Loki) retains — e.g. rotating flat files per workload/day,
uploaded to external document/object storage once closed out.

- **Why separate from live forwarding:** archival wants completeness (don't
  lose data); live forwarding is explicitly best-effort (never block the
  container). Conflating the two would drag live forwarding's reliability
  bar up for no benefit, or archival's down to something unsafe to rely on.
- **Notes from initial discussion:** open-source log stores (Loki,
  VictoriaLogs, OpenSearch) all use internal chunk/index formats, not
  human-readable per-source files — none of them are natively "copyable" to
  something like SharePoint. A real archival path likely means a distinct
  rotating-file sink plus a periodic upload job (a natural fit for
  [crond](crond-design.md)) rather than exporting from the
  live log store after the fact. SharePoint itself isn't a supported backend
  for any of those log stores (no S3/GCS/Blob-compatible API) — if the goal
  is "keep it in Microsoft's cloud," Azure Blob Storage is the actual fit,
  not SharePoint.
- **Needs:** scoping — what "long-term" means (retention window, compliance
  driver?), design doc once scoped.

## 🟡 Follow-ups to `ctl inspect`, `ctl logs`, `ctl doctor` and `ctl stack --update`

Shipped in v0.4.7 (see `production.md`); these are what was left out.

- **Web console views.** The three diagnostics and the stack update exist in
  `ctl`, `--json` and MCP only. The console has no workload "why is it not
  running" panel, log viewer, readiness page or stack update button.
- **Durable error history.** `ctl inspect` takes the last placement error and
  retry reason from the leader's memory, so a leader change empties them. Keeping
  them in the Raft log would cost a write per failed attempt; a bounded
  per-workload "last failure" record is the likely shape.
- **Cluster-wide `ctl doctor`.** Each run checks the node it is connected to
  (registry access, resolver order, listeners, the host HAProxy). Running it on
  every node and merging the results would need a node-to-node call, like the one
  `ctl logs` uses.
- **Stack update gaps.** A replicated stack rolls one replica per cycle with no
  immediate rollback. Anonymous volumes are kept on update but not reused by the
  new containers.
- **arm64 node releases.** `make release` needs QEMU or an arm64 builder for the
  arm64 embedded images; v0.4.x ships linux/amd64 nodes only.
- **Live verification.** `ctl logs` and `ctl stack --update` were tested with
  fakes only, not against a multi-node cluster with real nerdctl.

---

## How to use this file

- Add a feature here the moment it's planned, even as a 🔴 one-liner.
- Link to its design doc once one exists; promote 🔴 → 🟡 → 🟢 as it firms up.
- When it ships: delete the entry and record the real behavior in `production.md`.
