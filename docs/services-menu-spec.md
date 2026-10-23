# Services menu and headless-service targets

Status: implemented 2026-10-23 with automated tests (see "Implementation
status" at the end); live two-node acceptance pending.
Complements [mesh-reliability-handoff.md](mesh-reliability-handoff.md).

## Scope and navigation

Add a **Services** menu group containing:

| Page | Purpose |
|---|---|
| Headless Services | Persistent internal DNS aliases for selected mesh endpoints |
| NodePorts | Existing TCP Services, exposing a stable TCP port across nodes |
| Ingress | Existing Web Services, routing HTTP/HTTPS by domain and path |

Keep Domains and Networks under Networking, and System Services under
Administration. Do not add ClusterIP yet: allocating and routing virtual service
IPs requires a separate design and implementation.

Rename page titles and create/edit actions consistently. Preserve existing TCP
Service and Ingress IDs, ports, API contracts and saved configuration. Retain old
`#tcp-services` and `#web-services` links as aliases if routes are renamed.

## Creating a Headless Service

The form has these fields:

1. **Name:** a unique alias, for example `payments-internal`. Show its full DNS
   name, `payments-internal.mesh`, before saving.
2. **Workload:** select the logical standalone workload or Compose stack.
3. **Compose service:** required for a stack, for example `api`. Never combine
   unrelated services from the stack under one alias.
4. **Target:** choose **Replica group** or **Specific replica**.
5. **Replica:** shown for Specific replica; select the logical replica, such as
   `payments-2`. Show its index and current node/status to help identification.
   A singleton workload has one logical instance.
6. **Container port:** the port clients should use, such as `8080`. This is
   endpoint metadata; it does not create a listener or translate ports.

For replicated Compose stacks, a specific target selects the stack replica and
the service instance ordinal within it. For a non-replicated stack, only the
service ordinal is needed. Replica group selects all eligible instances of the
chosen service across the logical stack group. Selecting all instances within
just one stack replica is deferred.

Show a target preview with resolved endpoint IPs, current availability, and the
connection address. Save valid targets even when no container is currently
running. Offer **Edit target** so the alias can be deliberately repointed later.

| Selection | Example alias | Resolved endpoints |
|---|---|---|
| Replica group `payments` | `payments-internal.mesh` | Eligible IPs for payments-0, payments-1, payments-2 |
| Specific replica `payments-2` | `payments-pinned.mesh` | Current eligible IP of payments-2 only |
| Compose group `shop`, service `api` | `shop-api.mesh` | Eligible API instance IPs across that stack group |
| Stack replica `shop-0`, service `api`, ordinal 1 | `shop-api-pinned.mesh` | Current eligible IP of that one API instance |

## Target semantics and persistence

- Persist the service ID, alias, container port, and a typed target in Raft.
  The target stores a stable logical workload/group reference, selection mode,
  and, where applicable, replica index, Compose service name and instance ordinal.
  Define a persistent group ID if the existing state model lacks one; do not
  persist only a display name or runtime container ID as the target identity.
- Derive current addresses from inspected actual state and authoritative workload
  assignments. A specific replica follows recreation and movement between nodes.
  Never expand a specific target into its group through `GroupNameForWorkload`.
- If a pinned replica disappears or is scaled away, keep its alias configured
  and show Unavailable. Do not select a different replica or automatically bind
  to an unrelated workload recreated under the same display name.
- A group includes eligible current replicas as it scales. Initially eligibility
  means running, valid mesh IP, assigned reporting node healthy/draining, and a
  non-expired report; it does not imply an application readiness probe passed.
- Headless aliases use the container's mesh IP and container port. They allocate
  no SystemPort, NodePort, virtual IP or HTTP route. DNS cannot translate ports.
  Headless discovery applies to both TCP and UDP; do not imply a TCP proxy exists.
- Share typed target resolution with future Ingress/NodePort target selection.
  Preserve existing exposure behavior during this delivery; migrate legacy
  `ContainerFQDN` targets explicitly before using the new model there. Do not
  require a headless-service object to create an Ingress or NodePort.

## DNS, compatibility and presentation

- Return direct A records for the selected eligible mesh IPs, deduplicated and
  deterministic, with the mesh zone's existing TTL of 5 seconds. Group answers
  provide discovery; clients determine connection distribution and retries.
- Keep automatic workload, replica and Compose mesh names working. Reject alias
  collisions with those names and other aliases, including future conflicting
  workload submissions. Reuse mesh DNS name validation and ownership checks;
  treat names case-insensitively and never overwrite another record silently.
- A configured alias with no eligible target returns NOERROR with no A records.
  An unknown alias returns NXDOMAIN. Preserve known-name unsupported-type behavior.
  Changing/deleting an alias updates each node's DNS snapshot without listener
  restarts. Existing `.svc.local` names keep their current semantics.
- Require existing authenticated mutation permissions. Export/import the new
  desired state. Add protobuf fields/Raft commands compatibly and regenerate
  bindings when needed; preserve existing field and command numbers.
- List Name, DNS Name, Target, Selection, Container Port, Available Endpoints and
  Status. Sort by name using the existing table wrapper. Delete requires a
  confirmation naming the alias; deleting it leaves its workloads intact.
- An internal HTTPS client must still use a hostname covered by the backend's
  certificate. Creating a headless alias does not add TLS termination or issue
  certificates; those remain Ingress/application concerns.

## Acceptance

1. Navigation labels and actions match the spec; old links and existing NodePort
   and Ingress configurations continue to work without port reassignment.
2. Group DNS returns exactly the eligible group IPs; pinned DNS returns exactly
   the chosen replica's eligible IP. No group expansion occurs for pinned targets.
3. Recreate/reschedule a pinned replica: the alias follows its new IP. Remove or
   scale it away: the alias becomes unavailable and never redirects elsewhere.
4. Compose targeting isolates the selected service and, when pinned, the exact
   stack replica/service ordinal. Verify both standalone and Compose targets.
5. Alias collisions fail clearly in both service and workload submission paths.
   Editing, deleting, export/import and daemon restart preserve intended identity.
6. Test DNS over UDP and TCP, expiry and unavailable-target behavior. On two live
   nodes, connect through group and pinned aliases using the container port,
   without creating a NodePort or Ingress. Follow the
   [mesh acceptance runbook](mesh-acceptance.md).

Add focused state, target-resolution, DNS and API regression tests. Run relevant
Go tests and the frontend build. Record implementation and live-test status
separately; writing this specification does not complete those checks.

## Implementation status (2026-10-23)

| Part | Where | Tests |
|---|---|---|
| Typed target + Raft state (commands 28/29 appended) | `pkg/types` `HeadlessService`/`HeadlessTarget`, `internal/raft` | `raft/headless_test.go` |
| Shared target resolution, validation, alias/workload collisions | `internal/meshidx` `EligibleInstances`, `ResolveTarget`, `ValidateHeadless`, `NameConflict` | `meshidx/headless_test.go` |
| DNS records, empty-alias NOERROR, config rewrite on alias changes | `meshidx.Build`, `meshEntriesHash` | `TestConfiguredAliasWithoutEndpoints`, `TestMeshEntriesHashIncludesEmptyAliases` |
| Leader mutation path sharing the workload submission lock | `internal/control/headless.go` | `control/headless_test.go` |
| Web API, preview, targets, export/import | `internal/webui/headless.go`, `pkg/export` | `webui/headless_test.go` |
| Services menu, renames, old-route aliases, Headless Services page | `web/src/App.tsx`, `pages/HeadlessServices.tsx` | frontend build |

Notes:

- **Deviation (decided 2026-10-23):** targets bind to the top-level workload
  by kind and name (`HeadlessTarget.WorkloadKind`/`WorkloadName`), not by
  workload ID. Workloads are updated by remove-and-redeploy, which changes
  the ID, so ID binding broke every alias on each redeploy. Names are unique
  per kind on the leader, so at most one workload matches; duplicates that
  predate that check leave the alias unbound. The accepted trade-off: an
  unrelated workload deployed under a removed workload's name inherits its
  aliases. Replica group membership still uses the bound parent's
  `types.ReplicaChildID` children, so pinned targets never expand.
- Legacy ID-bound aliases still resolve, and the leader's reconciler
  (`control.MigrateHeadlessTargets`) rewrites them to name binding while
  their workload exists.
- Collision checks against automatic names run on the leader under the same
  lock as workload submission (see the mesh handoff for why not in the FSM);
  alias-to-alias uniqueness is also enforced by the FSM, which is safe for a
  new command. Aliases are single DNS labels, so they cannot collide with
  dotted Compose names.
- No gRPC/`ctl` surface was added; the console API is authenticated like the
  rest of `/api`. Ingress and NodePort targets still use `ContainerFQDN`.
- Pending: live connection through group and pinned aliases on two nodes, as
  part of [mesh-acceptance.md](mesh-acceptance.md).
