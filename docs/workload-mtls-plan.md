# Workload mTLS: design and plan (working document)

> Working notes. The operator guide, and what was actually verified, is
> [workload-mtls.md](workload-mtls.md).

## Verified primitives (2026-12-26, one host, scratch namespace `mtls-spike`)

- A container alone on its own CNI bridge is unreachable from other bridges
  (`ingressPolicy: same-bridge`). It IS reachable from the RootlessKit netns, so
  containers running there (meshrouterd) are trusted infrastructure.
- A second conflist on the same bridge with `static` IPAM gives one container
  hundreds of addresses without `NET_ADMIN`. `host-local` does not know about
  those, so the app's address must be pinned with `--ip`.

## Design

- Per replica: private bridge network. App at `.2`, alone, no published ports.
  Proxy `<name>.mtls` at `.3` plus virtual IPs `.10+`, also on `bridge` and
  `mesh0`. Published ports move to the proxy. The proxy's mesh IP is reported as
  the replica's mesh IP.
- Proxy image: HAProxy plus `cmd/mtlsproxy` (DNS on `.3:53`, config rendering,
  reload, status).
- App DNS answers managed names with virtual IPs from a node-wide, stable,
  name-to-index table. HAProxy picks the backend by destination IP and port.
- Workload CA held in cluster state. Keys are generated on the node; the leader
  signs a CSR after checking the calling node is assigned the workload.
- Modes: `off` (default for existing clusters), `permissive`, `strict`.
  Callers use TLS to every proxied destination, opted out or not, so there is
  no fallback to choose.
- Unsupported, never reported enforced: Compose stacks, UDP ports, mounts of
  orchestrator/containerd state, built-in Go ingress, cron jobs as callers.
