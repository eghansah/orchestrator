# Production Operations Guide

## Overview

The orchestrator is a usermode-only distributed container runtime. Every node runs the same binary. The cluster elects a Raft leader that owns the control plane; workloads run on any node including the leader. There are no privileged daemons, no iptables rules, and no root requirements at runtime.

**What it does:**
- Schedules containers and Compose stacks across a cluster via `nerdctl` (rootless)
- Maintains desired state in a replicated Raft log — cluster survives leader failover
- Routes inbound HTTP/HTTPS traffic via `ingressd` + HAProxy (L7, TLS termination, host/path routing)
- Provides named TCP service endpoints with DNS resolution (`api.svc.local`) via `proxyd`
- Cross-node container traffic tunnels through mTLS gRPC — nothing is exposed on the LAN except the gRPC port and the ingress ports

**Companion daemons** (run alongside each orchestrator node):

| Daemon | Config file written by orchestrator | Role |
|---|---|---|
| `proxyd` | `<data-dir>/proxy/config.json` | TCP proxy for named services + `svc.local` DNS |
| `ingressd` (container) | `<data-dir>/ingress/config.json` | Drives HAProxy for HTTP/HTTPS ingress; holds TLS certs |

The orchestrator rewrites both config files every 2 seconds when cluster state changes. Both daemons watch for file changes (via `inotify`) and apply updates with zero downtime — `proxyd` updates its TCP listeners in place; `ingressd` generates a new `haproxy.cfg` and does a graceful HAProxy reload (`-sf`).

**What it does not do:**
- No Kubernetes compatibility layer
- No image building
- No pod networking / CNI — containers communicate via the service discovery layer
- No persistent volume management

---

## Prerequisites

Every node needs:

| Requirement | Notes |
|---|---|
| Linux kernel ≥ 5.11 | cgroup v2 + user delegation required |
| `nerdctl` in rootless mode | Installed per-user, not system-wide |
| `containerd` rootless | Via `containerd-rootless-setuptool.sh` |
| `slirp4netns` or `pasta` | Network backend for rootless containers |
| `newuidmap` / `newgidmap` | Usually in `uidmap` package |
| Go 1.21+ | Build-time only |

**Install rootless nerdctl on each node:**
```bash
# Install containerd rootless (as the service user, not root)
curl -sSL https://raw.githubusercontent.com/containerd/nerdctl/main/extras/rootless/containerd-rootless-setuptool.sh | bash

# Verify
nerdctl run --rm hello-world
```

---

## Building

```bash
git clone https://github.com/eghansah/orchestrator
cd orchestrator

go build -o bin/orchestrator ./cmd/orchestrator
go build -o bin/ctl          ./cmd/ctl
go build -o bin/proxyd       ./cmd/proxyd
go build -o bin/ingressd     ./cmd/ingressd

# Build the ingressd container image (on each node)
nerdctl build -t ingressd:latest -f cmd/ingressd/Dockerfile .

# Copy binaries to each node
scp bin/orchestrator bin/proxyd bin/ingressd user@node2:~/bin/
scp bin/ctl                                  user@node2:~/bin/
```

---

## Single-node quickstart

```bash
./bin/orchestrator \
  --bootstrap \
  --data-dir /var/lib/orchestrator \
  --grpc-addr 0.0.0.0:7946 \
  --raft-addr 0.0.0.0:7947 \
  --ingress-addr 0.0.0.0:8080 \
  --registry-addr "" \
  --ingressd-http "" \
  --dns-addr :5353 \
  --web-addr 127.0.0.1:7948
```

The node bootstraps a single-node Raft cluster, generates a self-signed TLS identity, and creates a join token. The join string is written to `<data-dir>/join-string`, and the token alone to `<data-dir>/join-token`:

```
a3f9c2d1e4b8071f@sha256:cb1aa8f6…17c7
```

Pass the join string to `--join-token` on each new node. The `@sha256:` part is the pin of this node's certificate, which lets a joining node verify it before sending the token.

Verify the node is up:
```bash
./bin/ctl status
```

---

## Multi-node cluster

### Starting the first node (bootstrap)

```bash
./bin/orchestrator \
  --bootstrap \
  --node-id node1 \
  --grpc-addr 192.168.1.10:7946 \
  --raft-addr 192.168.1.10:7947 \
  --data-dir /var/lib/orchestrator \
  --ingress-addr 0.0.0.0:8080 \
  --dns-addr :5353
```

Note the join string from the output (or read it from `/var/lib/orchestrator/join-string`).

### Adding subsequent nodes

On each additional node, run without `--bootstrap`, pointing `--join` at the first node's gRPC address:

```bash
./bin/orchestrator \
  --node-id node2 \
  --grpc-addr 192.168.1.11:7946 \
  --raft-addr 192.168.1.11:7947 \
  --data-dir /var/lib/orchestrator \
  --join 192.168.1.10:7946 \
  --join-token a3f9c2d1e4b8071f@sha256:cb1aa8f6…17c7 \
  --admin-token <admin-token> \
  --ingress-addr 0.0.0.0:8080 \
  --registry-addr "" \
  --ingressd-http "" \
  --dns-addr :5353
```

The joining node checks the bootstrap node's certificate against the pin and only then heartbeats it with the token. The bootstrap node registers it in the cluster state and adds it as a Raft voter. Repeat for every additional node.

Verify all nodes appear:
```bash
./bin/ctl nodes
```

### Leader failover

Leadership is automatic. If the leader node goes down, the remaining nodes elect a new leader within seconds (Raft default timeout). There is no manual intervention required. Workloads already running on surviving nodes continue running; workloads that were on the failed node stay in `scheduled` phase until you drain/reschedule them or the node rejoins.

---

## Running as a systemd service

Create `/etc/systemd/user/orchestrator.service` on each node (runs as the service user, no root):

```ini
[Unit]
Description=Orchestrator node daemon
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/home/deploy/bin/orchestrator \
  --node-id %H \
  --grpc-addr %i:7946 \
  --raft-addr %i:7947 \
  --data-dir %h/.local/share/orchestrator \
  --join FIRST_NODE_IP:7946 \
  --join-token TOKEN \
  --admin-token ADMIN_TOKEN \
  --ingress-addr 0.0.0.0:8080 \
  --registry-addr "" \
  --ingressd-http "" \
  --dns-addr :5353
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
```

Replace `FIRST_NODE_IP` and `TOKEN`. For the bootstrap node, add `--bootstrap` on the first start only and then remove it (the Raft log persists across restarts).

```bash
systemctl --user daemon-reload
systemctl --user enable --now orchestrator

# Follow logs
journalctl --user -u orchestrator -f
```

---

## Flag reference

| Flag | Default | Description |
|---|---|---|
| `--node-id` | hostname | Unique identifier for this node |
| `--grpc-addr` | `127.0.0.1:7946` | gRPC listen address (set to `0.0.0.0:7946` to accept cluster traffic). Other nodes are told this address; for `0.0.0.0`, the `--data-addr` IP with the same port |
| `--raft-addr` | `127.0.0.1:7947` | Raft TCP listen address, advertised like `--grpc-addr`. The first node's is recorded when the cluster is created |
| `--data-dir` | `~/.local/share/orchestrator` | Persistent storage: Raft log, BoltDB, snapshots, TLS cert |
| `--bootstrap` | false | Bootstrap a brand-new cluster (use exactly once on the first node) |
| `--join` | — | gRPC address of an existing node to join through |
| `--join-token` | — | Cluster secret; loaded from `<data-dir>/join-token` if omitted |
| `--admin-token` | auto-generated | Bearer token for ControlService RPCs and web console; loaded from `<data-dir>/admin-token` if omitted |
| `--ingress-addr` | `:8080` | HTTP ingress proxy listen address; empty to disable |
| `--dns-addr` | disabled | DNS listen address for `svc.local` zone, e.g. `:5353` |
| `--web-addr` | `127.0.0.1:7948` | Web console listen addresses, comma-separated (see [Listening on several interfaces](#listening-on-several-interfaces)); use `0.0.0.0:7948` with `--web-tls` for remote access; empty to disable |
| `--mtls-cidr` | `10.231.0.0/16` | Node-local range for the private networks of [workload mTLS](workload-mtls.md); must not overlap a network containers reach |
| `--data-addr` | auto-detected (first IPv4) | This node's IP: the ingress/service backend address, and what other nodes connect to when the node listens on `0.0.0.0`. Set it on a machine with several networks |
| `--nerdctl` | `nerdctl` | Path to the nerdctl binary |
| `--namespace` | `orchestrator` | nerdctl namespace for managed containers |
| `--loki-url` | disabled | Forward this node's container logs to Loki, e.g. `http://loki:3100` |
| `--loki-username` / `--loki-password-file` | — | Basic auth for Loki; the file is re-read on each push |
| `--loki-tenant` | — | Loki tenant ID (`X-Scope-OrgID`) |
| `--node-dead-after` | `0` (off) | Let workloads move off a node that has sent no state report for this long, e.g. `10m`. See "Node failure and fencing" |

---

### Listening on several interfaces

`--web-addr`, `--ingressd-http` and `--ingressd-https` each take one address or a
comma-separated list, without spaces in a service unit:

```
--web-addr 127.0.0.1:7948,100.64.0.5:7948
--ingressd-http 127.0.0.1:8080,192.168.1.20:8080
--ingressd-https 127.0.0.1:8443,192.168.1.20:8443
```

An address the host does not have yet does not stop the others. The console
retries it; `ingressd` starts without it and is replaced, with a short break in
ingress, once it appears. The first OpenBao setup and `ctl doctor` use a
loopback address from the list if there is one.

Publishing apps on a Tailscale (`100.64.0.0/10`) address has crashed rootless
containerd in testing (RootlessKit 3.4.0, `thread exhaustion`). Until that is
resolved, serve apps on `127.0.0.1` or on every interface behind a firewall. The
web console is not affected.

## Ports

| Port | Protocol | Purpose |
|---|---|---|
| 7946 | TCP (gRPC/mTLS) | ctl-to-node and node-to-node RPC |
| 7947 | TCP | Raft consensus transport |
| 7948 | HTTP | Web console |
| 80 | TCP | Public HTTP — host HAProxy (root); forwards to ingressd |
| 443 | TCP | Public HTTPS — host HAProxy (root); TCP passthrough to ingressd |
| 8080 | TCP | ingressd container HTTP bind (loopback; host HAProxy forwards here) |
| 8443 | TCP | ingressd container HTTPS bind (loopback; host HAProxy forwards here) |
| 5353 | UDP+TCP | `proxyd` DNS server for `svc.local` (optional) |
| 30000–32767 | TCP/UDP | Auto-assigned container host ports (loopback only) |
| 40000–42767 | TCP | Auto-assigned service endpoint ports (`proxyd` binds these) |

All container ports and service ports bind on `127.0.0.1` only. External user traffic enters exclusively via the host HAProxy on ports 80/443.

---

## proxyd flag reference

`proxyd` is a standalone binary that runs on each node. It watches `<data-dir>/proxy/config.json` and reacts within milliseconds to config changes.

| Flag | Default | Description |
|---|---|---|
| `--config` | *(required)* | Path to `proxy/config.json` written by the orchestrator |
| `--node-id` | *(required)* | This node's ID — used to filter which service entries to bind locally |

proxyd manages:
- One TCP listener per service at `<data-ip>:<system-port>` → proxied to a local container port or a remote node's Service listener
- A UDP+TCP DNS server on `--dns-addr` answering `*.svc.local` A/SRV and `*.mesh` A queries. Record updates replace the lookup table without restarting listeners; failed listeners retry automatically.

**Listener reloads.** A service whose backend changes (for example after a redeploy) keeps its listening socket; the new backend serves the next connection. A listener is closed before its address can be reused. A port that cannot be bound, or whose listener dies, is retried every 2 seconds until it works, whether or not `config.json` changes. proxyd records each service port's state in `<data-dir>/proxy/listeners.json` (refreshed at least every 15 seconds). `ctl network troubleshoot` and the web console's troubleshooter show it as **SERVICE LISTENERS**: `[FAIL]` rows give the bind error and the number of failed attempts, and a status that has stopped updating means proxyd is not running.

For a TCP Service targeting a replica group, `*.svc.local` returns the data IPs of nodes with running replicas. Each node forwards the Service port to its own replica; a node without a replica forwards to a replica node. DNS clients choose an address, so this provides discovery across replicas rather than guaranteed per-connection balancing. Ingress rules targeting a replica group use HAProxy round-robin across live mesh IPs, with health checks; when no replica is available, the route returns 503.

With the container mesh backend and DNS enabled, `meshrouterd` also serves both
zones at the node's mesh gateway on UDP/TCP port 53 inside the RootlessKit
network namespace. Managed mesh containers and Compose services use this
gateway as their nameserver, with `svc.local` followed by `mesh` as search domains. No host
port 53 or host-root capability is required. Explicit Compose `dns` settings
take precedence. Public names are forwarded through the host `proxyd` listener,
so its configured address must be reachable at the node's data IP.

**Resolver order.** Rootless nerdctl always lists rootlesskit's own resolver
(`10.0.2.1`) first in a container's `resolv.conf`, ahead of any `--dns` or
Compose `dns:` setting. Go and glibc programs stop at the first definitive
answer, so on a host whose upstream answers NXDOMAIN for `svc.local` they would
fail with `no such host` even though the gateway is listed second (musl-based
images such as Alpine ask every nameserver at once and hide the problem). The
agent therefore rewrites each managed container's `resolv.conf` in place so the
gateway is the first nameserver and the original ones stay as fallbacks. It
does this right after `run` and `compose up`, and again on every 15-second state
poll, so containers placed before an upgrade are repaired without being
recreated. It only does so when the resolver is on port 53, which is the mesh
gateway; a resolver on another port cannot be written to a `resolv.conf`.
Containers the orchestrator did not place, including `meshrouterd` itself, are
left alone.

Each node shares its container state with all other nodes over the existing
authenticated NodeService RPCs. Discovery omits unreachable/removed nodes and
reports older than two minutes. A temporary container inspection failure keeps
the last good report rather than publishing an empty IP table.

### Mesh discovery names

With `--mesh` and DNS enabled, managed containers reach each other across nodes
by name and container port, with no Service, IngressRule or published port. The
server must listen on its container interface (for example `0.0.0.0:8080`).

| Target | Name | Answer |
|---|---|---|
| Standalone workload `web` | `web.mesh` | its mesh IP, or every replica's |
| Standalone replica `web-0` | `web-0.mesh` | that instance |
| Compose service `api` in stack `shop` | `api.shop.mesh` | every running `api` instance, across all `shop` replicas |
| Compose ordinal 1 of `api` in `shop` | `api-1.shop.mesh` | that container (non-replicated stacks only) |
| `api` in stack replica `shop-0` | `api.shop-0.mesh`, `api-1.shop-0.mesh` | that stack instance / ordinal |

A bare stack name (`shop.mesh`) and a bare service name (`api.mesh`) are never
published: a stack's services stay separate records, and Compose-local aliases
(`api` inside `shop`) keep working as before. Use the qualified `.mesh` name for
cross-node calls; the search order (`svc.local`, then `mesh`) is unchanged.
Answers carry TTL 5 and list every eligible instance; multi-A answers are
discovery, not load balancing or retry. Only running instances whose mesh IP is
in the reporting node's subnet, whose identity resolves to a current Raft
workload placed on that node, and whose node is healthy or draining are
published. Names are case-insensitive and must be valid DNS labels; an invalid
name, or one claimed by two workloads (for example a singleton `web-0` next to
replica group `web`), is suppressed and logged by the orchestrator as
`mesh DNS record suppressed`. New submissions whose names would collide this
way are rejected by the leader.

Host `proxyd` does **not** dial mesh addresses: the mesh bridge and routes live
inside the RootlessKit namespace. Services and IngressRules keep using the local
loopback port or the remote node's SystemPort. ingressd, which is attached to
`mesh0`, still dials standalone workloads' mesh IPs directly.

### Headless Services

The console's **Services** menu groups three ways to reach workloads:
**Headless Services** (mesh DNS aliases), **NodePorts** (the former TCP
Services: a stable TCP port across nodes) and **Ingress** (the former Web
Services: HTTP/HTTPS routing by domain and path). Existing NodePorts and
ingress rules keep their IDs, ports and configuration; the old
`#tcp-services`/`#web-services` page IDs still work.

A headless service is a persistent alias `<name>.mesh` for chosen mesh
endpoints. Pick a workload (for a stack, one Compose service), then either
**Replica group** — every eligible instance as the workload scales — or
**Specific replica** — one logical instance (for a replicated stack, the stack
replica plus the service ordinal). The form previews the resolved endpoints and
the connection address; a valid target can be saved while nothing is running.
**Edit target** repoints an alias deliberately.

| Selection | Example alias | Answers |
|---|---|---|
| Replica group `payments` | `payments-internal.mesh` | eligible IPs of payments-0, -1, -2 |
| Specific replica `payments-2` | `payments-pinned.mesh` | payments-2 only, wherever it runs |
| Stack `shop`, service `api` | `shop-api.mesh` | every api instance across the stack group |
| Stack replica `shop-0`, `api` ordinal 1 | `shop-api-pinned.mesh` | that one api container |

- The target is bound to the workload by kind and name (the replica group's
  parent for replicated workloads), plus replica index, Compose service and
  ordinal — never by container ID. Workloads are updated by removing and
  redeploying them, so an alias reconnects automatically when a workload of
  the same kind and name is deployed again, still pinned to the same replica
  index or ordinal. A pinned replica follows recreation and moves between
  nodes; while its workload is absent, scaled below it, or ambiguous (two
  workloads with that name predating the uniqueness check), the alias stays
  configured, answers NOERROR with no records, and shows *Unavailable* with
  the reason. It never switches to a different replica. Because the binding is
  by name, deploying an unrelated workload under a removed workload's name
  also attaches its aliases — rename or delete aliases you no longer want.
- Aliases saved before name binding are converted by the leader to the name
  of their current workload; one whose workload was already removed keeps its
  old binding and stays unavailable until you edit its target.
- Answers are the endpoints' mesh IPs (TTL 5) with the same eligibility as
  automatic mesh names. Clients connect on the container port directly, over
  TCP or UDP: no port, virtual IP, proxy or TLS is added. An HTTPS client still
  needs a hostname the backend's certificate covers.
- Names are single DNS labels, unique case-insensitively among aliases and
  automatic standalone/replica names (`web`, `web-0`). Conflicting aliases and
  later conflicting workload submissions are rejected. Deleting an alias leaves
  its workloads alone. Aliases are included in export/import, referenced by
  workload name and kind.
- Mixed versions: only upgraded nodes apply alias changes and serve aliases.

### Mesh peer addresses

Each node sends to the other nodes' `--mesh-endpoint` (by default its data
address and `--mesh-listen-port`) and keeps sending there. WireGuard would
otherwise switch to the address a peer's packets appear to come from, which
behind RootlessKit is a port that does not accept the replies, so no traffic
passes. A node whose peers cannot be reached at their endpoint, such as peers
behind NAT, needs `--mesh-roaming` to learn their addresses instead. Set it on
the node doing the learning, not on the node behind NAT.

### Mesh privileges

The general constraints (no `CAP_NET_ADMIN`, no ports below 1024) apply to the
host process. The one exception is the managed `meshrouterd` container, which
runs in the rootless user's RootlessKit network namespace with namespaced
`NET_ADMIN` (TUN `wg0`, routes, IP forwarding, the gateway address) and, with
DNS enabled, namespaced `NET_BIND_SERVICE` for the gateway resolver on port 53.
None of this reaches the host namespace: no host routes, firewall rules or
privileged host ports are configured.

### Mesh upgrades, migration and recovery

**Identity labels.** Compose services now carry `orchestrator.workload-id`, and
nodes report each service's Compose project, service and ordinal. Stacks created
by an older version have neither, so they are not published until recreated:
redeploy the stack (remove and resubmit, or redeploy its template). Standalone
containers started before mesh attachment or gateway DNS are likewise listed
under *needs recreation* in diagnostics. Editing saved YAML does not change
running containers. During a rolling upgrade, standalone records keep working;
Compose discovery appears per node as its containers are recreated.

**Peer identity.** Followers report their mesh public key and endpoint on every
heartbeat, and the leader for itself. A changed pair is committed with a narrow
Raft update that leaves the subnet, drain state and addresses alone; every node
re-renders its WireGuard peers within seconds, without restarts. A partial or
malformed pair is rejected. Keys persist in `<data-dir>/mesh/private.key`; do
not delete it as an upgrade shortcut. Mixed-version caveat: a follower still on
an older version applies the leader's full node copy instead, which is
equivalent unless a drain lands at the same instant.

**Network drift.** The orchestrator rechecks `mesh0` every 30 s (subnet, gateway,
`--internal`, mesh route, MTU) and retries failures every 2 s. When it drifted:

1. Placement attachment is disabled and lifecycle operations wait.
2. Attached containers are classified first. If any unmanaged container pins
   `mesh0`, nothing is changed and the error names them; remove or disconnect
   them and the next check proceeds.
3. Compose projects to restore are recorded in
   `<data-dir>/mesh/pending-compose.json` *before* anything is removed.
4. ingressd (and meshrouterd, if attached) is suspended through its controller;
   it is restored only if its saved desired state is running, so an intentional
   Stop survives the migration and orchestrator restarts.
5. Managed standalone containers are removed (the leader re-places them), and
   the network is rebuilt.
6. Recorded Compose projects are re-upped from their materialized files (gaining
   the identity label) until they succeed or the stack is no longer placed on
   this node — also after a daemon restart. The migration is not complete while
   `pending_compose` is non-empty.

### Mesh diagnostics

```bash
ctl network troubleshoot                      # includes the MESH section on mesh nodes, and SERVICE LISTENERS (proxyd)
ctl network troubleshoot --target api.shop.mesh:8080
```

The web console's Networks → troubleshooter shows the same data. The MESH section
separates configuration from traffic: subnet/gateway, network check and drift,
pending Compose recovery, containers needing recreation, peers configured vs.
other nodes, the RootlessKit UDP forward, and meshrouterd's own status file
(`<data-dir>/mesh/status.json`: gateway address, gateway DNS listener, per-peer
last handshake and byte counters). `traffic` is `verified` only after a recent
handshake with data received; `configured` means no recent handshake, which is
idle or unverified rather than an outage; `single-node` is valid with no peers;
`unknown` means the router status is missing or stale. Status files and reports
never contain private or preshared keys.

Connectivity probes attached to `mesh0` use the same gateway resolver as
workloads. Each result reports DNS (resolver, answers or error) separately from
the connection, and a failed stage: `discovery`, `route-gateway`,
`tunnel-or-forwarding` (timeout), `destination-listener` (refused) or `probe`.

The console's **System services** Start/Stop actions share a controller with
automatic recovery. Stop saves the stopped state in
`<data-dir>/system/services.json`, stops and removes the managed container, and
releases its owned runtime resources. Configuration and certificates in the
bind-mounted data directory are retained. The service stays stopped across
orchestrator restarts until Start is selected. Start creates a missing container
or resumes an unchanged stopped container. Unexpected stops are recovered while
the desired state is running.

If nerdctl reports an orphaned name reservation, recovery verifies that both its
container ID and service name are absent before backing up the record. Repairs
use the configured nerdctl data root and canonical containerd socket's store;
other stores are not modified. Backups are retained under that store's
`orphaned-names/<namespace>/` directory. Runtime and cleanup errors are returned
to the console and recorded in orchestrator logs.

### nerdctl data root

nerdctl keeps containers' files and named volumes in
`~/.local/share/nerdctl/<hash>/`, where `<hash>` comes from the containerd socket
path it is given. The orchestrator uses `/run/containerd/containerd.sock`, the
path inside RootlessKit's namespace, so it shares the root `1935db59` with
`nerdctl` run by hand. Earlier versions passed `$XDG_RUNTIME_DIR/containerd/…`,
which resolves to a different random path, and so a new empty root, after each
containerd restart.

**After upgrading from such a version**, volume data is in one of the old roots.
The orchestrator will not start a workload whose named volume is empty or absent
in the root in use while another root has data for it. The node's log and
`ctl doctor` list each one. For each, with the workload stopped:

```bash
ls -ld ~/.local/share/nerdctl/*/volumes/orchestrator/NAME   # pick the right copy
nerdctl -n orchestrator volume rm NAME                      # only if it exists here, empty
mkdir -p ~/.local/share/nerdctl/1935db59/volumes/orchestrator
mv ~/.local/share/nerdctl/OLD/volumes/orchestrator/NAME ~/.local/share/nerdctl/1935db59/volumes/orchestrator/
```

If several old roots hold data, the newest is usually the live one, but check
before choosing. `ctl doctor` warns when a volume has data both here and in an
old root. Do not delete old roots until you have checked them. Anonymous volumes
are not listed. If you set `data_root` in `nerdctl.toml`, use it in place of
`~/.local/share/nerdctl`.

---

## ingressd flag reference

`ingressd` runs as the entrypoint of a container that also contains HAProxy. It watches `<data-dir>/ingress/config.json` and manages the HAProxy child process.

| Flag | Default | Description |
|---|---|---|
| `--config` | *(required)* | Path to `ingress/config.json` written by the orchestrator |
| `--haproxy-bin` | `haproxy` | Path to the HAProxy binary |
| `--haproxy-cfg` | `<config-dir>/haproxy.cfg` | Path where ingressd writes the generated HAProxy config |
| `--certs-dir` | `<config-dir>/certs` | Directory for per-domain PEM files (cert + key concatenated) |
| `--http-addr` | `:80` | HAProxy HTTP bind address inside the container |
| `--https-addr` | `:443` | HAProxy HTTPS bind address inside the container (empty = disabled) |
| `--proxy-protocol` | false | Accept PROXY protocol v1/v2 headers; use when the host HAProxy sends `send-proxy` |

For the `ingressd` that the orchestrator manages, do not set these flags yourself. It is started with `--proxy-protocol` by default, so whatever connects to it must send a PROXY header (`send-proxy` in HAProxy); other requests are refused. If clients connect to it directly, or your proxy cannot send the header, run the orchestrator with `--ingressd-proxy-protocol=false` (or `install.sh --no-ingressd-proxy-protocol`) on that node. The container is replaced when the setting changes.

### How ingressd manages HAProxy

ingressd is the container entrypoint (PID 1). It starts HAProxy as a child process (no daemon mode). On config change:

Each ingress rule can set a response timeout in seconds in the web console, or with `ctl ingress create --response-timeout SECONDS`. This controls HAProxy's `timeout server` for that rule: how long it waits without a response from the backend. Omit it to use the existing 30-second default. Values up to 86400 seconds are accepted; the 5-second backend connection timeout is unchanged. If a host HAProxy forwards public traffic to ingressd, set its client and server idle timeouts above the largest rule timeout; the [deployment example](deploy.md#configure-the-host-haproxy) uses 86405 seconds.

1. Cert files are written to `--certs-dir` (one `.pem` per domain: cert + key concatenated).
2. A new `haproxy.cfg` is generated and written atomically.
3. If the config is unchanged (SHA-256 match), the reload is skipped.
4. Otherwise a new HAProxy process is started with `-sf <old-pid>` — HAProxy's graceful reload. The old process finishes draining active connections, then exits.

SIGTERM/SIGINT forwarded to ingressd are passed to the HAProxy child so it drains cleanly before the container stops.

### TLS / HTTPS

Domains with TLS certs stored in cluster state (via `ctl domain`, the web console, or [Let's Encrypt](#lets-encrypt-acme-certificates)) are written as `<id>.pem` files in `--certs-dir`. HAProxy loads all `.pem` files from the directory and performs SNI-based certificate selection automatically.
An ingress rule created with `ctl ingress create --host` uses the certificate of an enabled domain with the same hostname.

The generated HTTPS listener requires TLS 1.2 or newer, permits only ECDHE AEAD cipher suites for TLS 1.2, and rejects connections whose SNI does not match a loaded certificate. For hostnames with a certificate, the HTTP listener redirects requests to HTTPS with status 308. HTTPS responses include `Strict-Transport-Security: max-age=31536000`, and both listeners set `X-Forwarded-Proto` for the backend. Routes without a certificate remain available over HTTP. No HTTPS listener or redirect is generated when `--https-addr` is empty.

In the admin console, open **Networking → HTTPS policy** to change the minimum TLS version, narrow or reorder the approved TLS 1.2 and 1.3 cipher suites, require matching SNI, control HTTP redirects, and set the HSTS max-age. The policy is stored in Raft and pushed to ingressd through its watched config file; saving it reloads HAProxy without rebuilding the image. Cipher inputs accept only the forward-secret AEAD suites in the default lists.

The web console generates a self-signed domain certificate when none is supplied. Public sites need a certificate and complete chain from a CA trusted by their clients. Domain certificate imports must include the domain in the leaf certificate's Subject Alternative Name and use a currently valid certificate paired with the stored private key.

```bash
# Ingress with TLS — domain cert must exist in cluster state
ctl domain create api.example.com --cert cert.pem --key key.pem
ctl ingress create --host api.example.com --path / --fqdn api --port 80
ctl domain list      # name, certificate source, expiry
```

To have a CA sign a request while the private key stays in the cluster:

```bash
ctl domain create api.example.com               # self-signed placeholder, plus a CSR
ctl domain csr api.example.com --output api.csr # send this to your CA
ctl domain import-cert api.example.com --cert signed-fullchain.pem
```

`import-cert` refuses a certificate that does not match the stored key, does not cover the name, or is outside its validity period. Manual certificates are not renewed; repeat the steps before they expire. Both commands are refused for domains managed by ACME or OpenBao (turn that management off first).

### Let's Encrypt (ACME) certificates

The cluster can get and renew a domain's certificate itself, using the ACME HTTP-01 challenge (Let's Encrypt by default).

```bash
# Try it against Let's Encrypt staging first (untrusted certificates, generous limits)
ctl domain create api.example.com --acme --email ops@example.com --accept-tos --staging
ctl domain status api.example.com --wait      # exit 0 when issued, 7 if the attempt failed, 8 on timeout

# Then switch the same domain to production
ctl domain cert api.example.com --acme --email ops@example.com --accept-tos
# Existing domains work too; the current certificate stays in place until the new one arrives
ctl domain renew api.example.com               # issue now, ahead of schedule
ctl domain cert api.example.com --off          # stop managing it; the certificate stays
```

The web console has the same options under Domains (create form) and on a domain's page (**Let's Encrypt**). `--json` is accepted everywhere. `--directory URL` selects another ACME CA.

**What has to be true**

- The name is a public DNS name pointing at the cluster. Wildcards, IP addresses and single-label names are refused; wildcards need DNS-01, which is not built.
- Port 80 reaches `ingressd`. The CA fetches `http://<name>/.well-known/acme-challenge/<token>`, and the request can land on any node that the name resolves to.
- Behind the host HAProxy, the TCP-passthrough setup in [deploy.md](deploy.md#configure-the-host-haproxy) already forwards port 80 to ingressd. If the host HAProxy terminates TLS instead, give port 80 a frontend that forwards at least `/.well-known/acme-challenge/` to `127.0.0.1:8080`, and let ingressd keep the certificate for the names it serves, or keep using `certbot` there.
- Every node runs this release or newer. ACME domains need cluster protocol 6; until all nodes report it, the request is refused (or, for an existing domain, the issue waits) rather than risk an older node dropping the ACME settings. Nodes whose `ingressd` is the embedded image pick up the new image on upgrade; an `ingressd` you run by hand must be rebuilt, or it will not answer challenges.

**How it works**

1. The leader checks every ACME domain every 15 seconds. A domain is due when it has no certificate, when an issue was requested, or when less than a third of the certificate's lifetime is left (30 days for Let's Encrypt's 90-day certificates).
2. It opens an order and writes the challenge token and key authorization into the domain record in Raft. Every node writes it into `ingress/config.json`, and `ingressd` answers that path on its HTTP listener, ahead of the HTTPS redirect and any route. This works before the domain has a route or a certificate.
3. The leader waits 10 seconds for the challenge to reach every ingressd, then asks the CA to validate. On success the certificate and a fresh key replace the old ones and the challenge is removed; HAProxy reloads gracefully.
4. A failed attempt (unreachable port 80, wrong DNS, CA error) keeps the current certificate, records the reason (`ctl domain status`, shown on the domain's page) and retries after 5 minutes, doubling up to 6 hours. This keeps a misconfigured domain well below Let's Encrypt's limit on failed validations. `ctl domain renew` or saving the configuration again resets the backoff.
5. A leader change mid-order simply starts a new order; the old challenge is cleared. The account key is created once per domain and reused for renewals.

**Limits**

- HTTP-01 only. There is no wildcard support and no TLS-ALPN-01.
- The ACME account key is stored in the Raft log in plaintext, like domain private keys. Protect Raft snapshots and backups accordingly.
- Each ACME domain has its own account, so a cluster with many domains makes many registrations (Let's Encrypt allows 10 per 3 hours per IP).
- Export bundles carry the account email and CA but not the account key; an imported ACME domain registers a new account and is issued on the importing cluster.
- Changing a domain's name drops its certificate (it would not cover the new name) and requests a new one; the host is served over plain HTTP until it arrives.

---

## Security

### Traffic between workloads

Workload mTLS puts a proxy beside each replica so that only authorized
workloads can call a service. A new cluster starts with it in `strict` mode; an
existing one stays `off` until enabled. **Read
[workload-mtls.md](workload-mtls.md) before relying on it**: it lists the
configuration, migration and rollback steps, and what is not supported
(including Compose stacks) or not yet verified.

### Admin token (ControlService + web console)

All `ctl` commands and web console API calls require a bearer token. On first bootstrap the token is auto-generated and saved to `<data-dir>/admin-token`. It is printed only if it cannot be saved.

**Distribute the token to operators:**
```bash
# Save for ctl use (picked up automatically)
mkdir -p ~/.config/orchestrator
cat /var/lib/orchestrator/admin-token > ~/.config/orchestrator/token
chmod 600 ~/.config/orchestrator/token

# Or set per-session
export ORCHESTRATOR_TOKEN=$(cat /var/lib/orchestrator/admin-token)

# Or pass explicitly
ctl --token <token> ps
```

**Token rotation:** replace `<data-dir>/admin-token` with a new random value and restart the orchestrator. All connected clients need to update their stored token. Currently a single token is supported — all operators share it.

### Signing in with `ctl login` (API tokens and contexts)

To get `ctl` on a machine that is not a node, see [Client only](install.md#client-only). Instead of sharing the admin token, each person or script can have its own **revocable token**. Signing in uses the same accounts as the web console (the bootstrap `admin` password, or an LDAP / Active Directory user with MFA) and saves a token for a named cluster, a *context*:

```bash
# First time: see the node's certificate pin, compare it with the node's startup log, then save it
ctl --server 10.0.0.5:7946 login
ctl --server 10.0.0.5:7946 login --pin sha256:…

# Sign in and save the context (asks for the password, and the MFA code if the account has one)
ctl --server 10.0.0.5:7946 login --context prod --user alice

ctl ps                          # uses the current context (the first one you add)
ctl --context staging ps        # or ORCHESTRATOR_CONTEXT=staging
ctl context list                # * marks the current one
ctl context use staging         # needs a terminal; scripts and agents pass --context instead
ctl --context prod logout       # revokes the token on the cluster and deletes the local copy
```

- **Where things go.** `~/.config/orchestrator/ctl.json` holds each context's server, web address and the path of its token file, next to the certificate pins. The token itself is in `~/.config/orchestrator/tokens/<context>` (owner-only). Signing in again to the same name replaces the token and revokes the old one (`--keep-old` keeps it).
- **Precedence.** `--server`, `--web` and `--token` come first, then `ORCHESTRATOR_TOKEN`, then the context, then the defaults. A context's token is never sent to a different `--server`, and a context with no token never falls back to the default token file.
- **The password.** The web console address must be `https://` (or this machine); `ctl login` refuses to send a password over plain http to another host unless you pass `--insecure-http`. Over https, `ctl` accepts the certificate that matches the saved pin or one that verifies normally. For scripts, `--password-stdin` reads the password from stdin.
- **Tokens.** Tokens expire after 90 days by default (`--expires-days`, 0 = never) and have a role: `admin`, or `readonly`, which can only use `ctl`'s read commands (not the web API, since some of its GET routes return private keys). `ctl token list`, `ctl token create --name ci --role readonly`, `ctl token revoke ID`, and the **Tokens** page in the console list and revoke them. A token stops working at once when it is revoked, expires, or its owner's account is disabled or deleted. Only a hash is stored, in the Raft log.
- **Upgrading.** Tokens need cluster protocol 7: every node must be upgraded before the first token is created. The shared admin token keeps working beside them, as a break-glass credential; rotate it as below.
- **Not covered.** Tokens are not scoped to part of a cluster, there is no per-token audit trail or last-used time, and `ctl mcp` uses whatever context was in effect when it started.

### mTLS between nodes

Every node generates a self-signed ECDSA P-256 certificate on first start, stored in `<data-dir>/node.{crt,key}`; its pin (`sha256:` + the SHA-256 of the DER certificate) is logged at startup as `TLS identity ready … pin=`. All node-to-node traffic, gRPC and Raft alike, uses mutual TLS with cert pinning. Each node's certificate is stored in the Raft state when it joins, and later connections are verified against it. The certificates are self-signed and carry no hostname, so trust is by exact certificate, never by CA or name.

**Raft** runs over TLS 1.3 with a client certificate required in both directions. A peer is accepted only if its certificate is pinned in cluster state, or is in `<data-dir>/raft/trusted-peers.json`. That file holds every member certificate the node has seen, plus the leader certificate a joining node learned from its verified heartbeat. It exists so a restarted node, which has not replayed its log yet, still accepts members that joined after its last snapshot. Plain-TCP Raft is no longer supported (see Upgrading the binary).

**Joining.** A joining node verifies the node it contacts before sending the join token. It uses the pin from a `TOKEN@sha256:PIN` join string or, on later restarts, the pin it recorded for that address in `<data-dir>/known-seeds.json`, much like SSH's `known_hosts`. With a bare token and no recorded pin, the first contact is trust-on-first-use and the node logs a warning. When a follower redirects it to the leader, the response carries the leader's certificate from cluster state, so the leader is verified too.

Every NodeService RPC (workload placement/removal, state reports, cron execution, HTTP/TCP forwarding, and any method added later) requires the caller's client certificate to be pinned in cluster state. The only exception is `Heartbeat`, the join path, which authenticates itself:

- the caller must present a client certificate, and the certificate it registers is the one presented on the connection (a `tls_cert` claim that differs is rejected);
- a heartbeat for an already-registered node ID must come from that node's pinned certificate;
- a new node is admitted only with the correct join token.

Because a node's identity is its pinned certificate, deleting `<data-dir>/node.{crt,key}` locks that node out of the cluster; rejoin it under a new node ID. Certificate rotation is not supported yet.

### Verifying the server from `ctl`

`ctl` verifies the server's certificate pin before it sends the admin token, using the first of:

1. `--server-pin sha256:...`
2. a pin saved for that `HOST:PORT` with `ctl login`
3. for an address of the machine ctl runs on (localhost or one of its interface IPs), the local node's certificate in `--data-dir` (default `~/.local/share/orchestrator`)

Any other server is refused. To manage a remote node, read the pin from that node's startup log (or let `ctl login` show it, then compare it with the log), and save it:

```bash
ctl --server 192.168.1.11:7946 login                       # shows the pin the server presents
ctl --server 192.168.1.11:7946 login --pin sha256:...      # verifies the server and saves the pin in ~/.config/orchestrator/ctl.json
```

`--insecure-skip-verify` turns verification off and prints a warning. Use it only when you accept that the token goes to whoever answers.

### Join token

The join token is a 128-bit random hex string generated on bootstrap and written to `<data-dir>/join-token`. Every incoming heartbeat from a new node is checked against this token. Nodes that present the wrong token are rejected with `Unauthenticated`.

Any node can become leader, so every node needs the token: joining nodes persist the `--join-token` they were started with into their own `<data-dir>/join-token`. A leader with no join token configured refuses to admit new nodes (`PermissionDenied`); already-registered nodes keep working. Nodes joined before the token was persisted on joining nodes should be given `--join-token` (or the file) once, so a later leadership change does not block new joins.

If the token file is lost: stop all nodes, delete all `<data-dir>/join-token` files, restart the bootstrap node (it generates a new token file), then rejoin all other nodes with the new token. The Raft log and workload state are preserved.

### Firewall rules

Only the following ports need to be reachable between cluster nodes:
- `7946/tcp` — gRPC (mTLS-protected)
- `7947/tcp` — Raft (mTLS-protected)

The ingress proxy (`8080`) and web console (`7948`) should be behind a load balancer or firewall that restricts access as appropriate for your environment. The DNS port (`5353`) only needs to be reachable from containers on the same host.

---

## CLI reference

All commands default to `localhost:7946`. Use `--server HOST:PORT` to point at a remote node.

```bash
ctl [--server HOST:PORT] COMMAND [flags]
```

### Workloads

```bash
# Run a container (host port is auto-assigned from 30000–32767)
ctl run --name nginx nginx:alpine -p 80

# Run with environment variables and a volume
ctl run --name api myimage:latest \
  -p 3000 \
  -e DATABASE_URL=postgres://db:5432/app \
  -v /data/uploads:/app/uploads

# Deploy a Compose stack
ctl stack --name myapp -f docker-compose.yml

# List all workloads
ctl ps

# Filter by phase
ctl ps --phase running

# Show full cluster state
ctl status

# Remove a workload (add --keep-volumes to keep its anonymous volumes)
ctl rm [--keep-volumes] WORKLOAD_ID [WORKLOAD_ID...]

# Choose what happens when the container exits (default: always)
ctl run --name job --restart on-failure alpine sh -c 'do-work'

# Change a running stack's compose file in place (same ID, node, secrets, volumes)
ctl stack --update --name shop -f docker-compose.yml --wait

# Why is it not running? Placement error, per-service state and exit codes, app health
ctl inspect WORKLOAD            # an ID or a name; --json for scripts

# Recent container output, read from the node that runs it (admin token)
ctl logs WORKLOAD [--service NAME] [--tail N]
```

**Updating a stack in place.** `ctl stack` refuses a name that exists. `ctl stack --update --name NAME -f FILE` replaces the definition of that stack instead of removing and recreating it, so you do not have to `ctl rm`, restore from Deleted items and resubmit:

- **Checked first.** The new file is parsed (it must declare services), and its `ports:`, secret declarations and OpenBao readiness are checked as for a new submission, before anything is stopped. A refusal changes nothing.
- **Same workload.** The stack keeps its ID, so its name, its per-service OpenBao identities (`NAME.SERVICE`), `ctl service` endpoints, ingress rules and mesh names carry on; nothing is deleted from OpenBao or moved to Deleted items. Secret and config flags you leave out (`--workload-secret`, `--global-secret`, `--secret`, `--secret-mount`, `--config`, `--secret-owner`) keep the values the stack was created with. Naming any flag of a kind replaces all of that kind.
- **Same node, same volumes.** It is stopped and started on the node it runs on, never moved, so its volumes are still there. Named volumes, including those declared in the compose file, are never deleted. Anonymous volumes (a `VOLUME` in an image, `-v /path`) are also kept, but the new containers do not reuse them, so they are left behind for `nerdctl volume ls`: put data you need in a named volume. A node that is not available refuses the update; bring it back first. Volumes cannot follow a stack to another node, which is why an update never moves it.
- **Failure and rollback.** If the old containers cannot be stopped, the old definition stays and the error says `unchanged`. If the new definition fails to start (an image that cannot be pulled, a port that is taken), the previous definition is started again and the command exits 7 with `update of workload ID failed: <reason>; rolled back to the previous definition, which is running again` (`"rolled_back": true` with `--json`). If that start fails too, the message says so and the cluster keeps retrying the previous definition; see `ctl inspect`. A stack with `--replicas` above 1 is rolled one replica per reconcile cycle instead and has no immediate rollback; changing between one instance and several is refused.
- **Other limits.** The containers are recreated even when the file is unchanged, so expect a short outage. The leader must run a version that knows `--update` (an older one rejects the name as already used). The MCP tool is `update_stack`.

**Checking a deployment before and after.** `ctl doctor` is read-only and runs from the node you are connected to (`--server`), making no change anywhere. It prints PASS, FAIL, WARN or SKIP per check, the commands that fix a failure, and whether the fault is in the cluster or **outside** it (public DNS, a provider firewall, the host HAProxy), and exits 7 if any check failed. `--json` gives the same as data, and the MCP tool is `run_doctor`. It needs the admin token because it opens connections.

```bash
ctl doctor --image ghcr.io/acme/api:v1 --domain app.example.com --secrets
ctl doctor -f docker-compose.yml      # tests every image the file names
```

| Check | What it does | Scope of a failure |
|---|---|---|
| `registry` | For each `--image` (and each `image:` in `-f FILE`): asks the registry whether the manifest can be read with the login the cluster would send, following the registry's own token service. It reports no login, a refused login, a missing tag and an unreachable registry separately. Passwords are never printed. | cluster (login) or outside (network) |
| `openbao` | With `--secrets`: OpenBao must be configured, reachable, unsealed and able to deliver workload secrets. Without it a missing OpenBao is only skipped. | cluster |
| `dns` | Whether the managed containers on this node resolve `svc.local` first (see Resolver order). | cluster |
| `listeners` | Whether proxyd has bound every service port on this node. | cluster |
| `service` | Each `ctl service`: its target workload exists, runs, is healthy and publishes the port; otherwise the same explanation as `ctl inspect`. | cluster |
| `proxy-protocol` | Sends one request to this node's ingressd HTTP bind plainly and behind a PROXY v1 header to learn which it accepts, and reads the host HAProxy configuration (`--haproxy-config`, default `/etc/haproxy/haproxy.cfg`) for `send-proxy` on the server lines for that bind. A mismatch, which makes every request through the host proxy fail with HTTP 400, is a failure with the line to change. If the file cannot be read it says what to verify instead. A managed ingressd requires it unless the orchestrator runs with `--ingressd-proxy-protocol=false`. | outside (host config) |
| `acme` | For `--domain` (default: every Let's Encrypt domain): the public DNS record, a request to `http://DOMAIN/.well-known/acme-challenge/...` on port 80, and a reading of the last Let's Encrypt error (timeout, refused, DNS, rate limit, wrong answer). | outside, unless port 80 answers HTTP 400 |

What `ctl doctor` cannot know: the port 80 probe comes from the node itself, so a provider firewall that blocks only the internet is invisible to it. A timeout is reported as "probably blocked outside the cluster", with the ports to open, but the tool never claims to manage or have inspected a provider's firewall. Registry access is tested from this node; another node may have a different network. Each check runs on one node, so run `ctl --server NODE doctor` on the node that serves ingress or runs the workload to test that node.

**Diagnosing a workload without SSH.** `ctl inspect` asks the leader and prints one problem line followed by the evidence: the last placement error and how many consecutive attempts failed, the services of a stack with their state, exit code and health, the reason the reconciler last re-placed it and how many times, whether the node is still reporting, and, for an app, the release it belongs to with that release's status and error. A replicated workload shows its parent and then each replica. `ctl run --wait`, `ctl stack --wait` and `ctl wait` include the same problem line when a workload fails. `ctl logs` returns the newest `--tail` lines (default 100, at most 5000) of each container, from the node that runs them, so it works from any machine that can reach the leader. A container that cannot be read, a workload not yet on a node, an unreachable node, and a node too old to have this feature are each reported on their own entry rather than failing the rest. Total output is capped at about 3 MiB; older lines are dropped first and the entry is marked truncated.

What they never show: environment values, mounted secret files, config values or the compose file. A placement error that quotes a resolved secret or config value has that value replaced with `***` before it is stored. The leader keeps errors and retry reasons in memory only, so after a leader change `ctl inspect` still shows the live service state but the previous leader's error history is gone until the next attempt. A read-only token may use `ctl inspect`; `ctl logs` needs the admin token, because container output is whatever the application chose to print. The MCP tools are `inspect_workload` and `workload_logs`. Upgrade every node before relying on `ctl logs`: older nodes answer that they cannot return logs.

**What removing a workload deletes.** `ctl rm` removes the container (or the whole stack) and the things made only for it: a stack's networks (waited for, up to 30 s), the staged secret files, and the **anonymous volumes** of its containers. Anonymous volumes are the ones nerdctl creates for `-v /path` with no source, and for a `VOLUME` an image declares (the `postgres` and `redis` images do). Data in them is deleted with the workload, so keep data in a **named volume** (`-v data:/var/lib/postgresql/data`), or remove with `ctl rm --keep-volumes` to leave the anonymous volumes in place (they are then yours to find with `nerdctl volume ls` and delete). The same choice is `keep_volumes: true` on the MCP `remove_workload` tool and `?keep_volumes=true` on `POST /api/workloads/{id}/remove`; the web console has no button for it yet. The choice is stored with the workload, so a teardown that fails and is retried later still keeps them. Upgrade every node before relying on it: an older leader ignores the option and an older node never deletes volumes. Named volumes, and a stack's volumes declared in its compose file, are never removed. Removal waits until nerdctl no longer lists the anonymous volumes. If one will not go (it is still in use), the removal still succeeds and the node's log names the volume (`nerdctl volume rm`), because the volume cannot be found again once its container is gone. Volumes left by workloads removed before this behaviour are not cleaned up. Replacing a container of the same name when a workload is placed again does not delete its volumes either.

**Restart policy.** A container's `--restart` policy (`restart_policy` in the API and in templates) is enforced by the reconciler, not by nerdctl, so it behaves the same on every node. The reconciler checks every 30 s, which also spaces out restarts of a container that keeps crashing.

| Policy | Container exits with 0 | Container exits non-zero |
|---|---|---|
| `always` (default) | restarted in place | restarted in place |
| `on-failure` | workload `stopped` | restarted in place |
| `never` | workload `stopped` | workload `stopped` |

A container with a health check (an app with `health`, or one labelled `orchestrator.health=/path`) is also restarted, with `nerdctl restart`, when it fails the check three times in a row: not under `never`, not in the first two minutes after a start, further apart each time (up to 30 minutes), and not while its app has a release in progress. Stacks have no health checks here.

"In place" means the same container on the same node is started again, so its writable layer survives. A `stopped` workload is left alone until it is removed. If its container is started again (for example from the console), it goes back to `running`. Stacks do not use this setting: a service that is missing or exited non-zero is always restarted, and a service that exited 0 counts as finished (see Stack self-heal).

**CPU and memory limits.** `ctl run --cpus 0.5 --memory 256m` limits each instance and reserves the same amount on its node. CPUs are a decimal number (0.01 or more); memory takes `k`, `m`, `g` (binary) or bytes, at least `6m`. The web console's Submit Container form and definitions API (`cpus`, `memory`), the MCP `run_container` tool and app files accept the same values. A stack uses the Compose keys its services already have: `deploy.resources.limits` (or `cpus` and `mem_limit`), which nerdctl enforces; `deploy.resources.reservations`, when present, is what gets reserved instead. A stack reserves the sum over its services (times `deploy.replicas` or `scale`), leaving out services behind `profiles`; a value containing `$` is filled in on the node and is not counted. Limits need the `cpu` and `memory` cgroup controllers delegated to the user, which `install.sh` checks.

**Placement.** A node's capacity is its CPU count and total memory (`ctl nodes` shows both, and how much is reserved). A workload with limits goes only to a node with that much unreserved, choosing the one that ends up least full; if none has room, `ctl run` and `ctl stack` are refused with what each node has free, and a replica, app release or failed workload waits, with the reason in `ctl inspect`. Nothing is overcommitted. A workload without limits reserves nothing and goes to the healthy node with the fewest assigned workloads (ties broken by node ID). Only workload limits are counted: not the memory the OS, the orchestrator, its system containers or cron jobs use, so leave headroom. An update that asks for more than its node has left is refused before anything is stopped; an app without volumes is restarted on another node with room instead. A failed workload is retried on its assigned node while that node is healthy, and moves only when it is not.

**Stack self-heal.** Agents report each Compose service's state (`running`, `exited` plus its exit code, …), exited services included. Every 30 s the reconciler checks each running stack against the services its compose file declares. If any service is missing or has exited with a non-zero code, the stack is marked failed and re-placed on the same node, where `compose up -d` recreates missing services and restarts exited ones in place. A service that exited 0 counts as a finished one-shot job. Services behind `profiles` are ignored. Reports taken before the last placement are ignored, and so are reports from nodes too old to send service state.

**Agent restarts.** An agent works out which stacks it owns from three sources: the workloads assigned to it in its local Raft state, the `orchestrator.workload-id` label on its compose containers, and its in-memory placement cache. A restarted agent therefore keeps reporting a surviving stack straight away, and the stack is not marked failed and moved to another node.

**Idempotent placement.** The leader sends a hash of the workload with each placement, computed from its stored spec, host ports and secret/config reference names, never their resolved values. The container is labelled `orchestrator.spec-hash` with it. Placing the same workload again leaves a running container alone and starts a stopped one in place, re-staging its secret files first. A different hash, a different workload's container under the same name, or a container from an older version without the label is replaced, as before. Stacks rely on `compose up -d`, which recreates only the services whose own config changed. A rotated secret does not change the hash, so placement does not recreate anything for it.

**Stranded placements.** If a leader dies after assigning a workload but before placing it, the workload is left `scheduled`. The next leader waits one reconcile interval, and skips any placement it still has in flight itself. Then, if a fresh report shows the workload running on its node, it is marked `running`; otherwise it is placed again on the same node, which is idempotent. While that node is not healthy, the workload stays assigned to it. Each agent runs placements and removals for a given workload one at a time, so a late RPC from a deposed leader and the new leader's retry cannot interleave.

**Stack ports.** Rootless nodes cannot pick host ports, so the cluster assigns each `ports:` entry of a stack a loopback binding (`127.0.0.1:<allocated>:<container port>`) and rewrites the compose file at placement. The host side you write is ignored. Short form (`"5432"`, `"8080:80/udp"`, `"127.0.0.1:8080:80"`), long form (`target:` with optional `protocol:`), and inline (`ports: ["5432"]`) or block lists all work. `ctl stack` refuses a file with a container-side port range (`"8000-8010"`), a variable (`"${PORT}:80"`), a protocol other than tcp/udp/sctp, or a `ports:` alias, and names the service and entry. Point `ctl service create --fqdn service.stack --port <container port>` at the container port; it is refused until the stack declares that port under `ports:`.

**Replicas.** `ctl run --replicas N` and `ctl stack --replicas N` store a parent workload that never runs itself; the reconciler keeps N children (`<id>-r0` … `<id>-rN-1`) on healthy nodes, each with its own host ports. They are spread out first: a node gets a second one only when no node with room has fewer. Replicas that would collide never share a node, so need one each: those with volumes, and stacks with `container_name` or `network_mode: host`. `proxyd` shares a node's traffic between its local replicas (upgrade `proxyd` too: an older one sends it all to the first). Every 30 s it re-creates missing children (so nodes added later are used without resubmitting), re-places failed ones without doubling up on a node, and removes children beyond N. The parent shows `running` only when all N children are running, and `pending` otherwise — for example while no node has room, or there are fewer nodes than replicas that cannot share. Removing the parent removes every child.

**Rolling redeploy.** A saved template with more than one replica can be redeployed without deleting its parent workload. The reconciler removes and replaces one outdated child per cycle, waiting for a fresh node report that every remaining child is running before continuing. The parent stays `pending` while children differ from its new spec. A failed or unhealthy replacement pauses the rollout for retry. Single-instance redeploys and changes from multiple replicas to one still remove the old workload before creating the new one; these can interrupt service. There is no readiness probe beyond the node's running/stack-service status report.

**Removal.** `ctl rm` first marks the workload (and, for a replica parent, every child) `removing`, then tears it down on its node. Its record is dropped only after the teardown succeeds. If the teardown fails, `ctl rm` reports the nerdctl error and the reconciler retries the teardown every 30 s until it succeeds. A `removing` workload is never re-placed and cannot return to another phase. A replica parent is dropped only after all of its children are gone. For a stack, teardown waits up to 30 s after `compose down` for project-owned networks to disappear; external networks are unaffected. The compose file, `.env` and staged secret files remain until that wait succeeds, so a retry can finish cleanup. A workload whose node has left the cluster is dropped without a teardown.

### Nodes

```bash
# List nodes
ctl nodes

# Move a node's workloads elsewhere and place nothing new on it
ctl drain --wait NODE_ID

# Let it take workloads again (moved ones stay where they are)
ctl undrain NODE_ID
```

### Ingress (HTTP routing)

The ingress proxy matches requests by `Host` header and URL path prefix, longest-prefix-wins.

`--fqdn` names the target container: a single container's workload name, or `service.workload` for one service of a Compose stack.

```bash
# Route all traffic to a workload
ctl ingress create --fqdn WORKLOAD --port 80

# Route by host
ctl ingress create --fqdn WORKLOAD --port 3000 --host api.example.com

# Route by path prefix
ctl ingress create --fqdn WORKLOAD --port 8080 --path /app

# List rules
ctl ingress list

# Delete a rule
ctl ingress delete RULE_ID
```

After creating an ingress rule, send traffic to any node's ingress address (e.g. `http://192.168.1.10:8080`). The proxy will route to the correct container even if it is running on a different node — cross-node requests tunnel through mTLS gRPC automatically.

### Service discovery (TCP + DNS)

Services provide stable named endpoints for TCP traffic (databases, caches, internal APIs). The system auto-assigns a port in the 40000–42767 range.

`--fqdn` takes the same form as for ingress rules: `workload`, or `service.workload` for a stack service.

```bash
# Expose a workload's port as a named service
ctl service create --name db --fqdn WORKLOAD --port 5432
# → created service abc123ef (system port 40000)

# List services
ctl service list

# Delete a service
ctl service delete SERVICE_ID
```

From inside any container (glibc-based), the service is reachable by name:
```bash
# DNS resolves api.svc.local to the node's data IP
psql -h db.svc.local -p 40000 mydb

# Or query the SRV record to discover the port dynamically
dig _db._tcp.svc.local SRV
```

For musl/Alpine containers where `options port:N` is not supported, connect directly using the node's data IP and the system port shown in `ctl service list`.

---

### Scheduled jobs (cron)

```bash
# Run an image on a 5-field cron schedule, on whichever healthy node has the fewest workloads
ctl cron create --name nightly-backup --schedule "0 3 * * *" --timeout 10m \
  -e TARGET=s3://bucket alpine:latest sh -c 'backup.sh'

ctl cron list
ctl cron status JOB_ID         # recent firings: status, exit code, duration, output tail
ctl cron run-now JOB_ID
ctl cron pause|resume JOB_ID
ctl cron delete JOB_ID
```

How it behaves today:

- The leader evaluates schedules every 5 s. Each firing is claimed through Raft before it runs, and the FSM rejects a second live claim for the same job and scheduled time, so two leaders cannot both start the same firing. A job with a firing still claimed or running is skipped (no overlap).
- A newly elected leader schedules forward from the moment it took over; missed schedules are not replayed.
- The job runs as `nerdctl run --rm` on the chosen node. Output is collected as a bounded 4 KiB tail of combined stdout/stderr. On timeout the job's container is removed and the firing is marked failed.
- Exit code 0 is `succeeded`; a nonzero exit, a timeout or a rejected start is `failed` and is never retried. If the outcome cannot be known (see below), the firing is `lost` under `--delivery at-least-once` (default), which retries it up to 3 attempts in total, and `failed` under `--delivery at-most-once`, which never retries.
- The last 50 finished firings per job are kept. A finished firing's status is final: a late result cannot overwrite it.

**Execution journal and leader changes.** The node runs each firing in its agent, bound to the job's timeout rather than to the leader's RPC, so a leader dying mid-run does not kill the job. Before the container starts, the agent writes `<data-dir>/cron/<firing-id>.json`, and it rewrites that file with the result when the run ends. A firing ID the node already knows is never started twice: a repeated request attaches to the run in progress or returns the stored result. Entries are deleted once the cluster has recorded the result, or after 7 days.

Every leader, a new one included, checks each claimed or running firing that it is not executing itself against its node's journal every 5 s:

| Node reports | Result |
|---|---|
| finished | the stored result is committed; the job is not rerun |
| still running | the leader attaches and waits for the result |
| never started (and the claim is over 30 s old) | at-least-once: `lost`, so a new attempt runs; at-most-once: `failed` ("not started") |
| started, but its agent restarted before the run ended | outcome unknown: at-least-once `lost`, at-most-once `failed` |
| node unreachable past the job timeout + 40 s | outcome unknown: at-least-once `lost`, at-most-once `failed` |

A node also refuses to start a firing that its copy of the cluster state already shows as resolved, which covers a late dispatch from a deposed leader.

**Guarantees.** The orchestrator starts each attempt of a firing at most once. External effects happen exactly once only for at-most-once jobs whose result was recovered. An at-least-once job's effects can happen up to 3 times, once per attempt, so make such jobs idempotent. Losing a node's data directory loses its journal; the leader then cannot tell "never started" from "ran", so treat that as at-least-once.

### Running a command in a workload

```bash
ctl exec app -- manage create-admin --email ops@example.com
printf '%s\n' "$PASSWORD" | ctl exec -i mystack --service web -- manage set-password admin
```

`ctl exec` runs one command in a running container and exits with its exit code.
There is no terminal. `-i` sends standard input (2 MiB at most); output is kept up
to 1 MiB per stream; `--timeout` defaults to 1m (10m at most), and a command that
outlives it may keep running in the container. It needs the admin token: a
read-only token is refused. The leader's log records each use (`audit: exec`)
with the caller, workload, node, program name and exit code. Arguments and input
are not logged, since they can hold passwords. Prefer `-i` for secrets, as
arguments are visible in the container's process list.

---

## Private registries

Add a registry's login once and nodes use it to pull images, so nobody runs `nerdctl login` on each node:

```bash
echo "$GHCR_TOKEN" | ctl registry add ghcr --url https://ghcr.io --username me --password-stdin
ctl registry list [--json]
echo "$NEW_TOKEN" | ctl registry update ghcr --password-stdin
ctl registry rm ghcr
```

There is deliberately no `--password` flag: an argument shows in the process list and the shell history. The same records are managed on the web console's Registries page.

- **Which login a workload gets.** The leader matches each image to a registry by its host (`ghcr.io/me/app` to the registry whose URL is `https://ghcr.io`; an image with no host is Docker Hub, also matched by `docker.io`, `index.docker.io` and `registry-1.docker.io`). A workload gets only the logins its own images need, so an image from a registry you have not added is pulled without one.
- **What a node receives.** The leader sends the login with the placement, to the node that is placing the workload and no other. The node writes it to a private docker config file (mode 0600 in a mode 0700 directory) for one pull and deletes it afterwards. It is not kept in memory with the workload, not stored in the cluster state, and never on a command line or in a log. A docker client sends a login only to its own registry host. This covers containers, compose stacks, cron jobs and the secret-fetcher pull.
- **Where the password is kept.** In OpenBao when it is configured, at `orchestrator/registry/<id>`, with only the path in the cluster state. Without OpenBao it is kept in the cluster state, readable by every node, and `ctl registry add` says so. A registry added before OpenBao was configured stays that way until you run `ctl registry update NAME --password-stdin`, which moves it. If OpenBao is configured but unreachable, adding or updating a password fails rather than quietly storing it somewhere weaker.
- **When OpenBao is sealed.** Placements still go ahead, without the login. A private image then fails with the registry's own message, unless the node has a login of its own. Images already on a node are unaffected.
- **Logins made by hand.** A `nerdctl login` on a node keeps working for any registry the cluster has no login for. For a registry it does have, the cluster's login wins.
- **Use a read-only token.** For GitHub, a token with only `read:packages`.
- **Export.** `ctl export` leaves out a password kept in OpenBao; add it again with `ctl registry update` after an import.
- **Upgrades.** Upgrade every node. A node that has not been upgraded ignores the login and needs its own `nerdctl login`.
- **Agents.** `list_registries`, `add_registry`, `update_registry` and `remove_registry` are MCP tools (see [agents.md](agents.md)); passwords come from a file, never an argument.
- **Not covered yet.** The build node pushing to a private registry.

## Workload secrets

Each service gets its own OpenBao identity and reads its secrets from `/run/secrets`. Usage is in [templates-secrets-config.md](templates-secrets-config.md), the OpenBao setup in [openbao-setup.md](openbao-setup.md), and the design and its limits in [workload-secrets-design.md](workload-secrets-design.md). Upgrade every node before using them: the leader will not place such a workload on an older agent.

A single container can also get a secret as an environment variable: add `--secret-env VAR=FILE` to `ctl run`, naming a file declared with `--workload-secret` or `--global-secret`. App files use `x-orchestrator: {env: VAR}`; the limits are listed in [apps.md](apps.md).

For a stack, name the service too:

```bash
ctl stack --name workflow -f compose.yaml \
  --global-secret temporal:DB_PASSWORD \
  --secret-env temporal:POSTGRES_PWD=DB_PASSWORD
```

The service's `entrypoint` and `command` are kept and started by the helper. It needs an `image` named literally (no `${VAR}`, `build` or `extends`), and the same variable must not also be under `environment`. An `entrypoint` or `command` written as a string with `$`, `#` or shell characters must be rewritten as a list. A value from `env_file` is overridden by the secret.

```bash
ctl secret set|unset --workload NAME [--service SERVICE] --name SECRET
ctl deleted list|restore|delete
```

## Web console

The web console listens on `127.0.0.1:7948`. Reach it through an SSH tunnel
(`ssh -L 7948:127.0.0.1:7948 user@<node>`), or start the node with
`--web-addr 0.0.0.0:7948 --web-tls`. Up to v0.1.12 it listened on all interfaces by
default: a node started without `--web-addr` is now reachable only locally.

It provides:
- Cluster overview (leader, node count, workload phases)
- Workload list with port allocation details
- Node list with resource info
- Ingress rule management (create, delete)
- Service management (create, delete)

The console reads state from the local node; it shows the same view as `ctl status`.

---

## Operations playbook

### Adding a node mid-cluster

Start the new node with `--join` pointing at any existing node (not just the leader — any node will report the current leader address back). No intervention needed on existing nodes.

### Removing a node

1. Move its workloads off: `ctl drain --wait NODE_ID`. It names any that stay and why. Workloads that declare volumes stay unless they were submitted with `--relocatable`; `ctl rm` and resubmit those yourself once their data is safe.
2. Stop the orchestrator process on the node.
3. The node will eventually appear as `unreachable` in `ctl nodes`

**What drain moves.** While a drained node is reporting, the leader moves its workloads one at a time: it stops the old containers, keeping their anonymous volumes, and starts the workload on another node. So a single instance has a short outage, and a replicated one moves one replica at a time while the others serve. A workload stays where it is, still running and looked after, when it declares volumes and is not `--relocatable`, when no other node has room for it (a replica that cannot share a node also needs one without a sibling), or when its other replicas are not all running; `ctl inspect` shows which. A relocatable workload starts with empty volumes on its new node; the data stays on the old one. System containers such as ingressd are not moved. `ctl drain --wait` exits 8 if something has not moved by `--timeout`.

### Node failure and fencing

A workload on a node that has stopped answering is ambiguous: the node may be partitioned rather than dead, and the workload may still be running there. Moving it could leave two copies running, or two writers on the same data. So by default the leader never moves a workload off its node on its own. A workload moves only when:

- its node was drained (`ctl drain`). Workloads are moved while the node reports (see Removing a node), and those still there once it has been silent for two minutes move then.
- `--node-dead-after` is set and the node has sent no state report for that long. A newly elected leader first waits that long itself, because it starts with no reports.
- it is a replica without volumes. Losing one replica is what replicas are for, so a failed replica is re-placed on another node.

Even when one of those conditions holds, a workload that declares volumes (container `-v` volumes other than secret/config files, or any compose volume) moves only if it was submitted with `--relocatable` (`relocatable: true` in the API, templates and exports). Otherwise the reconciler logs why it is leaving the workload where it is. Until then a failed workload is retried on its own node. This includes replicas, and redeploying a workload with volumes (from a definition, or by import with overwrite) updates it on the node it is on. A change that would leave the data behind is refused until you remove the workload: between one instance and several, between a container and a stack, or while its node is unavailable. A drained node that still reports restarts such a workload itself, relocatable or not.

### Restarting a node

Just restart the binary with the same flags (no `--bootstrap`). The node replays its Raft log, reconnects to the cluster, and resumes participating within a few seconds. Containers that were running before the restart are not affected (they continue running under `nerdctl`/`containerd`).

### Upgrading the binary

Rolling upgrade is safe between versions that share a Raft transport:
1. Rebuild the binary
2. On each non-leader node: stop orchestrator, replace binary, restart
3. On the leader: stop orchestrator (triggers leader election), replace binary, restart
4. Verify with `ctl status`

**Upgrading to Raft over mTLS needs a full-cluster restart.** A plain-TCP Raft node and a TLS one cannot talk to each other, so a rolling upgrade would split the cluster. Stop the orchestrator on every node, replace the binary everywhere, then start every node again. The Raft data and the pinned certificates are kept, so the only cost is one restart's worth of downtime. After the upgrade:

- `ctl` against anything other than the local node needs a saved pin (`ctl login`).
- New nodes should join with the join string from `<data-dir>/join-string` on any existing node.

The Raft log and BoltDB store are forward-compatible as long as the command types and state schema have not changed.

**Protocol versions.** Each node reports a protocol version, shown by `ctl nodes` (`—` means an older build, or one that has not reported yet). A node that meets a Raft command it does not know now stops with `unknown command type` instead of skipping it; upgrade that node and start it again. Builds from before this change still skip unknown commands silently. To protect them, the leader refuses newer features until every node has reported a current version, naming the nodes that have not: workload secrets, deleting or restoring definitions, headless services, the HTTPS ingress policy, OpenBao-managed certificates and node removal. Until every node is current, the leader also writes workloads without checking that they are unchanged since it read them, so a slow placement can still overwrite a newer change. Other newer settings on existing objects (restart policy, `relocatable`, response timeouts) are not checked, so still finish the upgrade promptly. An older node cannot join a cluster.

**What "stops on an unknown command" means.** Nothing upgrades itself: the process exits with an error, and exits again on restart until you install a newer binary. Its containers keep running. Only the leader writes commands, and it refuses newer ones while any node is older, so this should happen only after a downgrade. Downgrading is unsupported.

### Removing a node from the cluster

```bash
ctl nodes rm node3            # refused while workloads are assigned to it
ctl nodes rm --force node3    # they are treated as lost and may be moved
```

The node leaves the Raft cluster and its certificate is revoked, including on open connections. The leader cannot be removed. Use `--force` only when the node is powered off: otherwise a workload can end up running twice, and replicas with volumes start empty elsewhere. To remove several old, dead nodes, name them in one command.

**Removal is not containment.** The node keeps the data it already received, which includes TLS private keys, registry passwords, the OpenBao credential and the join and admin tokens. Containers on it keep running. The join token still admits a new certificate. If the node was lost or may be compromised, change the join and admin tokens, the OpenBao credential, registry passwords and TLS keys.

### Backup and restore

The full cluster state is in the Raft log. Back up `<data-dir>/raft/` on every node. The most important files are `raft.db` (BoltDB) and the `snapshots/` directory.

To restore a node from backup: stop the process, replace `<data-dir>/raft/` with the backup, delete `<data-dir>/agent/assignments.json`, restart. The file records the newest workload revisions the node has acted on; left in place, the node refuses requests made from the older state. If restoring the entire cluster from a snapshot, restore on all nodes simultaneously to avoid log divergence.

---

## Limits and hardening

- The built-in registry is read-only: it serves only the images embedded in the
  binary, and nodes pull them by digest. `docker push` to it is refused.
- A new secret or config value name may use letters, digits, `.`, `_` and `-`,
  up to 128 characters, not starting with `.` or `-`. Existing names keep working.
- The web console accepts request bodies up to 10 MiB (64 KiB on login and MFA)
  and allows one minute to send a request.
- An ingress request forwarded to another node is limited to about 4 MiB.
- Disabling or deleting a user, or resetting their MFA, ends their sessions. The
  bootstrap `admin` session lasts until it expires (8 hours) or logs out.
- Nodes forward traffic only to ports allocated to their own workloads.
- The web console allows 10 failed sign-ins per address and username, and 50 per
  address, in 5 minutes. Behind a reverse proxy all users share its address.
- Ingress host names may not contain spaces or punctuation other than `.`, `-`,
  `_`, a leading `*.` and a `:port`. Path prefixes must start with `/` and may not
  contain spaces, quotes, `#`, `\` or braces. Stored rules that break this are
  left out of the proxy configuration and logged.

## Troubleshooting

**Node shows as `unreachable` but is running**

Check that `--grpc-addr` is set to a routable address (not `127.0.0.1`) and that port 7946 is reachable between nodes.

**A container will not start**

A stopped container that fails with leftovers from an earlier run (`container
with given ID already exists`, or a missing `log-config.json` or `etchosts`) is
removed and created again. The error instead says it `needs action` when
processes of the earlier run are still running (stop them) or the container has
anonymous volumes (copy the data, then remove it), including ones left in an old
nerdctl data root (`~/.local/share/nerdctl/*/volumes/orchestrator/`). `ctl status` lists failing
system services under `NEEDS ATTENTION` (`problems` with `--json`).

**Workload stuck in `scheduled` phase**

The leader sent a placement RPC to the agent but did not get a success response. Check the target node's logs for nerdctl errors. Common causes: image pull failure, port already in use, invalid compose YAML.

**`not the leader` error from ctl**

The node you are talking to is not currently the leader. Use `ctl status` to find the current leader's address, then: `ctl --server LEADER_ADDR:7946 ...`. Alternatively, any command that hits a non-leader will report the leader address in the error message.

**Ingress returns 502 Bad Gateway**

- `no matching ingress rule` — no rule matches the Host header + path. Check `ctl ingress list`.
- `workload not scheduled` — the target workload has no `node_id`. It may be in `pending` or `failed` phase.
- `no allocated port for container port` — the port in the ingress rule does not match any port the container declared with `-p`.

**DNS not resolving `*.mesh` or `*.svc.local`**

Confirm `--dns-addr` is set. DNS settings are injected when containers are
created; recreate existing workloads after enabling DNS or upgrading from the
host-port resolver. A plain container restart retains its old DNS configuration.

`ctl network troubleshoot` lists every managed container's nameservers in order
under **CONTAINER RESOLVERS**, and says why one cannot resolve: no `--dns-addr`
on the node, a resolver on a port other than 53, or a first nameserver that is
not the `svc.local` resolver. After upgrading a node, containers whose first
nameserver was `10.0.2.1` are corrected by the agent within one poll (15
seconds); no recreation is needed for that. To test a name from inside the
network, add `--target db.svc.local:5432` to `ctl network troubleshoot`: it
resolves and dials the target from a throwaway container on each network and
reports the resolver used and the answers it got. Or look directly:
```bash
nerdctl --namespace orchestrator exec CONTAINER_NAME -- cat /etc/resolv.conf
# Container mesh backend: nameserver <node mesh gateway>, search svc.local mesh
# Queries use standard UDP/TCP port 53, without an options port:N dependency.
```

For other backends, containers still use the host data IP. If that listener uses
a nonstandard port such as 5353, clients that ignore `options port:N` require a
port-53 listener or forwarding rule.

When deploying the gateway DNS change, rebuild the `meshrouterd` image along
with `orchestrator` and `proxyd`. Routine builds retain committed image tars;
rebuild the mesh image explicitly before building the embedded orchestrator:

```bash
make internal/localregistry/images/amd64/meshrouterd.tar REBUILD_IMAGES=1
make build
```

Use `arm64` in the image path when building for arm64. Release builds already
rebuild the images. Check `meshrouterd` logs for the gateway DNS listener and
`proxyd` logs for host listener errors; a transient bind error retries each second.

**Join token rejected**

The joining node's `--join-token` does not match the cluster's stored token. Read the correct token from `<data-dir>/join-token` on the bootstrap node.

If the error is `PermissionDenied: this leader has no join token configured`, the current leader has no `<data-dir>/join-token`. Copy the cluster's token into that node's data directory (or pass `--join-token`) and restart it.

**proxyd listener not starting for a service**

Check that the service workload is in `running` phase (`ctl ps`) and that `<data-dir>/proxy/config.json` contains an entry for it. proxyd only binds ports for entries whose `node_id` matches its `--node-id` flag.

```bash
# Inspect the live proxy config
cat ~/.local/share/orchestrator/proxy/config.json | jq .
```

**ingressd container keeps restarting**

`ingressd` restarts HAProxy when it exits, waiting longer each time. After 10
failed restarts in a row (about 3 minutes) `ingressd` exits and the container is
restarted. HAProxy staying up for 30 seconds resets the count.

Check ingressd logs for HAProxy startup errors:
```bash
nerdctl logs ingressd
```

Common causes:
- `haproxy.cfg` is malformed (should not happen — file a bug)
- `--certs-dir` is not writable from inside the container (check volume mount permissions)
- HAProxy binary not found (the container image must be rebuilt if `haproxy` was not installed)

**HTTPS returns a certificate error**

The domain's TLS cert must be stored in cluster state and the ingress rule must reference the domain. Check:
```bash
ctl domain list      # confirm cert is present and enabled
ctl ingress list     # confirm the rule has the correct domain ID
```

Also verify `<data-dir>/ingress/certs/<rule-id>.pem` exists inside the container (or on the mounted volume).

**Real client IP shows as 127.0.0.1 in container logs**

The host HAProxy is forwarding without PROXY protocol. Either:
- Add `send-proxy` to the host HAProxy backend stanzas **and** make sure the orchestrator does not run with `--ingressd-proxy-protocol=false` (for an `ingressd` you run by hand, pass it `--proxy-protocol`)
- Or accept that `X-Forwarded-For` reflects the host HAProxy's IP rather than the real client (harmless for most use cases)

## Log forwarding to Loki

Set `--loki-url` on each node whose logs you want. All containers in the node's namespace are forwarded, labelled `node`, `container` and `workload_id`. Add Loki as a data source in Grafana to query them. Use `https` when authenticating, since basic auth over `http` sends the password in clear text.

Forwarding never slows a container. The newest delivered position is saved in `<data-dir>/logforward/position.json`, so after an agent restart it resumes from the container's own log. Lines can still be lost when:

- Loki is unreachable long enough to fill the 5,000-line buffer, which drops the oldest lines (logged by the agent);
- Loki rejects a batch (4xx other than 429), for example for lines older than it accepts;
- a container is removed or recreated before its lines are delivered.

A crash can resend the last second or so of lines.
