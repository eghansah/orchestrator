# Workload mTLS

Each replica gets its own HAProxy beside it. Applications keep using plaintext
and their usual hostnames and ports; the two proxies on a path speak TLS 1.3
with a certificate for each replica.

## Status

Read this before relying on it.

| Area | State |
|---|---|
| Standalone containers and replica groups, one node | Verified live |
| `.mesh` names (group and replica) and `.svc.local` services, one node with the mesh | Verified live |
| Ingress through `ingressd` | Verified live |
| Two nodes | Verified on two Debian 13 VMs on one machine (see [Two-node results](#two-node-results)). Not on two physical hosts |
| Headless service names | **Not verified** |
| NodePort (`ctl service`) with an external client | Verified only as far as "plaintext from the node itself is refused" |
| Workload health checks over TLS | Exercised only in the loopback HAProxy test |
| **Compose stacks** | **Not supported.** They run without a proxy and are reported `unsupported` |
| Upgrade from v0.7.1, including a half-upgraded cluster | Verified on the two VMs |

The live results used a proxy image and an `ingressd` image assembled locally on
the HAProxy 3.0.32 layers of the committed `ingressd.tar`. **A release must
build and commit `mtlsproxy.tar` and rebuild `ingressd.tar`**, and the live test
should be run again on those. With the old `ingressd` image, ingress to a
`strict` service fails.

A cluster that prohibits opt-outs refuses to place Compose stacks and other
unsupported workloads. If you need Compose under mTLS, this is not ready for you.

## How it works

For a replica `payments`:

- `payments` runs alone on a private network with no published ports. Its only
  resolver is its proxy.
- `payments.mtls` joins that network, the default bridge and `mesh0`. It holds
  the published ports and the replica's mesh IP, so the proxy is the only remote
  way in.
- The proxy answers DNS. A name of a protected service resolves to a virtual IP
  on the proxy, so two services can share a port. Other names are unaffected.
- Outbound, the proxy dials a real replica address and requires the
  certificate of the destination service.
- Inbound, it verifies the caller's certificate (issuance) and then checks the
  caller list (authorization). These are separate steps with separate log
  results.

No `iptables` rules, `NET_ADMIN` or raw sockets are used by the orchestrator.

## Identity and certificates

- Trust domain `spiffe://workload.orchestrator`, separate from domain
  certificates and node credentials. The identity is the workload name, or the
  replica group name. The certificate also names the replica.
- The CA is ECDSA P-256, valid five years, held in cluster state. Keys are made
  on the node; the leader signs a request only for a workload that cluster state
  assigns to the requesting node.
- Certificates last 24 h and renew 8 h before expiry (`--cert-ttl`,
  `--renew-before`; 10 minutes to 30 days).
- A failed renewal is shown as such while the current certificate is valid. Once
  it expires the proxy stops serving.
- Keys are `0600` files under `<data-dir>/mtls`, mounted only into that
  replica's proxy. Workloads that bind-mount the data directory, `/`, a runtime
  directory or a socket are reported `unsupported`.

**Rotating the CA.** Wait for every node to apply each step before the next.

```bash
ctl mtls ca add             # trusted by everyone, not yet signing
ctl mtls ca activate NEW    # certificates are reissued under it
ctl mtls ca retire OLD      # proxies restart, cutting open connections
```

In a single-node test under a steady call loop, one call in 40 failed, at the
retire step.

**OpenBao.** Its PKI engine was considered and not used: OpenBao is optional
here, and a sealed OpenBao would stop renewals and then traffic. The trade-off
is that the CA private key lives in Raft state, so protect node data
directories and snapshots accordingly. Issuance from OpenBao is not implemented.

## Policy

| Setting | Default | Meaning |
|---|---|---|
| mode | `strict` for a new cluster, `off` for an existing one | see below |
| opt-outs prohibited | no | **Set this for a financial institution** |
| default callers | `any` | `any`: any workload certificate from this cluster. `none`: nobody |

`off`: no proxies. `permissive`: proxies run, TLS is used where the destination
has a proxy, plaintext is still accepted, and a caller that would be refused is
logged `would-deny`. `strict`: only authorized TLS is accepted.

The ingress is never included in `any`; name it `ingress` in a service's list.
`*` means any workload.

```bash
ctl mtls status [--service NAME] [--json]
ctl mtls policy payments --callers checkout,ingress
ctl mtls policy payments --default-callers      # drop the list
ctl mtls policy legacy --opt-out                # accept inbound plaintext
ctl mtls set --prohibit-opt-out
ctl mtls set --cert-ttl 24h --renew-before 8h
```

The web console has **Networking → Workload mTLS** for cluster settings,
exceptions and the change history, and a panel on each workload. The MCP server
offers `mtls_status`, and with `--allow-writes` `restrict_mtls_callers`; it
cannot open plaintext.

**Who may change policy:** holders of the admin token or an admin API token, and
signed-in web console users (the console has no lesser role). Read-only tokens
cannot. Each change records time, actor and service.

A caller learns a destination's policy from replicated cluster state. A caller
that fails a TLS handshake fails; it never retries in plaintext. A service that
opts out still calls others with its identity.

**Existing connections.** Certificate renewal reloads HAProxy, which lets open
connections finish for up to one hour. A change to a replica's inbound policy,
or removal of a CA, restarts its proxy and cuts its connections.

## Upgrading an existing cluster

An existing cluster stays `off` until you change it.

1. Upgrade every node. mTLS commands are refused until all nodes report
   protocol 11, so a mixed cluster cannot enable it.
2. Declare ports on every workload that receives calls (`-p`). A service with no
   declared port has no virtual IP and cannot be called by name through a proxy.
3. `ctl mtls set --mode permissive --wait`. Replicas are replaced one at a time;
   each was unreachable for about 3 s from
   the same node, and **6–12 s from another node**.
   A container with an anonymous volume (a database image run without a named
   volume, say) is **not** replaced, because the new one would start with an
   empty volume. It keeps running without a proxy, and its error names the
   volumes. Copy the data, then run `nerdctl -n <namespace> rm -f <container>`;
   it is created again behind a proxy. Give it a named volume (`-v`) first so
   this does not recur. Turning mTLS off is refused the same way.
4. Set caller lists. Watch proxy logs for `authz=plaintext` and
   `authz=would-deny`, and `ctl mtls status` for `unsupported`.
5. `ctl mtls set --mode strict --wait`. It is refused while any running replica
   that could be protected has no proxy.
6. `ctl mtls set --prohibit-opt-out`. It is refused while unsupported workloads
   exist, and names them.

`ctl mtls status` reports what each node observed, separately from the
configured mode. A replica is `enforced` only when its proxy runs, the
application has no other network or published port, and the proxy has applied
the current strict configuration. A node that stops reporting, or predates this
feature, shows `not-enforced`. Status can lag a failure by a few seconds.

Enabling the mesh or upgrading the proxy image replaces proxies one at a time.

## Rollback

1. `ctl mtls set --prohibit-opt-out=false`
2. `ctl mtls set --mode permissive --wait`
3. `ctl mtls set --mode off --wait` (about 1.5 s per replica on one node)
4. Only then downgrade binaries. A node running an older binary does not know
   about proxies or the Raft commands.

Going back to `permissive` is often enough, and replaces nothing.

## What applications may need to change

- Declare listening ports.
- Call other services by name. An application that dials a literal IP, or an
  address another application advertises about itself, bypasses its own proxy
  and is refused by a `strict` receiver.
- Do not set your own DNS servers; the proxy must be the resolver.
- In `permissive` or opted-out mode, a protocol in which the server speaks first
  (SMTP, MySQL, many banners) gains 500 ms per plaintext connection while the
  proxy waits to see whether the client starts TLS.

## Unsupported or limited

- Compose stacks, including their local aliases.
- UDP. A service with UDP ports keeps resolving to real addresses.
- The built-in Go ingress (`--ingress-addr`): it has no identity, so `strict`
  services refuse it. Use `ingressd`.
- Cron jobs cannot call protected services.
- A protected application can still reach unprotected services by their real
  addresses, within what rootless networking allows. Enforcement is at the
  receiver.
- Anything already inside the RootlessKit network namespace (ingressd, the mesh
  router, or a user with that access) is trusted infrastructure: it can reach an
  application's private address.
- **External NodePort clients** have no workload certificate, so a `strict`
  service refuses them. Put them behind the ingress, or opt that service out.
- A node supports 128 protected replicas with the default `--mtls-cidr`
  (`10.231.0.0/16`), and each proxy about 500 destination names.

## Troubleshooting

| Symptom | Check |
|---|---|
| Name does not resolve inside a protected app | Without the mesh, a workload has no name until you create a service for it |
| `.svc.local` call refused or closed | Dial the service's system port (`ctl service list`), not the container port |
| Connection closes at once | `nerdctl logs <name>.mtls`: `authz=deny` names the caller |
| Ingress returns 502 | Add `ingress` to the service's callers |
| `not-enforced` | The reason column; `<data-dir>/mtls/replicas/<name>/status/status.json` |
| `name-store error ... already used` | A `nerdctl run` was killed midway. Remove `<name>.mtls` from nerdctl's name store (`~/.local/share/nerdctl/*/names/<namespace>/`) after checking no container has that ID |
| `private subnet is in use` | Another network overlaps `--mtls-cidr`; the node skips to the next subnet |

`nerdctl logs` must be given the same `--address` the node uses, or it looks in
a different data store.

Proxy log lines:

```
in identity=payments port=9000 caller="checkout" replica="80f4…" authz=allow tls=1 src=100.64.0.4
out identity=checkout destination=payments.mesh:9000 server=s0/100.64.0.3
```

`src` is metadata only. PROXY protocol toward the application is off unless the
service sets `--proxy-protocol`.

## Two-node results

Two Debian 13 VMs (4 CPUs, 4 GB each), nerdctl-full 2.3.1, RootlessKit 3.0.0,
started as a v0.7.1 cluster, with RootlessKit's source-IP preservation turned
off. These were run by hand. `scripts/test-two-node.sh` covers the mesh, caller
rules, plaintext refusal and prohibition on two VMs at RootlessKit's defaults;
it does not cover upgrades, CA rotation, failures or ingress.

| Check | Result |
|---|---|
| Upgrade one node | All calls kept working; enabling mTLS refused, naming the old node |
| Upgrade the other, then `permissive`, then `strict` | All succeeded; `strict` lost no calls |
| `.mesh` and `.svc.local` across nodes; caller list | Allowed caller succeeded; three others got nothing |
| Plaintext to mesh IP, published port, service port, from either VM | Nothing, each path first shown reachable while opted out (the published port listens on loopback only) |
| Prohibition | Opt-out and mode lowering refused |
| CA rotation under load | 0 of 132 calls failed |
| Receiving proxy killed | Failed closed; back in about 14 s |
| Node drained | All replicas moved; about 8 s outage for the sampled service |
| Ingress on one node, workload on the other | 200 when allowed, 502 when not |

One bug was found and fixed: a replica leaving a node could leave its private
key behind.

## Before using the mesh on RootlessKit

These are not specific to mTLS. They were seen on v0.7.1 or in RootlessKit:

- **Cross-node mesh traffic did not pass** with RootlessKit at its defaults,
  because WireGuard replaced each peer's address with the translated one its
  packets came from. **Fixed in v0.7.2:** the configured endpoint is now kept. A node
  whose peers cannot be reached at their `--mesh-endpoint` (behind NAT) needs
  `--mesh-roaming`.
- **Publishing ingress on one interface address** and then calling it from that
  node grew RootlessKit to 2.5 GB until it was OOM-killed. Publishing on
  `0.0.0.0` avoided it.
- **After containerd dies or restarts**, application containers can stay in
  `created` with a `hosts-store error` until removed by hand.

## Testing

```bash
go test ./...
HAPROXY_TEST_IMAGE=ingressd:linux-amd64 scripts/test-mtls.sh haproxy
make mtlsproxy-image dist/orchestrator-full dist/ctl && scripts/test-mtls.sh live
make dist/proxyd && scripts/test-two-node.sh run   # see the script for its downloads
```

## Node sizing

Measured on a Debian 13 VM with 1 vCPU, idle `busybox` workloads, one node with
the mesh and ingress. Memory is what `free` reports used, operating system
included.

| State | 2 GB VM | 1 GB VM |
|---|---|---|
| Operating system | 226 MB | 221 MB |
| Rootless containerd | 286 MB | 262 MB |
| Node with mesh and ingress | 495 MB | 464 MB |
| 5 workloads, mTLS off | 602 MB | 564 MB |
| 5 workloads, `strict` | 1,018 MB | 891 MB (76 MB left) |
| 15 workloads, `strict` | 1,815 MB (158 MB left) | did not finish |

Plan on about **90 MB per protected replica**, against about 20 MB without mTLS,
before the application's own memory. The proxy's HAProxy is about 40 MB of it;
the rest is its supervisor, a containerd shim and `nerdctl` log process for each
of the two containers. Disk: 650 MB of container tools, 87 MB for the
orchestrator, 140 MB of images; the whole system used 2.0 GB.

## Resource cost

Measured on one host: 24 cores, 30 GiB, Linux 7.3.10, rootless nerdctl 2.3.1,
containerd 2.4.3, HAProxy 3.0.32 with `nbthread 4`. Client and server were on the
same node over `.mesh`, running `scripts/mtlsperf`, 15 s per row. CPU is percent
of one core.

| Load | Strict | Proxy CPU (each) |
|---|---|---|
| Idle | — | about 0.3%, 49–55 MiB memory |
| 1 kept connection, 1 KiB round trips | 3,581/s, p50 207 µs, p99 1.1 ms | 11% |
| 32 kept connections | 64,421/s, p50 468 µs, p99 1.4 ms | 102% |
| 32 workers, new connection per request | 1,699/s, p50 16 ms, p99 37 ms | 320% |
| Bulk, 1 stream | 342 MiB/s | 19–32% |
| Bulk, 8 streams | 1,341 MiB/s | 82–129% |

Memory under load reached 80 MiB. New connections are the expensive case:
keep connections open.

Without proxies, on the same build: bulk 1,666 MiB/s (1 stream) and
12,749 MiB/s (8); new connections p50 1.2 ms at 8 workers. An earlier run
without proxies, with 24 proxy threads for its strict half, gave 19,209/s
(p50 41 µs) for one kept connection and 216,017/s (p50 140 µs) for 32. Its
new-connection figure was spoiled by the client running out of ports, so no
like-for-like baseline is given for that row. Four threads roughly halved the
CPU cost of new connections compared with 24, and halved 8-stream bulk
throughput.
