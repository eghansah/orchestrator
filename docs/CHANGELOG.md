# Changelog

All notable changes to the Orchestrator are documented here.

---

## Unreleased

### Changed

- `ctl bao unseal` prompts for the key and shows `*` for each character. It used
  to wait without saying anything and showed the key as it was typed.

## v0.9.1 — Locally built images (2027-01-02)

### Fixed

- A container started from an image built by Docker Compose is no longer taken
  for part of a stack. It was not reported as running, and `ctl rm` left the
  container behind. A container already in that state is replaced the next time
  it is placed.
- A loaded image stored without a registry name (`app:v1`) is now found when a
  workload has secrets. The node tried to pull it and failed.

## v0.9.0 — Secrets as environment variables (2026-12-31)

**Upgrading:** upgrade every node before using secrets as environment variables.

### Added

- **Secrets as environment variables** for app files
  (`x-orchestrator: {env: VAR}` on a secret), single containers
  (`ctl run --secret-env VAR=FILE`), Compose stacks
  (`ctl stack --secret-env SERVICE:VAR=FILE`) and the web console. The value is
  set inside the container and is not in `nerdctl inspect`.

### Fixed

- **`ingressd` restarts HAProxy when it dies.** It only logged the exit, so the
  container stayed `running` while serving nothing. After 10 failed restarts in
  a row `ingressd` exits, so the container is restarted. A new config that
  HAProxy rejects no longer replaces the one being served.
- **`ctl`'s sign-in hints put `--server` before `login`.** The order they showed
  is rejected. `--server`, `--server-pin` and `--insecure-skip-verify` go before
  the command.

## v0.8.0 — Workload mTLS (2026-12-28)

**Upgrading:** upgrade every node. Workloads with named volumes whose data is in
an old nerdctl data root are not started until you move it ("nerdctl data root"
in `docs/production.md`). Before enabling mTLS, move that data and read
"Upgrading an existing cluster" in `docs/workload-mtls.md`.

### Added

- **Workload mTLS.** A proxy beside each replica carries its TCP traffic under
  mutual TLS, with a certificate per replica, caller lists, per-service opt-out
  and a cluster-wide prohibition. `ctl mtls`, a console page and MCP tools. See
  [workload-mtls.md](workload-mtls.md), including what is not yet verified.
  Compose stacks are not supported.
- **`ctl exec WORKLOAD [--service NAME] -- COMMAND`** (#80) runs a one-off
  command in a running workload, with stdin (`-i`) and the command's exit code.
  Admin tokens only, and each use is logged. Nodes must be upgraded too.

### Changed

- **A new cluster starts in `strict` mTLS mode.** An existing cluster stays `off`
  until an operator enables it.
- **The protocol version is 11.**
- **The installer warns when the host HAProxy does not send the PROXY protocol**
  that `ingressd` requires (#79). `ctl doctor` now counts `send-proxy` set on a
  `default-server` line.

### Fixed

- **`ctl service create` refuses a target that publishes no such port** (#81),
  as the web console already did, instead of reserving a port nothing listens on.
  Deploy the workload first. `ctl service list` has a `BACKEND` column
  (`backend_problem` with `--json`).
- **A container that can never start is recreated instead of retried forever**
  (#78). If recreating it could damage or hide data (processes of its earlier run
  still running, or data in anonymous volumes), it is left and the error says what
  to do. A failing `ingressd` or `meshrouterd` is listed at the top of
  `ctl status`.
- **Named volumes no longer come up empty after containerd restarts** (#77). The
  orchestrator passed nerdctl a socket path that resolved to a random directory,
  so each restart gave a new data root. Upgrading: read "nerdctl data root" in
  `docs/production.md`; workloads whose volume data is in an old root are not
  started until you move it.

## v0.7.2 — Cross-node mesh traffic passes (2026-12-26)

- Fixed: mesh traffic between nodes did not pass with rootless containerd at its
  defaults. WireGuard peers now keep their configured endpoint. **If a node's
  peers are behind NAT and cannot be reached at their `--mesh-endpoint`, start
  it with the new `--mesh-roaming`.**

---

## v0.7.1 — The installer checks addresses (2026-12-23)

- Fixed: the installer asks again when an answer to an address question is not
  an IP address or a host name that resolves, instead of saving it as one, and
  refuses a `--web-addr` or `--ingressd-*` value that is not `host:port`. A bad
  value saved by an earlier installer is ignored with a warning.
- Fixed: the node IP question no longer accepts several addresses.

---

## v0.7.0 — Listen on several addresses (2026-12-23)

- Added: `--web-addr`, `--ingressd-http` and `--ingressd-https` take a
  comma-separated list, so a node can listen on some of its interfaces instead
  of one or all. The installer's two address questions accept several choices
  (`1,3`).
- Changed: a console address that cannot be bound yet (a VPN interface that is
  still coming up) is retried instead of being given up on, and an ingress
  address the host does not have yet is added once it appears.
- Changed: a node now saves its assignments in `agent/assignments.json` under
  the data directory, so names, ports and newest revisions survive a restart.
- Known limit: publishing apps on a Tailscale address has crashed rootless
  containerd (RootlessKit 3.4.0). The installer warns. The web console is not
  affected.

**Upgrade notes:** if you restore a Raft backup, also delete
`agent/assignments.json`.

---

## v0.6.0 — Resource limits, a drain that moves workloads, and self-healing (2026-12-22)

**Read before upgrading: `ctl drain` now moves workloads.** It used to only stop
new placements. A node that is already draining starts moving its workloads as
soon as the upgraded node leads. Run `ctl undrain` on it (from the new `ctl`,
once upgraded) before then, or make sure they may move.

- Added: CPU and memory limits. `ctl run --cpus` and `--memory`, the Submit
  Container form, MCP `run_container`, and `deploy.resources.limits`, `cpus` or
  `mem_limit` in app files.
- Changed: placement reserves what a workload is limited to and no longer
  overfills a node. This includes stacks that already set limits in their
  compose file: one that fits no node is now refused.
- Changed: `ctl drain` moves a node's workloads to other nodes, one at a time.
  Workloads with volumes stay unless `--relocatable`.
- Added: `ctl undrain`, `ctl drain --wait`, an Undrain button, and the MCP tools
  `drain_node` and `undrain_node`.
- Added: a container that keeps failing its health check is restarted, with
  growing delays. This covers apps with `health` and containers labelled
  `orchestrator.health`, not stacks.
- Changed: several replicas can run on one node, after spreading across the
  nodes there are. Replicas with volumes, and stacks with `container_name` or
  host networking, still need a node each. Replicas that were waiting for a node
  are started on upgrade.
- Added: `ctl nodes` and the node pages show memory and what is reserved.
- Upgrading: upgrade every node, and `proxyd` on each (`install.sh` does both).
  An older `proxyd` sends a node's service traffic to only one replica. Limits
  need every node upgraded (cluster protocol 10).

---

## v0.5.0 — Secrets for apps, an Apps page, and PROXY protocol on by default (2026-12-21)

**Read before upgrading: ingress can stop working.** `ingressd` now requires a
PROXY protocol header. A node refuses requests once upgraded if browsers reach
`ingressd` directly, if `cloudflared` does, or if a host HAProxy has no
`send-proxy` on its `ingressd` server lines.

- Browsers or `cloudflared` connecting directly: upgrade with
  `install.sh --no-ingressd-proxy-protocol` (or run the orchestrator with
  `--ingressd-proxy-protocol=false`).
- Host HAProxy without `send-proxy`: add it to those server lines and reload,
  right after upgrading the node. Before the upgrade it would break ingress the
  other way round. Or keep plain traffic with the option above.
- Host HAProxy already using `send-proxy`: nothing to do. This release is what
  makes it work with a managed `ingressd`.

Then run `ctl doctor`, which reports a mismatch.

- Added: app files accept `secrets`. Each instance gets them as files in
  `/run/secrets`; set values with `ctl secret set --workload APP`, or copy a
  global secret with `x-orchestrator.global`. A deploy or rollback is refused at
  once if a value is missing. Needs OpenBao. Environment variable delivery is
  not supported. MCP `deploy_app` accepts an app's own secrets, not global ones.
- Added: an **Apps** page in the web console (Workloads → Apps), read-only, with
  each app's live settings and release history.
- Added: export a release as a Compose file, from that page, with
  `ctl app export NAME`, or MCP `export_app`. The file holds environment values,
  so treat it as sensitive; MCP writes `${NAME}` in their place.
- Added: `--ingressd-proxy-protocol` on the orchestrator and `install.sh`, on by
  default.
- Added: an **Apps** tab in the console's Documentation page.
- Fixed: `ctl help` lists `config`, and `--help` works on every command.
- Upgrading: upgrade every node before using app secrets (cluster protocol 9).
  `ctl app export` and the Apps page need the node you connect to upgraded.

---

## v0.4.8 — Failed stack updates say whether they were rolled back in --json (2026-12-19)

- Fixed: with `--json`, a failed `ctl stack --update` printed only an error code
  and message. The error object now also has `workload_id` and `rolled_back`, so a
  script can tell whether the previous definition is running again.
- Docs: `docs/agents.md` now explains how to find out why a deployment is not
  working (`ctl inspect`, `ctl logs`, `ctl doctor`, which token each needs and how
  to read a check's `scope`) and how to update a stack in place. The README quick
  reference, the exit-code table and the MCP notes match v0.4.7's commands.
- No node upgrade is needed for this release; it only changes `ctl`.

---

## v0.4.7 — Find out why a deployment fails, and update stacks in place (2026-12-19)

- Added: `ctl inspect WORKLOAD` says why a workload is not running: the last
  placement error and how many attempts failed, each service's state, exit code
  and health, why it was last re-placed, whether its node still reports, and an
  app's release status. A read-only token may use it. `ctl run`, `ctl stack` and
  `ctl wait` print this reason when a workload fails.
- Added: `ctl logs WORKLOAD [--service NAME] [--tail N]` reads recent container
  output from the node that runs it, without SSH. Admin token only. Secret values
  are never shown, and a placement error that quotes one has it masked.
- Added: `ctl stack --update --name NAME -f FILE` changes a running stack in
  place, keeping its workload ID, node, secrets, service endpoints and volumes.
  The new file is checked before anything stops, and a definition that fails to
  start is rolled back to the previous one. Without `--update`, an existing name
  is refused with a message that points to it.
- Added: `ctl doctor` checks registry pull access, OpenBao, container DNS,
  service backends, a host HAProxy `send-proxy` / ingressd PROXY-protocol
  mismatch and HTTP-01 reachability, each marked as a cluster fault or one
  outside it, with the commands that fix it. `--json` gives the same as data.
- Added: MCP tools `inspect_workload`, `workload_logs`, `run_doctor` and
  `update_stack`.
- Fixed: compose `ports:` in inline lists, long form and with protocols are
  validated and rewritten consistently; container-side ranges, variables and
  aliases are refused up front, naming the service and entry.
- Fixed: proxyd keeps service listeners bound when backends change, retries a
  failed bind and reports each listener in `ctl network troubleshoot`.
- Fixed: managed containers resolve `svc.local` first. Rootless nerdctl put its
  own resolver first, which answered NXDOMAIN and made Go and glibc programs stop
  there. `ctl network troubleshoot` shows the resolver order.
- Fixed: the docs used `--workload` and `--service` where the commands take
  `--fqdn`; a test now checks documented examples against the CLI.
- Upgrading: upgrade the leader and the other nodes together. `ctl logs` needs
  every node upgraded; `ctl stack --update` and `ctl inspect` need the leader.
  What `ctl inspect` shows of past errors is kept in the leader's memory and is
  empty after a leader change.

---

## v0.4.6 — The installer notices services running on deleted data (2026-12-19)

- Fixed: deleting the data directory while the services ran and then re-running
  the installer made it generate a new OpenBao CA and certificate that the
  running OpenBao never loaded, so the install failed 30 seconds later with
  `OpenBao did not come up` and many `tls: bad certificate` lines in the log.
  The installer now stops straight away, before creating anything, when OpenBao
  is running but its data directory or TLS files are missing, and says to stop it
  with `systemctl --user stop openbao` and run the installer again.
- The same check for the orchestrator: if it is running, its unit is unchanged
  and its data directory did not exist, the installer stops and says to run
  `systemctl --user stop proxyd orchestrator` first. Under `--dry-run` it only
  warns.
- A re-run on a node that is already connected to OpenBao now warns when it had
  to make a new OpenBao CA, because the orchestrator still trusts the old one
  until the new `tls/ca.crt` is added as a trusted CA for OpenBao.
- To start over on a node, stop the services first, then delete the data
  directory. Deleting it while they run leaves them holding files that are gone.

---

## v0.4.5 — Registry logins are shared with the nodes that need them (2026-12-19)

- Added: images from a private registry (such as `ghcr.io`) now pull on every
  node with one login. Add it once with `ctl registry add NAME --url URL
  --username USER --password-stdin`, so `nerdctl login` on each node is no
  longer needed. Also `ctl registry list`, `update` and `rm` (all with
  `--json`). The web console's Registries page manages the same records.
- The leader matches each image to a registry by host and sends the login with
  the placement, to the node placing that workload only, and only for
  registries its images use. The node writes it to a private file (0600, in a
  0700 directory) for one pull and deletes it. It is not kept with the workload,
  and never on a command line or in a log. Container workloads, stacks, cron
  jobs and the secret-fetcher pull are covered.
- A registry's password is now kept in OpenBao when it is configured, with only a
  path in the cluster state. Without OpenBao it stays in the cluster state as
  before, and `ctl registry add` says so. Existing registries move when you run
  `ctl registry update NAME --password-stdin`. A sealed OpenBao does not stop
  placements; the pull just goes without the login.
- A `nerdctl login` made by hand on a node still works for registries the
  cluster has no login for.
- Upgrade every node: an older node ignores the login and still needs its own
  `nerdctl login`.
- `ctl export` leaves out a password kept in OpenBao, and `ctl import` now lists
  each registry that arrived without one, under "Still to do".
- MCP: `list_registries` (read-only), and with `--allow-writes` `add_registry`,
  `update_registry` and `remove_registry`. A password is never an argument; the
  tools read it from a file on the machine running `ctl mcp`. New ControlService
  calls `ListRegistries`, `CreateRegistry`, `UpdateRegistry` and
  `DeleteRegistry`; a read-only token may call only the first.
- Not covered yet: the build node pushing to a private registry.

---

## v0.4.4 — Removing a workload removes its anonymous volumes; `--keep-volumes` (2026-12-19)

- Fixed: `ctl rm` (and removing a stack) left behind the anonymous volumes of the removed containers, which build up for images that declare a `VOLUME` such as postgres and redis. They are now deleted with the workload, and the removal waits until nerdctl no longer lists them. **Data in an anonymous volume is deleted with the workload**; named volumes, and volumes a stack declares, are never removed. `ctl rm --keep-volumes` (also `keep_volumes` on the MCP `remove_workload` tool and `?keep_volumes=true` on the console API) keeps them instead; the choice is stored with the workload so a retried teardown honours it. A volume that will not go does not fail the removal; the node's log names it. The mesh network migration, which removes containers so they can be placed again, still keeps their volumes.

---

## v0.4.3 — Standalone client download (2026-12-19)

- New: `ctl` is published on its own as `ctl-<version>-<os>-<arch>` for Linux and macOS (amd64 and arm64), and `scripts/get-ctl.sh` downloads it, checks it against `checksums.sha256` and installs it to `~/.local/bin`, with no root and no runtime. Server nodes still use `get.sh`. The macOS builds have not been run on a Mac. Windows is not packaged.

---

## v0.4.2 — Mesh range that clears Tailscale and can be changed; upgrades restart services (2026-12-19)

- Changed: a new cluster's mesh range is now `172.29.0.0/16`, not `100.64.0.0/10`, which clashed with Tailscale (containers on the mesh could not reach any Tailscale peer). Choose another with `--mesh-cidr` on the first node; the installer asks. Clusters created before stay on `100.64.0.0/10` until moved with `ctl mesh set-cidr`.
- New: `ctl mesh set-cidr RANGE [--yes] [--wait]` moves a running cluster onto another range, `ctl mesh cidr` shows it and `ctl mesh status` shows a node's mesh network; all take `--json`. Without `--yes` the command shows each node's old and new subnet and changes nothing. The leader refuses a range that overlaps its own networks, cannot hold every node, or that a node has not been upgraded to accept. Each node then recreates its WireGuard device and `mesh0` on its new subnet, and managed workloads attached to it are placed again; a node whose own networks overlap the new range keeps its old network and says why. Web API: `GET`/`POST /api/mesh/cidr`, `GET /api/mesh/status`. Not exposed over MCP yet.
- Fixed: a node given a different mesh address kept its old WireGuard device, so with the netstack backend the new address was never used until a restart.
- New: the range is checked against the host's interfaces and routes before the first mesh subnet is handed out, and the orchestrator refuses to start the mesh on an overlap, naming the networks. `orchestrator --check-mesh-cidr RANGE` runs the same check.
- Fixed: the "mesh range overlaps a network interface" system warning appeared on nodes that do not use the mesh, and ignored routes. It now shows only on mesh nodes and covers routes.
- Cluster protocol is now 8 (a new command sets the range).
- Fixed: re-running `install.sh` replaced the binaries but never restarted a running `orchestrator` or `proxyd`, so a node kept running the old version (and the old embedded `ingressd` image) until someone restarted it by hand. The installer now restarts them when their binary or unit file changed, and only if they were already running. A new `--no-restart` flag installs without restarting and prints the command to run later. On a cluster, upgrade non-leaders first and the leader last.
- The docs claimed re-runs "restart only services whose configuration changed". That was not true; it now is.

---

## v0.4.1 — Mesh network on newer nerdctl; installer asks where the console listens (2026-12-18)

- Fixed: on nerdctl 2.x the mesh network `mesh0` was never created. A missing network was reported as `no network found matching: mesh0`, which was not recognised as "missing", so `meshrouterd` failed every 5 seconds with `mesh network is not ready` and `ingressd` started without the mesh. It is now created as intended.
- New: the installer asks which interface the web console listens on (this server only, every interface, or one address). The default is the address already installed, otherwise the address other nodes reach this node on (`--data-addr`), otherwise the machine's only address, otherwise loopback. `--web-addr` skips the question, and non-interactive installs are unchanged. The HTTPS question defaults to yes when the console is reachable from the network.

---

## v0.4.0 — Sign in with `ctl login`; revocable tokens and contexts (2026-12-18)

- New: `ctl login --context NAME --user USER` signs in with the same account as the web console (including MFA), creates a named, expiring, revocable API token and saves it for that cluster. `ctl logout` revokes it. Tokens work for `ctl` and the web API, are checked on every call, and stop working when revoked, expired, or when their owner is disabled.
- New: contexts. `ctl --context NAME …`, `ORCHESTRATOR_CONTEXT`, `ctl context list|current|use|add|rm`. Commands that change a cluster name the context on stderr. A context's token is never sent to a different `--server`.
- New: `ctl token list|create|revoke`, and a **Tokens** page in the web console. Read-only tokens work with `ctl`'s read commands.
- Cluster protocol is now 7; upgrade every node before creating tokens. The shared admin token is unchanged and keeps working.
- `ctl` checks an https web console against the saved certificate pin (or a normal certificate), and refuses to send a password over plain http to another host.

---

## v0.3.0 — Let's Encrypt certificates (2026-12-18)

- New: a domain's certificate can come from Let's Encrypt (or another ACME CA) over HTTP-01 and renews itself 30 days before expiry. `ctl domain create NAME --acme --email … --accept-tos [--staging]`, `ctl domain cert NAME --acme …`, `ctl domain status NAME --wait`, `ctl domain renew NAME`, and a **Let's Encrypt** option in the web console. See `docs/production.md`.
- New: `ctl domain list|create|status|cert|renew|csr|import-cert`. Domains could only be managed in the web console before; the docs mentioned a `ctl domain` command that did not exist.
- `ingressd` answers pending ACME challenges on its HTTP listener ahead of the HTTPS redirect, so a host that already has a certificate can still renew. It needs the matching `ingressd` image.
- Cluster protocol is now 6. Turning on ACME for a domain is refused until every node has been upgraded; upgrade every node before using it. This release ships the matching `ingressd` image.
- Not included: wildcard certificates (DNS-01) and MCP tools for domains.

---

## v0.2.4 — The installer asks for the OpenBao token (2026-12-18)

- The installer asks for the OpenBao root token when OpenBao is already initialised and `BAO_TOKEN` is not set, instead of stopping with "initialised but not connected". Typing is hidden, there are three tries, and each token is checked before it is used. Without a terminal, or with `--non-interactive`, it still stops and says to set `BAO_TOKEN`.
- Fixed: running the OpenBao step again could fail at random with "path is already in use at secret/" (3 of 40 runs in a test), because the check for an existing secrets engine could miss it.
- Fixed: running the installer again after the OpenBao CA was registered failed with HTTP 409; it is now treated as already registered.
- New: "Recovering from a failed install" in `docs/install.md`, covering each place an install can stop, the root-token rerun, and a tested reset-and-reinstall procedure.

---

## v0.2.3 — Install fix for Ubuntu 24.04 and Debian 13 (2026-12-18)

- Fixed: on Ubuntu 24.04 and Debian 13 the orchestrator exited at startup (`nsenter: ... Operation not permitted` at its nerdctl probe) and restarted in a loop, so the installer failed at the OpenBao step with "connection refused" on the web console. The generated `orchestrator` and `proxyd` user units no longer set `PrivateTmp`, and neither do the sample units in `docs/`. To repair a node installed with an earlier release, delete the `PrivateTmp=yes` line from `~/.config/systemd/user/orchestrator.service` and `proxyd.service`, then `systemctl --user daemon-reload` and restart both.
- New: `make test-installer` installs the installer zip on a fresh QEMU/KVM VM (Debian 12 or 13, Ubuntu 24.04) and checks that the services come up (`scripts/vmtest/`).

---

## v0.2.2 — LDAP sign-in in the installer (2026-12-17)

- The installer can set up LDAP / Active Directory sign-in (`--ldap-*`, or asked for in a terminal) and keeps it on a re-run.
- Fixed: LDAP over StartTLS failed unless certificate checking was turned off.

---

## v0.2.1 — Node addresses and joining (2026-12-17)

- Nodes listening on `0.0.0.0` now tell others to reach them at their IP, so joining needs no `--grpc-addr` or `--raft-addr`. Clusters created earlier keep the addresses they recorded.
- Fixed: joining with the installer now asks for the admin token, which the printed join command left out. `get.sh` no longer chooses "first node" before the installer can ask.
- The installer lists the machine's addresses to choose from, for cluster traffic and for where apps are served, and keeps the latter on a re-run.

---

## v0.2.0 — Apps, workload secrets and security hardening (2026-12-17)

### Install
- `scripts/get.sh` installs from a GitHub release in one command; release tarballs now carry `prepare-host.sh` and `install-openbao.sh`.

### Apps
- `x-orchestrator.domain` serves an app on an existing domain once its release is live.
- An app owns its workload and ingress rule: direct edits and removal are refused. New: `ctl app rm` and `ctl app detach` (protocol version 5).
- Export and import include apps.

### Safer workload updates
- A slow placement no longer overwrites a newer change or brings back a removed workload, and nodes refuse out-of-date placement and removal calls. Takes effect once every node is upgraded (protocol version 2).
- **Replicas with volumes now need `relocatable` to move**, as other workloads with volumes do, and are redeployed on their own node.
- A workload with volumes that fails on a drained node which still reports is restarted there, not moved.
- Redeploying a workload with volumes, from a definition or by import with overwrite, keeps it on its node. Changes that would abandon the data are refused.

### Upgrade notes
- **The web console now listens on `127.0.0.1:7948` by default.** A node started without `--web-addr` is no longer reachable over the network. Use an SSH tunnel, or set `--web-addr 0.0.0.0:7948 --web-tls`. Re-running `install.sh` keeps the address already installed.
- **Generated tokens and passwords are no longer printed**; read them from the data directory.
- `docker push` to the built-in registry is refused.
- New secret and config names, ingress host names and path prefixes are validated.

### Security
- Built-in registry is read-only; embedded images are pulled by digest
- Nodes forward traffic only to their own workloads' ports
- Disabling, deleting or MFA-resetting a user ends their sessions; failed sign-ins are limited
- Added HTTP timeouts, request size limits and security headers
- Updated dependencies with known vulnerabilities
- Removed nodes have their certificates revoked (`ctl nodes rm`)
- Licensed under Apache-2.0

### Added
- `ctl deploy` runs an app from a Compose file, with release history, `ctl app list|releases|cancel` and matching MCP tools (see `apps.md`)
- Health checks for apps, automatic rollback of a failed release, and `ctl rollback` (protocol version 4: deploys need every node upgraded)
- A node pulls an image pinned by digest before replacing the old container
- Optional read-only token, `ctl --json` with stable exit codes, `ctl run --wait`, `ctl wait` and `ctl mcp` (see `agents.md`)

---

## v0.6.0 — Mesh networking, replicas, system services

### Added
- **WireGuard mesh overlay** — every node gets a `/24` subnet allocation; containers on the `mesh0` bridge receive stable mesh IPs regardless of which node they run on
- **`meshrouterd`** — userspace WireGuard router running inside a rootless network namespace (`--network ns:<path>`), distributed as an embedded OCI image with no host kernel module requirement
- **Replica fan-out** — `ctl run --replicas N` spreads N instances across distinct nodes; the web console shows all instances grouped under the parent workload
- **`*.mesh` DNS zone** — proxyd resolves `<workload>.mesh` to the mesh IPs of all live instances; supports multi-A for round-robin across replicas
- **System services page** — web console shows live status of `ingressd`, `meshrouterd`, and `proxyd` with per-service start/stop controls and Start All / Stop All actions
- **`MeshIP` on actual container state** — agents supplement `nerdctl ps` output with a batch `nerdctl inspect` call to extract each container's mesh IP, which flows through gRPC state sync to the leader's DNS table
- **`GroupName` on workloads** — replica instances carry a group name back to the parent workload name, enabling the DNS aggregator to return a single `*.mesh` record for all replicas

### Changed
- `EnsureMeshNetwork` now accepts an `mtu` parameter and passes `--opt com.docker.network.driver.mtu=1380` to nerdctl so the bridge MTU matches the WireGuard tunnel and avoids silent packet drops
- Reconciler now dispatches `tryFanOut` for workloads with `Replicas > 1` and places children on distinct nodes using `pickNodeExcluding`

### Fixed
- `CreateIngressResponse` proto was missing `system_port` field — referenced by both the server and `ctl ingress` but never declared; added and regenerated

---

## v0.5.0 — Networks, volumes, config reliability

### Added
- **Networks page** — browse nerdctl networks with inspect detail view
- **Volumes page** — browse named volumes with inspect detail view
- **Web UI as tracked build dependency** — `go generate` now rebuilds the frontend; the binary always contains the current UI

### Fixed
- `proxyd` config watcher used inotify on the config file directly; atomic `rename()` from the orchestrator killed the watch silently — switched to parent-directory watching
- `ingressd` had the same atomic-rename problem; switched to mtime polling (inotify cannot cross its bind mount)

---

## v0.4.0 — Pure-Go build tooling, ingressd, containerised ingress

### Added
- **`ingressd`** — HAProxy wrapper running as a rootless managed container; replaces the in-process reverse proxy
- **Built-in OCI registry** — serves embedded container images (`ingressd`, `meshrouterd`) over plain HTTP on localhost so nerdctl can pull without an external registry
- **Pure-Go image assembler** (`cmd/build-image`) — builds scratch-based OCI images from a compiled binary and optional extra directories; replaces `docker build` in release pipelines
- **`dist/` output directory** — all release binaries (orchestrator, ctl, proxyd, ingressd, meshrouterd) land in `dist/`; build tags `with_ingressd_image` and `with_meshrouterd_image` gate embedded image blobs
- **Systemd user unit files** for `ingressd` and `proxyd`
- Digest-based auto-replace for `ingressd` — if the embedded image digest differs from the running container, the container is recreated automatically

### Changed
- Routing model changed from workload-based to container FQDN + port — services reference containers by stable DNS name, not by workload ID
- `go-containerregistry/pkg/registry` replaces the hand-rolled OCI registry implementation

---

## v0.3.0 — Secrets, MFA, proxyd, templates, containers

### Added
- **Secrets management** — `ctl secret create/list/delete`; AES-256-GCM encryption at rest; `--secret ENV=name` flag on `ctl run` and compose stacks; `${ENV_VAR}` substitution backed by an injected `.env` file
- **`proxyd`** — extracted TCP proxy and DNS server into a standalone binary; serves `svc.local.` A records for all registered services; forwards unknown queries to system resolvers
- **TOTP-based MFA** — admin login flow adds a TOTP setup step on first login and verifies a 6-digit code on subsequent logins; `--web-disable-mfa` skips TOTP for development
- **Containers page** — flat list of all running containers across all nodes with live stats
- **Templates page** — save and deploy reusable workload definitions (container or compose)
- **Workflow Builder** — visual drag-and-drop compose stack editor (experimental)
- **Domain TLS management** — CSR generation and download, key regeneration with custom subject fields, PEM certificate import

### Changed
- Compose stack services are now eligible as service proxy backends (previously only single containers)

### Fixed
- Service port routing was broken when a workload had multiple port allocations
- Published ports were not shown on the workload detail page

---

## v0.2.0 — Web console, nodes, registries, domains

### Added
- **Web console** (Cloudscape Design System) with sidebar navigation, login, and session management
- **Node detail page** with CPU/memory/disk utilisation graphs
- **Workload detail page** with live actual state, phase badge, and remove action
- **Domains and HTTPS ingress** — TLS termination at the ingress layer; per-domain cert management
- **User management** — create/disable/delete local users; admin-only actions
- **LDAP authentication** — optional external auth backend configurable at startup
- **Registry management** — add private registries; browse image catalog and tags; pull credentials stored in cluster state
- **`--web-prefix` flag** — serve the console under a URL sub-path (e.g. `/console`)
- **Release Makefile** — cross-compiles static binaries for `linux/amd64` and `linux/arm64`

---

## v0.1.0 — Initial release

### Added
- **Single-binary orchestrator** — every node runs the same binary; Raft leader election via `hashicorp/raft`
- **Rootless container execution** via `nerdctl` exec wrapper; all operations go through `nerdctl` — no direct containerd or OCI runtime calls
- **Compose stacks** as first-class workloads alongside single containers
- **Scheduler** — diffs desired vs actual state; places workloads on healthy nodes via gRPC `PlaceWorkload` RPC
- **Agent** — polls `nerdctl ps` / `nerdctl compose ps` and reports actual state back to the leader
- **gRPC over mTLS** — node-to-node (`NodeService`) and ctl-to-node (`ControlService`) communication
- **Port allocator** — auto-assigns host ports from a configurable pool; manages port mappings per workload
- **`ctl` CLI** — `run`, `stack`, `remove`, `nodes`, `ps` subcommands
- **HTTP ingress proxy** — per-node reverse proxy routes incoming requests to containers by hostname
- **Service discovery** — `svc.local.` DNS via the in-process resolver (later extracted to `proxyd`)
- **Web console login** — Bearer-token auth for API routes; password login via the browser UI
