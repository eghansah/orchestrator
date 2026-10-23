# Mesh two-node acceptance runbook

Live acceptance for [mesh-reliability-handoff.md](mesh-reliability-handoff.md).
Unit tests and the isolated userspace WireGuard test do not cover kernel TUN,
CNI forwarding, RootlessKit UDP forwarding or two physical hosts; this does.
Do not mark the mesh verified until every check below passes and its evidence
is recorded in the results table at the end.

## Prerequisites

- Two Linux hosts, `node-a` and `node-b`, rootless nerdctl, cgroup v2,
  `/dev/net/tun`, the same release `dist/orchestrator-full` and `dist/proxyd`.
- Both started with `--mesh --dns-addr <data-ip>:5353`, distinct data IPs, and
  WireGuard UDP (`--mesh-listen-port`, default 51820) reachable between them.
- The test image needs `socat`; mirror one into a reachable registry or allow
  the `apk add` below. Run all `ctl` commands against the leader.

Record before starting:

```bash
date -u +%FT%TZ
orchestrator --version; nerdctl version --format '{{.Client.Version}}'
uname -r; cat /etc/os-release | head -2
ctl nodes                                   # IDs, subnets
ctl network troubleshoot > before-<node>.txt  # on each node: MESH section
```

Expected: each node shows its own `/24`, `network: ok`, `peers: 1 configured of
1 other nodes`, `udp forward: ok`, `router … gateway: ok`, `dns: ok`. Record the
namespace (`--namespace`, default `orchestrator`) and mesh CIDR.

## Workloads

No IngressRules, Services or `-p` published ports are created.

```bash
ECHO='apk add --no-cache socat >/dev/null && (socat UDP-RECVFROM:9001,fork EXEC:cat &) && exec socat TCP-LISTEN:9000,fork,reuseaddr EXEC:cat'
ctl run --name echo --replicas 2 alpine:3.20 sh -c "$ECHO"     # echo-0, echo-1: one per node
ctl run --name client --replicas 2 alpine:3.20 sh -c 'apk add --no-cache socat bind-tools >/dev/null && sleep infinity'

cat > shop.yml <<EOF
services:
  api:
    image: alpine:3.20
    command: ["sh", "-c", "$ECHO"]
  db:
    image: alpine:3.20
    command: ["sh", "-c", "$ECHO"]
EOF
sed 's/^  api:/  web:/' shop.yml > blog.yml
ctl stack --name shop -f shop.yml
ctl stack --name blog -f blog.yml
ctl ps     # shop and blog must be on different nodes; least-loaded placement alternates.
```

If `shop` and `blog` landed on the same node, `ctl rm` the later one and
resubmit after the other node gains load. Note which node runs `echo-0`,
`client-0`, `shop` and `blog`.

## Matrix

Run each probe from a container on one node to a target on the **other** node,
then swap directions. `X` is the client container on the source node (for
example `client-0`, or `shop-api-1` for a Compose source).

```bash
probe() {  # probe <container> <name-or-ip>
  nerdctl --namespace orchestrator exec "$1" sh -c "
    getent hosts $2 || nslookup $2;
    echo tcp-$$ | socat -T3 - TCP:$2:9000;
    echo udp-$$ | socat -T3 - UDP:$2:9001"
}
```

| Source | Destination | Commands (both directions) |
|---|---|---|
| Standalone | Standalone | `probe client-0 echo-1.mesh`; `probe client-0 <echo-1 mesh IP>` |
| Standalone | Compose | `probe client-0 api.shop.mesh`; `probe client-0 api-1.shop.mesh`; direct IP |
| Compose | Standalone | `probe shop-api-1 echo-1.mesh`; direct IP |
| Compose | Compose (other stack) | `probe shop-api-1 web.blog.mesh`; `probe blog-web-1 api.shop.mesh`; direct IP |
| Any | Replica group / instances | `nslookup echo.mesh` lists both IPs exactly; `probe client-0 echo-0.mesh` and `echo-1.mesh` |

Each probe must print the resolved IP and echo back both payloads. Also check
`db.shop.mesh` answers only the db IP, `shop.mesh` and `api.mesh` are NXDOMAIN,
and `ctl network troubleshoot --target api.shop.mesh:9000` on each node reports
`OK` for `bridge+mesh0`. Capture `traffic=verified` and the peer `handshake`,
`rx`, `tx` values before and after the probes; never capture `private.key`.

## Recovery scenarios

Repeat the relevant probes after each, recording the time to convergence
(target ≤ 45 s for healthy changes; ≤ 135 s for report-loss expiry with a fresh,
non-caching resolver):

1. **Recreated target:** `nerdctl rm -f echo-1`; wait for re-placement; the
   `echo-1.mesh` answer changes to the new IP.
2. **Restarts, one at a time:** orchestrator on node-b; `nerdctl restart
   meshrouterd`; reboot node-b. Status shows router recovery (`observed` fresh,
   `gateway: ok`, `dns: ok`).
3. **Endpoint/key change:** restart node-b with a different `--mesh-endpoint`
   port (forwarded), then with a restored older `private.key` backup. `ctl nodes`
   shows the new facts with the **same** subnet; traffic resumes without
   restarting node-a.
4. **Report loss:** stop node-b's orchestrator; its records disappear from
   node-a's DNS within 135 s. (There is no node-removal command yet; when one
   exists, its peer must also disappear from node-a's status.)
5. **Network drift:** on node-a, pin the network with an unmanaged container,
   `nerdctl run -d --name pin --network mesh0 alpine sleep 1d`, then corrupt the
   route (`sed -i 's/"routes": \[.*\]/"routes": []/'` on the mesh0 conflist from
   `nerdctl network inspect --mode native mesh0`). Status reports drift and the
   blocking `pin` container; no workload is removed. `nerdctl rm -f pin`: the
   migration runs, ingressd returns, workloads are re-placed, Compose stacks are
   restored (`pending_compose` empties).
6. **Failed Compose recovery:** during a migration, make `shop` fail (for
   example temporarily point its image at an unreachable registry in
   `<data-dir>/stacks/shop/docker-compose.yml`); `pending_compose` stays `[shop]`
   across an orchestrator restart and clears once fixed.
7. **Stopped ingressd:** stop ingressd in the console, restart the orchestrator
   and trigger a migration: ingressd stays stopped; mesh probes still succeed.

Finally verify ordinary egress (`nerdctl exec client-0 wget -qO- https://example.com`),
Compose-local aliases (`nerdctl exec shop-api-1 getent hosts db`), an existing
`.svc.local` TCP Service, and ingress through each node.

## Cleanup

```bash
ctl rm <echo id> <client id> <shop id> <blog id>
nerdctl --namespace orchestrator rm -f pin 2>/dev/null
```

## Results

| Check | Node pair / direction | Timestamp | Result | Evidence |
|---|---|---|---|---|
| (fill in) | | | | |
