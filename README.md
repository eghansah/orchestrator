# Orchestrator

A usermode-only distributed container runtime for Linux. Every node runs the same binary; a Raft-elected leader owns the control plane while workloads run on any node. No root, no iptables, no privileged daemons — only `nerdctl` in rootless mode.

**Features**

- Schedule containers and Compose stacks across a cluster, with replicas
- CPU and memory limits, with placement that only uses nodes that have room
- Raft consensus — cluster survives leader failover automatically
- Restarts exited containers, and ones that keep failing their health check
- HAProxy-backed ingress with host/path routing, TLS termination, and HTTPS
- Internal service discovery: `api.svc.local` DNS + TCP proxy (`proxyd`)
- mTLS between all nodes, bearer-token auth for operators
- Web console on `127.0.0.1:7948` (local only unless you say otherwise)
- Deploy an app from a Compose file, with releases, health checks and rollback

## Install

On Linux x86_64 with systemd:

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get.sh | sudo bash
```

This downloads the [latest release](https://github.com/eghansah/orchestrator/releases/latest),
and nerdctl and OpenBao from their own projects, checks them, and installs for a
dedicated user. The orchestrator itself does not run as root. It is early
software: the `sudo` path has not been tested on a clean machine.

To drive a cluster from a laptop, install only the client (Linux or macOS, no
root, no runtime), then `ctl login --server HOST:PORT`:

```bash
curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get-ctl.sh | bash
```

- [Setting up a public server](docs/server-setup.md): port 443, Tailscale, HAProxy
- [Installer options and offline installs](docs/install.md)

## Companion daemons

Two lightweight sidecar processes run alongside the orchestrator on each node:

| Binary | Role |
|---|---|
| `proxyd` | TCP proxy for named services + `svc.local` DNS resolver. Reads `<data-dir>/proxy/config.json` written by the orchestrator. |
| `ingressd` | HAProxy supervisor for L7 HTTP/HTTPS ingress. Reads `<data-dir>/ingress/config.json` and drives a real HAProxy process inside a container. |

Both are file-watching daemons — the orchestrator writes their config files and they reload automatically with zero downtime.

## Build from source (single node)

```bash
# Build
go build -o bin/orchestrator ./cmd/orchestrator
go build -o bin/ctl         ./cmd/ctl
go build -o bin/proxyd      ./cmd/proxyd
go build -o bin/ingressd    ./cmd/ingressd

# Bootstrap a single-node cluster
./bin/orchestrator \
  --bootstrap \
  --data-dir ~/.local/share/orchestrator \
  --grpc-addr 0.0.0.0:7946 \
  --raft-addr 127.0.0.1:7947 \
  --ingress-addr 0.0.0.0:8080 \
  --registry-addr "" \
  --ingressd-http "" \
  --dns-addr :5353 \
  --web-addr 127.0.0.1:7948
```

On first boot it generates three secrets and saves them in the data directory
(`~/.local/share/orchestrator/`). They are not printed, so they do not end up in the system journal:

```
join-token     ← needed when adding nodes
admin-token    ← CLI / API authentication
web-password   ← browser login (username: admin)
```

Verify:

```bash
export ORCHESTRATOR_TOKEN=$(cat ~/.local/share/orchestrator/admin-token)
./bin/ctl status
```

## Multi-node cluster

With the installer, see the multi-node walkthrough in **[docs/install.md](docs/install.md)**. To set nodes up by hand, see **[docs/deploy.md](docs/deploy.md)**.

## CLI quick reference

```bash
# Workloads
ctl run   --name nginx nginx:alpine -p 80
ctl run   --name api myimage --cpus 0.5 --memory 256m
ctl stack --name myapp -f docker-compose.yml
ctl stack --update --name myapp -f docker-compose.yml   # change it in place
ctl ps
ctl rm <id>

# When something is not working
ctl inspect <name-or-id>        # why it is not running
ctl logs <name-or-id>           # what its containers printed
ctl doctor --image ghcr.io/acme/app:v1 --domain app.example.com   # prerequisites

# Nodes
ctl nodes
ctl drain --wait <node-id>   # move its workloads elsewhere
ctl undrain <node-id>        # let it take workloads again

# HTTP ingress
ctl ingress create --fqdn <workload> --port 80 --host app.example.com
ctl ingress list

# Internal services (DNS + TCP)
ctl service create --name db --fqdn <workload> --port 5432
ctl exec <workload> -- <command>          # one-off command; exits with its code
ctl service list
```

## Documentation

| Document | Contents |
|---|---|
| [docs/server-setup.md](docs/server-setup.md) | A public server: firewall, Tailscale, port 443, certificates |
| [docs/install.md](docs/install.md) | One-command and offline installs, installer options, multi-node |
| [docs/deploy.md](docs/deploy.md) | Manual cluster deployment including proxyd and ingressd |
| [docs/apps.md](docs/apps.md) | Deploying an app from a Compose file |
| [docs/agents.md](docs/agents.md) | Scripts and AI agents |
| [docs/production.md](docs/production.md) | Full flag reference, security, operations playbook, troubleshooting |

## Requirements

- Linux kernel ≥ 5.11 (cgroup v2 + user delegation)
- `nerdctl` + `containerd` in rootless mode
- `slirp4netns` or `pasta`
- `newuidmap` / `newgidmap` (`uidmap` package)
- Go 1.27.4+ (build only; the version in `go.mod`)

## Deploying an app

`ctl deploy` runs an app from a Compose file: see [docs/apps.md](docs/apps.md).

## Scripts and AI agents

Read-only tokens, `--json`, `--wait`, diagnosing failures with `ctl inspect`, `ctl logs` and `ctl doctor`, and an MCP server: see [docs/agents.md](docs/agents.md).

## License

Apache License 2.0. See [LICENSE](LICENSE).
