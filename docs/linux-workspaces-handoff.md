# Linux workspaces and image capture handoff

Date: 2026-10-24. Status: proposed; not implemented or live-verified.

## User workflow

Create a lightweight Linux container, connect to it, install/configure a legacy
application interactively, test it through custom ports, then create a reusable
container image from the finished filesystem.

Confirmed access preference: **browser terminal with optional SSH**. Whether the
applications need systemd or a full set of OS services is unknown. Qualify a
representative application before promising that compatibility; do not silently
turn this feature into privileged containers or virtual machines.

Proposed UI: **Workloads → Linux Workspaces**, with Create Workspace, Terminal,
SSH Connection Details, Ports, Stop/Start, and Create Image actions. Images are
ordinary OCI/container images that can later back existing standalone or Compose
workloads. “Workspace” is this product's term, not a Kubernetes resource type;
retain the established Services, Headless Services, NodePorts and Ingress names.

## Workspace creation and lifetime

- Choose a base image by reference/digest, workspace name, worker node or placement
  constraints, optional environment, data volumes and container ports. Record the
  base digest and architecture for later capture provenance.
- Run a persistent container with a suitable long-lived PID 1. Exiting a browser
  terminal must not stop it. Root inside the container remains mapped to an
  unprivileged host user through the existing rootless nerdctl runtime.
- Ordinary Linux processes are the initial profile. A minimal init can forward
  signals and reap children; it does not provide systemd compatibility. Test
  applications needing init scripts, multiple daemons or host/kernel facilities
  separately and report actual support. No host privilege expansion is implied.
- Editable workspaces have one owner node and one live instance. Their writable
  root filesystem contains the installations being prepared. Preserve it across
  terminal disconnects, Stop/Start and orchestrator restart.
- Do not use the current `RunContainer` stop/remove/recreate path to reconcile a
  workspace. Use inspect/adopt and start-existing semantics, plus durable local
  ownership. Replaying an assignment must not discard installed files.
- No automatic replica fan-out, replacement from the original image, migration
  during rebalance or network reconstruction by deleting workspace containers.
  A workspace pins its mutable rootfs to its node. Cordon retains it; Drain must
  report it as a blocker until the user captures/discards it or a supported
  transfer completes. Rebuild networking without losing the writable layer.
- Node loss is not recovery of an editable filesystem. Mark the workspace
  unavailable; describe the latest published image as a recovery point, not as
  a continuously synchronized copy. Deletion/discard names the workspace and
  explains that changes since capture will be lost; volumes have separate lifecycle.
- Add real CPU/memory limits where rootless runtime support permits. Do not label
  a requested disk size as enforced unless the snapshotter can enforce it.

## Browser terminal and optional SSH

The browser terminal is an authenticated, authorized PTY session implemented
through worker-side `nerdctl exec`, tunneled through the control plane. Support
input/output, terminal resize, exit status, disconnect and cancellation. The
control plane never runs the application's shell locally. Use argument arrays
and the managed container identity, not an assembled host shell command.

Authorize each session against its user and workspace. Bound idle sessions and
buffering, validate browser origin/session credentials, and terminate the exec
session on disconnect without killing the workspace. Audit who opened/closed a
terminal, without recording secret-bearing terminal contents by default.

SSH is opt-in. Use an SSH-capable workspace profile with a supervised sshd and
explicit authorized public keys; do not assume arbitrary distro images contain
an SSH server. No default shared passwords. Show the endpoint, username and
host-key fingerprint. Keep injected access material separate from the app image;
fresh deployments must not inherit a shared host identity or workspace access keys.

## Custom ports and discovery

- Let users declare container port/protocol and exposure: mesh-only, TCP NodePort,
  or HTTP/HTTPS Ingress. Browser terminal access requires no application NodePort.
- Mesh clients use the workspace's internal name and container port. NodePorts
  show the external TCP port and target container port explicitly, for example
  `node:40222 → workspace:22` for optional SSH.
- Allow a requested external port within the configured permitted range, or
  allocate one when omitted. Reserve/check it through the authoritative port
  allocator, including collisions across Nodes/Services. Host-bound ports obey
  the rootless >=1024 restriction; container ports may include 22/80.
- Existing NodePorts are TCP. Do not display UDP external publication as working
  until implemented and tested; direct mesh UDP is a separate capability.
- Adding a port after installation must not recreate the mutable container.
  Use a non-destructive exposure path/relay when the runtime cannot add a port
  binding to an existing container. This needs an implementation design and live
  test; editing desired port metadata alone is not sufficient.
- Reuse typed service targets for a specific workspace instance. Publish its
  currently valid endpoints without expanding it to a replica group.

## Create Image operation

1. Select repository/tag, destination registry, description and application
   startup command/entrypoint. Preview source workspace, mounted paths, platform
   and the resulting deployment command. Keep workspace hold-open commands out
   of the final application's default startup unless explicitly requested.
2. Serialize capture with source deletion, restart, migration and conflicting
   lifecycle changes. Coordinate reconciliation so a deliberate pause is not
   treated as a failed container to replace.
3. Quiesce application writes as required, then use worker-side `nerdctl commit`
   with supported pause behavior. Pausing reduces filesystem races; it does not
   make an active database transaction-consistent. Runtime capability checks
   must handle rootless pause failures without deleting the workspace.
4. Record the local immutable image result before publishing. Push to a durable
   configured registry, or offer a streamed image archive export. A completed
   local commit is not a completed registry push; expose separate statuses and
   retry publication without repeating capture unnecessarily.
5. Verify the published manifest digest/platform, then launch a fresh test
   container from that digest. Verify the application starts with the selected
   command and connects using newly supplied runtime configuration and secrets.
6. Offer Deploy Image using the existing workload/template flow. Preserve the
   source workspace until the user explicitly deletes it.

Persist operation ID, source node/container identity, capture state, output
digest and publication progress. Resume safely after process restart and reject
retries aimed at a different source container generation. Handle disk-full,
registry failures, cancellation and lost responses without orphaning a paused
source. Report cleanup failures; never announce success merely because a tag
string was allocated. Tag replacement must be explicit; record immutable digest
and provenance even when a human-readable tag is used.

## What an image contains

Capture the container's root filesystem changes and explicitly supported image
configuration. The result is not a VM snapshot: it does not capture running
process memory, a separate kernel, node networking, NodePort allocations or an
application's external services.

Mounted volume/bind data needs its own backup/export plan and is excluded from
the image workflow. Show excluded mount paths before capture. Files installed
under a mounted application directory therefore need deliberate packaging into
the image filesystem; do not silently claim they were captured.

Keep runtime secrets and workspace SSH access material in protected external
mounts where possible. Inspect image configuration and managed access paths
before publication. Do not promise automatic removal of arbitrary credentials
written manually into application files, nor assume deleting a file scrubs
secrets already present in inherited image layers. Keep credentials out of
operation logs and provenance. Document the exact sanitation mechanism that the
supported nerdctl version allows; do not invent unsupported commit flags.

The pinned nerdctl 2.3.4 documentation supports commit `--change` for CMD and
ENTRYPOINT, not the entire Docker commit directive set. Feature-detect versions
and test the selected packaging path. BuildKit-based image rebuilding can be a
later reproducibility feature; capturing shell history is not a reliable Dockerfile.

The embedded `internal/localregistry` is an in-memory bootstrap image source.
It is not durable application-image storage. Use a persistent registry reachable
from other nodes; a node-local image/tag or loopback registry address cannot by
itself make an image deployable throughout the cluster.

## Relationship to control-plane / worker roles

Keep the [single-binary role plan](control-plane-worker-handoff.md). The control
plane owns workspace desired state, placement, user authorization, capture intents
and artifact metadata. The owning worker hosts the mutable rootfs, executes PTY
sessions and commits/pushes through nerdctl. Image bytes do not go into Raft.
Workers need scoped registry credentials; pure control-plane nodes need no local
container runtime to support this workflow.

Workspaces may be implemented on today's combined nodes before role separation,
provided interfaces and persistence support both. Do not make an unsafe editable
workspace depend on completing the entire topology migration first.

## Implementation and acceptance

Primary entry points: `pkg/types`, protobuf/control/node RPCs, Raft desired-state
commands, `internal/agent`, `internal/nerdctl`, authenticated web session handling,
new workspace UI, service targeting and registry publication. Inspect existing
runtime locks and recovery behavior before adding capture/lifecycle coordination.
Append protocol/command numbers and preserve current ordinary workload behavior.

Delivery order: (1) non-destructive workspace lifetime and recovery, (2) browser
terminal, (3) non-destructive custom port access and optional SSH profile,
(4) durable image capture/publication, (5) fresh-image deployment verification.

Required tests include lifecycle replay, agent restart with retained edits, safe
Stop/Start, terminal resize/disconnect/authorization, port changes preserving the
source container, capture/pause failure recovery, interrupted push retry, excluded
mount contents and source-generation mismatch. Test durable metadata and secret
redaction with fake nerdctl and local servers, then run the following live flow:

1. Create a Linux workspace on worker A and install a representative legacy app
   using the browser terminal. Confirm optional SSH key access when enabled.
2. Reach its app through a custom NodePort and internal mesh name; add another
   port without changing container identity or losing installed files.
3. Restart the terminal session, workspace and agent separately; verify files
   remain and the workspace is not silently replaced or migrated.
4. Capture/publish an image and verify failure paths leave the source usable.
5. Pull the image onto worker B and start a clean instance with the intended
   app startup and fresh credentials. Verify the app works without worker A,
   its workspace filesystem, or accidentally inherited SSH identity.

Document the representative app's init/systemd requirements and actual outcome.
If those requirements are unsupported, report that gap rather than claiming all
legacy Linux software is compatible. Run relevant Go/race tests and frontend
build; keep live runtime and architecture coverage explicit.

References:

- [nerdctl 2.3.4 command reference](https://github.com/containerd/nerdctl/blob/v2.3.4/docs/command-reference.md)
  for exec, commit, push and save capabilities.
- [Container commit behavior](https://docs.docker.com/reference/cli/docker/container/commit/)
  for filesystem capture, mounted-volume exclusion and pause limitations; verify
  nerdctl behavior rather than assuming every Docker flag is implemented.
