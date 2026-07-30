# Log Forwarding Design

> A plain-language design for shipping container logs somewhere central —
> Grafana/Loki, a syslog server, or a generic webhook — as they're produced.
> Scope: **live forwarding only.** Long-term archival (e.g. rotating flat
> files periodically copied to something like SharePoint) is a deliberately
> separate future problem — see "What we're not doing."

## The problem, in one picture

Today, logs are a dead end for anything centralized:

```
  ctl / web UI  ──►  GET /api/containers/{name}/logs  ──►  nerdctl logs --tail N
                      (this node's agent, one-shot)          (this node only)
```

`Client.ContainerLogs` (`internal/nerdctl/client.go`) runs `nerdctl logs
--tail N` and returns a snapshot. It only ever reads the *local* node's own
containers, there's no streaming, and there's nothing to point a central log
system at. If a workload gets rescheduled to another node, its earlier logs
are gone from view entirely.

What we want instead: whichever node a container is running on, its log lines
flow out continuously to a destination the user configured once for the
cluster.

```
  Node A                              Node B
 ┌───────────────────┐              ┌───────────────────┐
 │ container web      │             │ container worker   │
 │   │ nerdctl logs -f │             │   │ nerdctl logs -f │
 │   ▼                 │             │   ▼                 │
 │ forwarder ──────────┼──┐       ┌──┼── forwarder          │
 └───────────────────┘  │       │  └───────────────────┘
                          ▼       ▼
                    ┌──────────────────┐
                    │   destination     │   syslog server / webhook / Loki
                    └──────────────────┘
```

## How it works

**Mechanism**: the agent spawns `nerdctl logs -f` as a long-lived subprocess
per container that has forwarding enabled, and streams its stdout line by
line to the configured destination. This follows the same convention as the
rest of the nerdctl wrapper — exec-based, not parsing container runtime
internals or json-file log paths directly. It also sidesteps a trap this
project already hit once: relying on inotify to watch log files doesn't work
across the rootlesskit netns/mount boundary (see the ingressd config-watch
fix) — `nerdctl logs -f` avoids the problem entirely by staying in the
supported CLI surface.

**Where forwarding runs**: on whichever node the container actually is —
agent-local, matching "actual state is eventually consistent, agents push
it." If a workload is rescheduled to a different node, that node's agent
just starts its own `nerdctl logs -f`; there's no handoff to coordinate,
which is why this doesn't need Raft-level claims the way
[crond firings](crond-design.md) do.

**Where configuration lives**: two pieces of desired state, both Raft-
replicated so every node agrees regardless of who's currently leader:

- **Cluster-wide destination(s)** — set once via `ctl log-forward set
  <sink-config>`, same pattern as `ConfigValue`/OpenBao cluster config.
- **Per-workload opt-in** — a flag on `ContainerSpec`/`ComposeStackSpec`
  (e.g. `ForwardLogs bool`, defaulting off), so forwarding isn't ship-it-all
  by default.

## Reliability stance: best-effort, on purpose

This is a deliberate contrast with crond's exactly-once firing guarantee.
Log forwarding must **never** block or slow down the container it's attached
to:

- Buffer a small, bounded number of lines in memory; drop oldest-first under
  backpressure rather than apply backpressure to the container.
- If the destination is unreachable, retry the connection with backoff; keep
  tailing regardless (drop lines you can't send rather than stall the
  subprocess pipe).
- If `nerdctl logs -f` itself exits (container restart, agent restart),
  just restart it — small gaps or the odd duplicated line on restart are an
  acceptable cost for keeping the container's own execution completely
  unaffected.

## Sink types

Three sinks cover the realistic destinations without the orchestrator having
to know about any specific vendor beyond Loki (chosen because it's the
default backend behind Grafana, which is what prompted this):

| Sink | Wire format | Fits |
|---|---|---|
| `syslog` | RFC 5424 over UDP/TCP | rsyslog, Promtail/Alloy syslog input, most existing "central logging" setups |
| `webhook` | JSON lines over HTTP POST | anything with a generic HTTP ingest — Elastic Bulk-style receivers, custom collectors |
| `loki` | Loki's native push API (`POST /loki/api/v1/push`) | direct-to-Grafana path with no extra agent (Promtail/Alloy) required |

`loki` exists as its own sink type rather than making users stand up
Promtail/Alloy just to receive syslog and re-push into Loki — it's the
single most common target this is being built for, so it gets a direct path.

Each forwarding-enabled workload's log lines get tagged with workload
name/node/container ID as labels (`loki`) or structured fields (`syslog`
APP-NAME, `webhook` JSON fields) so the destination can filter per-workload
without the orchestrator needing its own query layer.

## What we're not doing (this round)

- **No log storage in the orchestrator.** This ships logs out; it doesn't
  retain, index, or make them queryable itself. That's what the destination
  (Loki, etc.) is for.
- **No archival path.** Rotating flat files per workload/day and shipping
  them to something like SharePoint for long-term retention is a different
  problem with a different reliability bar (archival wants completeness;
  live forwarding explicitly does not) — tracked separately in
  `docs/roadmap.md`, not designed here.
- **No historical backfill.** Forwarding starts from "now" when enabled;
  it doesn't retroactively ship a container's existing log history.

## The pieces we'll build

| Piece | What it does | Where it lives |
|---|---|---|
| `ForwardLogs` flag | per-workload opt-in | `ContainerSpec`/`ComposeStackSpec`, Raft desired state |
| Destination config | sink type + address, cluster-wide | Raft desired state, alongside `ConfigValue` |
| Forwarder | spawns/manages `nerdctl logs -f`, ships lines, reconnects | node agent, new `internal/logforward` package |
| Sink encoders | syslog / webhook / loki wire formats | `internal/logforward` |
| `ctl log-forward set/status` | configure + check forwarder health | `cmd/ctl` |

## Rollout

1. `ForwardLogs` field + destination config type, Raft plumbing, `ctl
   log-forward set`.
2. Forwarder subsystem: spawn `nerdctl logs -f`, in-memory bounded buffer,
   reconnect-on-exit.
3. `syslog` sink (simplest wire format, broadest compatibility) first, then
   `webhook`, then `loki`.
4. `ctl log-forward status` — is the forwarder attached/healthy per workload,
   surfaced the same way other per-node agent state is reported today.

## In one sentence

Tail `nerdctl logs -f` per forwarding-enabled container on whichever node
it's running on, and ship the lines best-effort to a cluster-configured
syslog/webhook/Loki destination — live visibility now, with archival treated
as a separate, later problem with its own reliability requirements.
