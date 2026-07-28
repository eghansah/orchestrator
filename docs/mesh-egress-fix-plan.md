# Fix: mesh-attached containers lose external connectivity

## Context

Since the WireGuard mesh landed, every managed container attaches to two networks: the node's default `bridge` and the per-node mesh network `mesh0` (a /24 carved from the cluster CIDR, default `100.64.0.0/10`). Containers on bridge+mesh0 cannot reach external IPs the host can reach; bridge-only containers can.

**Root cause (confirmed against nerdctl v2.3.1 source):** at HEAD, mesh0 is a normal nerdctl network, and nerdctl bakes `routes: [{dst: 0.0.0.0/0}]`, `isGateway`, and `ipMasq` into every non-internal network. A dual-network container therefore gets **two equal default routes**; CNI attaches networks concurrently (containerd go-cni `Setup`), so which default wins is a per-start race — commit bf1d9e3 (bridge-first `--network` ordering) couldn't fix it. When mesh0's default wins, egress dies: the mesh gateway leads only to the /10 via `wg0`, and masquerade toward the unnumbered `wg0` fails.

**The working tree already contains an uncommitted partial fix** (build on it, don't redo it): `EnsureMeshNetwork` creates mesh0 `--internal` (client.go:1195–1231), meshrouterd assigns the gateway IP onto the mesh bridge device itself (cmd/meshrouterd/main.go:76–82, 171–194), and a full diagnostics stack exists (`internal/nettroubleshoot/`, `cmd/nettest/`, `ctl network troubleshoot`). Four gaps remain; this plan closes them. User confirmed: auto-evict migration + include the cross-node mesh route injection.

Key reconciler finding (internal/control/reconciler.go): the leader re-places removed **single containers** (marked Failed → `tryPlace`), but **compose stacks do NOT self-heal** — `agent.poll` reports an `ActualStack` even with zero service containers. Migration must re-`compose up` stacks itself.

nerdctl facts that ground the design: `network inspect --mode native` includes a top-level `"File"` field with the conflist path (namespaced: `~/.config/cni/net.d/<ns>/nerdctl-<name>.conflist`); nerdctl re-reads conflists on every invocation and only rewrites them on `network create/rm`; internal networks get plugins `[bridge, firewall, tuning]`, no ipam routes; the bridge device name is deterministic (`br-<sha256(name)[:12]>`) but the device is only created when the first container attaches.

## Changes

### 1. GAP A — inject the mesh route into mesh0's conflist
`internal/nerdctl/client.go` + new `internal/nerdctl/mesh_conflist.go`

With `--internal`, containers get only the connected /24 — no route to the rest of the mesh CIDR, so cross-node traffic falls onto the bridge default route and dies (wrong source IP, unroutable replies). Fix:

- Extend `NativeNetworkInfo`/`parseNetworkNative` (client.go:1243–1304) to also parse the top-level `File` path and the bridge plugin's `ipam.routes` (`{Dst, GW}`).
- New pure functions in `mesh_conflist.go` (JSON-in/JSON-out for testability):
  - `injectMeshRoute(conflist []byte, meshCIDR, gw string) (patched []byte, changed bool, err error)` — unmarshal to `map[string]any` (preserves `nerdctlID`, `nerdctlLabels`, firewall/tuning plugins, mtu), ensure the bridge plugin's `ipam.routes` contains `{"dst": meshCIDR, "gw": <node mesh addr>}`. The connected /24 stays longest-prefix winner for local traffic.
  - `hasMeshRoute(routes, meshCIDR, gw) bool` — for staleness.
- `EnsureMeshNetwork` (client.go:1195): add a `meshCIDR` parameter. Staleness = subnet mismatch OR `!native.Internal` OR `!hasMeshRoute(...)` — one staleness definition, one migration path. After `network create`: re-inspect, read `native.File`, patch via `injectMeshRoute`, atomic write (temp file + `os.Rename`, 0644). Patch lands before `SetMeshNetwork`, so no container attaches to an unpatched conflist.
- Caller `meshNetworkLoop` (cmd/orchestrator/main.go:750–772): read `peer.State().MeshCIDR` (fallback `"100.64.0.0/10"`, same as reconcileMeshRouterLoop:1427–1429), pass it through, fold it into the loop change key (`lastSubnet` → `subnet+"\x00"+meshCIDR`).

### 2. GAP B — live-node migration (auto-evict)
`internal/nerdctl/client.go` (`EnsureMeshNetwork` path)

`nerdctl network rm` fails while containers are attached, so on an upgraded node the stale-network recreation loops forever with a warning and the fix never lands. When stale and the network exists, before `network rm`:

- New helper `evictMeshWorkloads(ctx)`: `ps -a` via existing `containerInfo` parsing (client.go:776–793); pure classifier `classifyMeshEvictions` splits mesh0-attached containers into singles (have the `orchestrator.workload-id` label), compose services (`com.docker.compose.project` label → remember project names), and unmanaged (warn with names, don't touch — includes meshrouterd/ingressd defensively, though they never attach to mesh0).
- Stop+rm singles (reuse `RemoveContainer`, client.go:729) — the leader Reconciler re-places them within ~30–60s (note: possibly on a different node). Stop+rm compose service containers.
- `network rm` → `create` → conflist patch. If rm still fails (unmanaged container attached), propagate nerdctl stderr verbatim; add a rate-limited (once/min) warning in `meshNetworkLoop` instead of the current every-2s spam.
- Re-up each remembered compose project locally: `compose -f <composeDir>/docker-compose.yml --project-name <stack> up -d` (+ `--env-file .env` when present), mirroring `ComposeUp` (client.go:929–933). Mandatory — the reconciler will not heal stacks.
- Guard: during a migration in a running process, clear the mesh attachment (`SetMeshNetwork("")`) for the migration window and restore afterward so concurrent placements can't attach to the half-rebuilt network.

### 3. GAP C — reconcileMeshRouterLoop ordering
`cmd/orchestrator/main.go:1414–1532`

The loop's change key (line 1431) omits the resolved bridge device; if the first reconcile runs before mesh0 exists, meshrouterd starts with `--mesh-bridge-dev ""` and is never retried. Fix: resolve `nc.NetworkNative(ctx, meshNetworkName)` in the loop body; on error, `continue` (mesh0 not created yet — works before any container attaches since it reads config, not the device). Include `native.BridgeDevice` in the key, pass it into `reconcileMeshRouter` (new param), delete the in-function resolution (1449–1454). Require `native.Internal` before starting meshrouterd so it never launches against a pre-fix network.

### 4. GAP D — meshrouterd resilience
`cmd/meshrouterd/main.go`

The bridge device doesn't exist until the first container attaches, so `assignGatewayAddress`'s fatal error causes a crash-loop on fresh nodes; a later mesh0 recreation also silently drops the address. Fix: in `run()` (76–82), drop the fatal return; attempt once, then run a `maintainGatewayAddress` goroutine on a ticker (reuse the peers poll cadence) that re-asserts the assignment each tick. `assignGatewayAddress` is already idempotent (EEXIST-tolerant, main.go:189); log only on failure→success transitions.

### 5. Tests
- `internal/nerdctl/mesh_test.go`: extend `parseNetworkNative` fixtures with `File` + ipam routes; new `TestInjectMeshRoute` (adds route, idempotent, preserves labels/mtu/plugins — capture a real fixture from a throwaway `--internal` network); `TestClassifyMeshEvictions`. `buildEnsureMeshNetworkArgs` test updated only if the signature ripples.
- `cmd/meshrouterd/main_test.go`: keep `gatewayAddr` test; nothing netlink-dependent.

## Verification

1. `go build ./...`, `go test ./...`, `go vet ./...`. (Per memory: don't rebuild embedded image tars during dev; the meshrouterd digest change lands at release time and forces container replacement on nodes.)
2. Local e2e via the new troubleshooter: `ctl network troubleshoot --target <ip:port>` — the bridge+mesh0 combo must show exactly **one** `0.0.0.0/0` (via the bridge gateway) **plus** `100.64.0.0/10 via 100.64.N.1` on the mesh interface, and the TCP dial must succeed.
3. Live-node rollout order (automatic): restart with new binary → stale mesh0 detected → evict → recreate internal + route patch → stacks re-upped → meshrouterd replaced (new digest) with correct bridge dev → gateway address maintained.
4. Manual cross-node check on the real cluster: container on node A dials a mesh IP on node B; re-confirm external egress. Risk to watch: the CNI firewall plugin remains in the internal conflist — if it blocks wg0→bridge forwarding, the conflist patcher is the natural place to adjust it.
