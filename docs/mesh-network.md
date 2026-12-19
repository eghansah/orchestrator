# Mesh Network Design

> **Status (2026-10-23):** discovery names, peer identity refresh, network
> drift recovery and diagnostics are implemented — see "Mesh discovery names"
> onward in [production.md](production.md). The Service row below is the
> long-term design: today host `proxyd` keeps using published ports, because the
> mesh routes live inside the RootlessKit namespace. Cross-node verification is
> tracked in [mesh-acceptance.md](mesh-acceptance.md).

> A plain-language design for giving every container a real, private address that
> works across nodes — so you can run multiple replicas of a workload on
> different machines and have them talk to each other directly.

## The problem, in one picture

Today, a container can only be reached on the machine it runs on, through a
"front desk" proxy:

```
   Node A                          Node B
 ┌─────────────────┐            ┌─────────────────┐
 │  container web  │            │  container db   │
 │  (localhost)    │            │  (localhost)    │
 │       ▲         │            │       ▲         │
 │       │ proxyd  │  network   │       │ proxyd  │
 │  [front desk]───┼───────────►│  [front desk]   │
 └─────────────────┘            └─────────────────┘
```

A container has no address of its own. It listens on `localhost` (a phone that
only takes calls from inside the same house). Anything outside the machine has
to go through `proxyd` / the ingress proxy, which forwards the call inward.

That works for simple web traffic, but it has a hard limit: **a container can
never tell another container "call me back at this address,"** because it
doesn't *have* an address others can reach. Many real programs need that —
databases that form clusters, queues, anything where copies of the same program
find and talk to each other. Those break behind a front desk.

### What we want instead

Give every container its own private phone number that works from any machine in
the cluster:

```
   Node A                          Node B
 ┌──────────────────┐            ┌──────────────────┐
 │ web  100.64.1.2  │◄──────────►│ db   100.64.2.5  │
 └──────────────────┘  private   └──────────────────┘
                       network
```

Now `web` on Node A can dial `db` on Node B directly at `100.64.2.5`, as if they
were plugged into the same switch — even though they're on different machines.
This private, cluster-wide network is what we'll call the **mesh**.

> The `100.64.x` addresses in the examples on this page are only illustrations.
> A new cluster's range is `172.29.0.0/16` by default and you can choose another;
> see [Choosing the address range](#choosing-the-address-range).

## The constraint that shapes everything

This project runs **without root / without special privileges**. We can't touch
the machine's real network settings, install firewall rules, or use the usual
admin tools. (See the usermode rules in `CLAUDE.md`.)

So the mesh has to be built entirely in "userland" — using only things a normal,
unprivileged user is allowed to do.

The good news: each machine already runs our containers inside a private sandbox
(a "network namespace") that **we own**. Inside our own sandbox we're allowed to
create network gadgets and set up routing — the container system already does
this to give containers `localhost`. We're just going to add one more gadget to
that same sandbox.

## How it works: an encrypted tunnel between machines

We connect the machines with **WireGuard** — think of it as a secure, private
tunnel (a VPN) between every pair of nodes. We use a pure-software version
(`wireguard-go`) so it needs no special privileges.

Each node gets:

- A **block of addresses** to hand out to its containers. We split one big range,
  `100.64.0.0/10`, into one slice per node:
  - Node A → `100.64.1.x`
  - Node B → `100.64.2.x`
  - Node C → `100.64.3.x`
- A **tunnel** (`wg0`) to every other node.
- A simple rule: *"to reach `100.64.<other node>.x`, send it through the tunnel."*

When `web` (100.64.1.2 on Node A) sends data to `db` (100.64.2.5 on Node B):

1. Node A sees the destination is in Node B's slice → puts it in the tunnel.
2. WireGuard encrypts it and ships it to Node B over the regular network.
3. Node B decrypts it and hands it to `db`.

Neither container knows or cares that a tunnel exists. To them it just looks like
one flat private network.

```
 web 100.64.1.2 ──► "this is for 100.64.2.x" ──► wg0 tunnel ──► Node B ──► db 100.64.2.5
   (Node A)              routing rule          (encrypted)
```

## Choosing the address range

The mesh gives containers private addresses from one range, and the range must
not overlap any real network those containers reach: your LAN, a VPN, Tailscale,
Docker. The reason is how the mesh routes. Each node owns a `/24` of the range,
but the route inside a container covers the **whole** range, and `meshrouterd`
sends everything in it into the tunnel. A real host that happens to sit inside
the range is therefore unreachable from mesh containers: the traffic goes into
the tunnel and nowhere else. Keep the range as small as the cluster needs, since
a larger range captures more of the address space.

**Default: `172.29.0.0/16`** (256 nodes). It is ordinary private address space,
so software that only treats RFC 1918 ranges as private still does, and it is
high in `172.16.0.0/12`, which Docker reaches last (it carves from `172.17`
upward) and which AWS default VPCs use only at `172.31.0.0/16`. The previous
default, `100.64.0.0/10`, is the block Tailscale draws every node address from,
so it clashed for anyone running Tailscale. Do not use the whole `172.16.0.0/12`
as the range: it would route every real network in that block into the tunnel.

| Range | Fits when | Watch out for |
|---|---|---|
| `172.29.0.0/16` (default) | most hosts | Docker or a VPN that already uses it |
| another `/16` in `172.16.0.0/12`, e.g. `172.28.0.0/16` | the default is taken | Docker bridges from `172.17` up, AWS `172.31.0.0/16` |
| `198.19.0.0/16` | nothing else on the node uses it | not RFC 1918, so some tools treat it as public; proxy tools such as Clash use `198.18.0.0/16` |
| `10.x.0.0/16`, `192.168.x.0/22` | you know your network | very commonly used by LANs and VPNs |

Avoid `100.64.0.0/10` while Tailscale is in use, `169.254.0.0/16` (link-local),
`240.0.0.0/4` (reserved) and any range your VPN pushes routes for. The range
must be IPv4, between `/10` and `/24`.

Three rules are built in:

1. **One range for the whole cluster.** The leader carves a `/24` per node out
   of it, so every node must agree. It is stored in the cluster state, not a
   per-node flag. Choose it with `--mesh-cidr` on the first node (the installer
   asks; `install.sh --mesh --mesh-cidr RANGE`). Once any node has a mesh
   subnet that flag is ignored, so restarting a node never renumbers the
   cluster. Change a running cluster's range with `ctl mesh set-cidr` (see
   [Changing the range of a running cluster](#changing-the-range-of-a-running-cluster)).
   A cluster created before the range was settable is on `100.64.0.0/10`.
2. **Refuses to start on a clash.** Before the first mesh subnet is handed out,
   the leader compares the range against this host's interface addresses and
   routes. On an overlap the orchestrator exits with the networks it found and
   asks for another `--mesh-cidr`. `orchestrator --check-mesh-cidr RANGE` runs
   the same check on its own, and `install.sh` uses it to re-ask until the
   answer is clear. It checks the node it runs on; a different node's networks
   are only reported by that node's own warning.
3. **A warning on any mesh node that overlaps later.** A network added after the
   cluster was created (installing Tailscale, say) can still overlap the range.
   The system warnings list it on that node. They appear only on nodes where the
   mesh is on.

(The per-node slice size, `/24`, i.e. 254 containers per node, is fixed.)

## Changing the range of a running cluster

```bash
ctl mesh cidr                          # the range, and each node's subnet
ctl mesh set-cidr 172.28.0.0/16        # shows the plan; changes nothing
ctl mesh set-cidr 172.28.0.0/16 --yes --wait
ctl mesh status                        # this node's mesh network and peers
```

Without `--yes` the command lists every node's current and new subnet and
exits with status 2. All of them accept `--json`.

What a change does:

- **Every node gets a new `/24`** from the new range, in node-ID order, and
  new mesh addresses. The leader refuses the request if the range overlaps its
  own interfaces or routes, cannot hold every node (a `/24` holds one), or a
  node has not been upgraded to a build that knows the command.
- **Each node then rebuilds its own mesh network.** The WireGuard device is
  recreated on the new address, `meshrouterd` is recreated, and `mesh0` is
  removed and created again on the new subnet. Managed containers and stacks
  attached to it are removed and placed again by the reconciler, which brings
  them back with addresses in the new range; expect them to be down for about a
  minute. System services (`ingressd`, `meshrouterd`) are suspended and
  restarted. A container that was **not** started by the orchestrator and is
  attached to `mesh0` blocks the move on that node until you detach it.
- **A node whose own networks overlap the new range keeps its old mesh network**
  and reports why in `ctl mesh status` (`error`). The cluster-wide range has
  already changed, so free the overlap or move the cluster to another range.
- **`--wait`** returns once the node `ctl` is connected to has moved. Other
  nodes move on their own; check each with `ctl --server NODE mesh status`.
- **During the move**, a node that has moved and one that has not are on
  different subnets, so mesh traffic between them should not flow until both
  have caught up. Each node follows the cluster state on its own schedule. This
  has been exercised on one node only; run the first change on a cluster you
  can afford to disturb.

## How nodes find each other

A node doesn't have a list of peers baked in. We reuse what the cluster already
has: a shared, replicated record of every node (the Raft state — the same place
node certificates already live).

When a node starts, it publishes three small facts about itself into that shared
record:

| Fact | Example | Meaning |
|---|---|---|
| public key | `abc123…` | the tunnel's "lock" others use to send to it |
| endpoint | `10.0.0.7:51820` | where to reach it on the real network |
| address block | `100.64.1.0/24` | the slice of private addresses it owns |

Every node watches that record and keeps its tunnels in sync — if a node joins,
everyone opens a tunnel to it; if one leaves, they drop it. (The private half of
the key never leaves the machine.)

Who hands out the address blocks? The cluster leader, the same way it already
hands out ports today — it just picks the next free `100.64.x` slice when a node
joins. No two nodes ever get the same slice.

## What this gives you: replicas across machines

This is the real goal. Say you want **3 copies of `web`** for redundancy:

1. The scheduler spreads the 3 copies across whatever nodes have room (it already
   decides placement today).
2. Each copy automatically gets its own mesh address: `100.64.1.2`, `100.64.2.9`,
   `100.64.3.4`.
3. The name `web.mesh` is set up to point at **all three** addresses.
4. Anything that connects to `web.mesh` gets sent to one of the live copies.

If a node dies, its copies drop out of `web.mesh` and traffic flows to the
survivors. The copies can also see each other directly — which is what lets
clustered software (databases, queues) actually work.

## What changes for Services and Ingress (and what doesn't)

You already have two ways to expose a container:

- **Service** — a named TCP endpoint.
- **IngressRule** — HTTP/HTTPS routing from the outside world.

**The good news: these stay as concepts. You keep using them the same way.** What
changes is only the plumbing underneath — and it gets *simpler*, because we no
longer need the "front desk" tricks for traffic *inside* the cluster.

| Thing | Before | After |
|---|---|---|
| Where a container listens | `localhost` only | its own mesh address |
| Reaching a container across nodes | front-desk proxy + a juggled "system port" | dial its mesh address directly |
| **Service** | proxy forwards to the container | `name.mesh` points straight at the container(s) |
| **IngressRule** (web traffic) | forwards to localhost, or tunnels to other nodes | dials the container's mesh address directly |
| The juggled "system ports" for internal traffic | needed | no longer needed |

**Traffic from the outside world is untouched.** The ingress (the public front
door for websites) still works exactly as before — it still terminates HTTPS and
routes by hostname. The only difference is that once a request is inside, ingress
reaches the target container by its mesh address instead of through extra hops.

So: **Services and Ingress keep their meaning; the mesh just gives them a
shorter, more direct path** — and unlocks replicas and clustered apps as a bonus.

## External traffic (the outside world coming in)

There's one rule that explains all of this: **the mesh is private to the
cluster — the outside world is not on it.** A browser, a phone, another machine
on your office network, the public internet — none of them can put traffic
directly onto a `100.64.x` address. So traffic from outside can never land on the
mesh by itself. It always comes in through a **front door** — something that sits
on *both* networks at once: reachable from your real network, and able to reach
containers on the mesh.

You already have those front doors: the **ingress** (for websites / HTTP) and
**proxyd** (for plain TCP). The mesh doesn't replace them — it just makes their
job simpler.

```
  Outside world (browsers, office LAN, internet)  ── NOT on the mesh
        │   arrives on a real machine address (e.g. :443)
        ▼
  ┌──────────────── front-door node ───────────────┐
  │  ingress (websites)      or      proxyd (TCP)   │  ← on BOTH networks
  └────────────────────────┬────────────────────────┘
                           │  hands off to the container's mesh address
                           ▼
                 100.64.x container  (on any node)
```

**Websites (HTTP/HTTPS):** a request arrives at the ingress on a real machine,
the ingress checks the security certificate and the web address to decide which
container should answer (exactly as it does today), then passes the request to
that container's mesh address. The only thing that changed is the last step —
it now hands off to a direct mesh address instead of hopping through extra
machinery. A nice bonus falls out of this: because *every* node can now reach
*every* container over the mesh, you can run the front door on all nodes at once
for redundancy — if one front-door machine goes down, another takes over.

**Plain TCP (databases, custom protocols exposed to outsiders):** the request
arrives at proxyd on a real machine address, and proxyd passes it to the
container's mesh address (spreading load across copies if there are several).

A subtlety worth pinning down, since it touches what we said about Services:

| Who's talking | Where it enters | Needs a real public port? |
|---|---|---|
| Container → container (inside the cluster) | nowhere — goes direct on the mesh | No |
| Outsider → a website | the ingress (already owns `:443`) | No new one |
| Outsider → a plain-TCP service | proxyd's listener | **Yes** — outsiders aren't on the mesh, so they need a real address to dial |

In short: **inside the cluster, everything is direct on the mesh with no front
door. From outside, traffic still comes through the front door** — that part
doesn't change — **but the front door's hand-off to the container becomes a
simple, direct mesh address.**

## Rollout — nothing breaks on day one

We don't replace the old system in one go. The mesh is added *alongside* it:

1. **Build the tunnels.** Get two nodes able to reach each other on `100.64.x`.
2. **Put containers on the mesh.** They get a mesh address *in addition to* their
   current `localhost` setup — everything that works today keeps working.
3. **Point Ingress and Services at mesh addresses** instead of the front-desk
   proxy. Same behavior, fewer hops.
4. **Add replicas.** Let a workload ask for N copies; set up `name.mesh` to point
   at all of them.
5. **Clean up.** Once the direct path is trusted, retire the old proxy hops and
   port-juggling for internal traffic.

At every step the cluster keeps running. If the mesh has a problem, the old path
is still there.

## The pieces we'll build

| Piece | What it does |
|---|---|
| Address bookkeeping | leader hands each node a `100.64.x` slice; stored in shared state |
| Node facts | each node publishes its key + endpoint + slice (like it already publishes its certificate) |
| `meshd` (the mesh manager) | on each node: makes the tunnel, keeps peers in sync, hands containers their addresses |
| Container hookup | start containers attached to the mesh so they get a mesh address |
| `name.mesh` lookups | turn a workload name into the addresses of its live copies |

## Honest caveats

- **Speed.** The software tunnel isn't as fast as a hardware network. It's plenty
  for normal app-to-app traffic, but it's not built for moving huge files at full
  wire speed. (If a machine happens to support the faster built-in WireGuard, we
  can use that later with the same code.)
- **Message size.** Wrapping data for the tunnel adds a little overhead, so we
  tell containers to use slightly smaller chunks. Get this wrong and large
  transfers silently stall — it's the most common setup mistake, so we set it up
  front.
- **Machines behind home/office routers.** Nodes need to be reachable on the real
  network for the tunnel to connect. On a private LAN or VPN this just works. For
  nodes scattered across the public internet behind routers that hide them, we'd
  later add a small "relay" node to introduce them. Not needed for the first
  version.

## In one sentence

We give every container its own private address that works across all machines by
running an unprivileged encrypted tunnel between nodes — turning a pile of
separate machines into what looks like one flat private network, so replicas and
clustered apps just work.
