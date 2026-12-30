# Per-service workload secrets

Date: 2026-12-08. Status: file delivery released in v0.2.0; env delivery built
(not released). Retiring `--secret ENV=name` remains (see Build order).

## Goal

Least privilege and auditability: each service gets its own OpenBao identity
that can read only its own path, and workload secret values stop passing through
the leader and the placement RPC at start time.

**Not a goal:** hiding secrets from the orchestrator. It mints each service's
login and decides which image runs under it, so it can always reach them
indirectly. It has no *direct* read access to workload secrets, and indirect use
must be visible in OpenBao's audit log.

## Decisions

- Two kinds of secret:
  - **Workload secrets** are created in the workload definition, per service.
    The orchestrator can write them but not read them.
  - **Global secrets** are created on the Secrets page and shared. A workload
    declares the ones it needs.
- Global secrets are delivered by copying (option A): the orchestrator reads the
  value and writes it to the service's path before each start. It therefore
  keeps direct read access to global secrets, as today. Rejected: a policy per
  global secret (admin step each time), and letting every service read all of
  them.
- Secrets are delivered as files by default. A declaration may ask for an env
  var instead (see [Env delivery](#env-delivery)).
  `--secret ENV=name` is still retired.
- The leader mints a fresh `secret_id` for every start. Nothing is stored.

## Env delivery

Added 2026-12-17. Built for single containers and apps: the helper is the
secret-fetcher binary, which copies itself to tmpfs during the fetch and runs as
`envexec`. An option per declaration, for apps that cannot
read secrets from files.

- The fetcher writes files as before. A small static helper, mounted read-only
  into the app container, reads each env-marked file, sets the variable and
  execs the image's entrypoint and command (for compose, each service's).
- The values do not appear in `nerdctl inspect`, the command line, Raft or the
  placement RPC.
- Costs: child processes inherit the variables, crash reports and debug pages may
  print them, and `nerdctl exec` does not get them unless it runs the helper.
- Unverified: images that run as a non-root user, and a node reboot.

## Declaring secrets

- A definition stores secret **names** and whether each is workload or global.
  Values go straight to OpenBao: never into Raft, definitions, exports or the
  spec hash. They pass through the leader only when written.
- One service cannot declare a workload and a global secret with the same name.
- Files are `/run/secrets/<NAME>` by default, mode 0444. A declaration may give
  an absolute `target` path instead (not under `/run/secrets`): that one file is
  bind-mounted there. The directory is mounted at `/run/secrets` only when some
  secret of the service uses the default path. Custom mode is not supported.
- A definition (template) is one-to-one with its workload: same name, and
  Redeploy updates it in place. Its secrets are entered once, in the definition.

### Lifetime

- Removing a running workload that has a definition **keeps** its secrets, so it
  can be deployed again.
- Deleting a definition moves it to **Deleted items**. Its secrets and role are
  untouched and it can be restored.
- It stays there until it is deleted again from Deleted items. That schedules the
  purge **30 days** later; it can still be restored until then. The purge removes
  the definition, its secrets and its role.
- While a definition is in Deleted items its name stays reserved, so a new one
  cannot inherit its secrets. A purge waits while a workload of that name is
  still deployed.
- A workload with no definition is treated the same way: removing it moves its
  secrets and role to Deleted items.
- A global secret that a service no longer declares has its copy deleted before
  the next start, because the fetcher writes everything on the path.
- A workload without a definition that only had copies of global secrets is
  cleaned up at once: nothing in it is irreplaceable.
- A name in Deleted items refuses new submissions that declare secrets, and new
  values. A workload still deployed under it keeps restarting and can still be
  given new values.
- Replicas share their parent's secrets; removing one changes nothing.
- The cluster records the names (never values) written for each workload, since
  `orch-control` may not list those paths.
- One value can be deleted on its own (console, or `ctl secret unset`). This is
  immediate and permanent. It is refused while a deployed workload declares it,
  or while the name is in Deleted items. Removing a declaration alone does not
  stop delivery: the fetcher writes everything on the path.
- Known gap: a container and a stack with the same name share one entry,
  which moves to Deleted items only when both are gone.

## OpenBao layout

| Item | Value |
|---|---|
| Auth mount for services | `approle-workloads` (separate from the orchestrator's own `approle`) |
| Role name | the service identity |
| Service path | `<kv>/orchestrator-workloads/<identity>/<NAME>`, field `value` |
| Global secrets | `<kv>/orchestrator/<NAME>`, unchanged |
| Service policy | `orch-workload`: one templated policy, read and list on its own path |
| Orchestrator policy | `orch-control`: manage roles, mint wrapped `secret_id`s, write but not read |

An admin creates the mount and both policies with
`scripts/openbao-workload-setup.sh`. The orchestrator cannot write policies.

The service prefix is deliberately outside `orchestrator/*`, so the existing
read grant on global secrets does not cover it.

### Service identity

- Container: its name. Compose service: `<stack>.<service>`.
- Each part must match `[a-z0-9_]([a-z0-9_-]*[a-z0-9_])?`.
- AppRole role names are **case-insensitive**: `Billing` and `billing` are the
  same role. Uppercase is therefore rejected, not folded.
- Dots are reserved as the stack/service separator.
- Identities must be unique across the cluster. Deleting them as described
  under Lifetime means a reused name inherits nothing.

### Role parameters

`orch-control` pins them, so the orchestrator must send exactly these, **as
strings** (a numeric constraint never matches a JSON number):

```json
{"token_policies": ["orch-workload"], "secret_id_num_uses": "1",
 "secret_id_ttl": "300s", "token_ttl": "300s", "token_max_ttl": "300s"}
```

The `secret_id` endpoint requires response wrapping (`X-Vault-Wrap-TTL`, at
most 300s).

## Delivery

1. Leader ensures the role exists, copies the declared global secrets to the
   service path, reads `role_id` and mints a wrapped `secret_id`.
2. Both go to the target node in the placement request. They are never written
   to Raft and never part of the spec hash.
3. The agent writes them to a tmpfs credential directory and runs
   `secret-fetcher` in its own short-lived container, as container root.
4. The fetcher deletes the credential files, unwraps, logs in over TLS with
   only the OpenBao CA trusted, reads every key, writes
   `/run/secrets/<NAME>` (0444, or 0400 and owned by the declared UID/GID), revokes its token.
5. The agent starts the app with that directory mounted read-only. The app never
   sees a credential.

The agent orders these steps itself; no compose `depends_on` is involved.

A service that declares no secrets gets no identity and no fetcher run. For one
that does, the agent passes the declared names as `-require A,B`: the fetcher
still writes everything on the path, and fails naming any declared secret that
is not stored. With nothing declared and nothing stored it succeeds.

### Compose stacks

- Each declaring service gets its own identity, login and directory. Services
  that declare nothing are untouched.
- All fetches must succeed before anything is started or replaced.
- A service's directory path stays the same between placements. `compose up`
  therefore leaves healthy services alone: healing a stack fetches only for
  services that are not running. A changed stack spec replaces every declaring
  service (a label carries the spec hash).
- The file owner, if any, is per service and comes from the definition only.
- A declaring service may not mount anything else under `/run/secrets`,
  including compose's own `secrets:`.

### Rootless ownership

The output directory stays owned by container root (the orchestrator's host
user) with mode 0755. A directory owned by a subordinate UID could not be
cleaned up from the host. The host-side parent directory stays 0700.

Files are mode 0444, so an app reads them whatever user it runs as, including
one its entrypoint switches to. The cost: every process in that container can
read them. Other services cannot, as each has only its own directory mounted.
When the definition names an owner (numeric UID[:GID], as seen inside the
container), the files are chowned to it and are mode 0400.

### Failure and restart

- The fetcher retries briefly only while OpenBao is unreachable or sealed.
  Anything else fails; the reconciler retries with a new `secret_id`.
- Every re-stage needs the leader. After a node reboot, services with secrets
  wait for the leader and an unsealed OpenBao.
- Rotation is: write the new value, restage, restart. A changed global value
  reaches each service at its next restart.

## Build order

1. **Done.** Prototype the policies against OpenBao 2.7.3.
2. **Done.** `cmd/secret-fetcher` and `scripts/openbao-workload-setup.sh`,
   checked end to end against OpenBao 2.7.3 over TLS. The ownership model was
   checked with rootless nerdctl. Not yet run: the fetcher inside a container.
3. **Orchestrator integration**, in slices:
   1. **Done 2026-12-08.** The fetcher in a rootless bridge-network container
      reached OpenBao on the node's own IP over TLS, and a UID 1000 app read the
      file. A loopback address is unreachable from the container, so workload
      secrets must refuse one. Not tested: reaching OpenBao from a second node.
   2. **Done 2026-12-08.** Declaration fields (`Secrets`, `SecretOwners`),
      validation, `internal/baoclient/workload.go`. Run its real-server test with
      `BAO_BIN=/path/to/bao go test ./internal/baoclient`. Submitting declared
      secrets is refused until slice 3. The connection check exists but is not
      yet shown anywhere.
   3. **Done 2026-12-08.** Containers end to end. Checked on a single rootless
      node with a real OpenBao: a UID 1000 app read its files, a reboot was
      simulated by stopping it and wiping them, and no value or token appeared in
      `inspect` or the orchestrator log. Not tested: a real reboot, a second
      node, replicas on a live cluster.
   4. **Done 2026-12-08.** Compose stacks. Checked live: each service read only
      its own files, healing one service left the others running, and a simulated
      reboot fetched again. Redeploying a stack was checked only in unit tests
      and a bare `compose` run: the console cannot declare stack secrets yet.
   5. **Done 2026-12-08.** Lifetime: Deleted items and the 30-day purge, rename
      block, stale global copies, replicas. `ctl deleted` and `/api/deleted`.
      Checked live with the real policy, with the retention shortened to a minute
      to watch a purge. Replicas were checked on one node only.
   6. **Done 2026-12-08.** API and web console: secret fields in definitions and
      both submit forms, deleting a value, the Deleted items page, and OpenBao
      readiness on the Secrets page. Checked in headless Chrome against a real
      OpenBao: a container and a stack submitted from the forms read their files.
      Save as definition, edit and Redeploy were checked afterwards, with the fix
      that stops them dropping settings the form does not show.
   7. **Done 2026-12-08.** Installer runs the setup script (and adds it to an
      existing install given the root token), export/import, user docs. The
      installer script was checked live for both, with a stand-in `systemctl`;
      a full install from the zip was not.

   Only workloads using the new declaration use the fetcher; existing mounts and
   env refs are unchanged. The leader refuses to place on an agent that does not
   support it. The fetcher image is embedded and committed when first added.
4. **Retire** `--secret ENV=name` and plaintext placement, after services that
   use them have moved to files.
5. **Later.** Node CIDR binding; control-plane/worker split so workers hold no
   orchestrator credential; runtime access for services that need live rotation.

## Open items for step 3

- A credential lasts 300s from minting, so the agent pulls images first
  (`PrepareWorkload`).
- The connection test must also check the `orch-control` permissions and say
  when the setup script has not been run.
- Workloads submitted without a definition need the same secret fields.
- With the control-plane/worker split, the assignment cache must not persist
  the wrapped `secret_id`.
- Audit alerting: a service login with no matching placement.

## Using it

```
scripts/openbao-workload-setup.sh        # once, as an OpenBao admin
ctl secret set --workload web --name DB_PASS --value-file -
ctl secret create --name shared-key --value-file key.txt     # a global secret
ctl run --name web --workload-secret DB_PASS --global-secret shared-key IMAGE
```

For a stack, name the service in each flag:

```
ctl secret set --workload shop --service db --name PASS --value-file -
ctl stack --name shop -f compose.yml --workload-secret db:PASS \
  --global-secret db:shared-key --secret-owner db=999
```

In the console, use the **Secrets** section of a definition or submit form.
`ctl secret unset --workload web --name DB_PASS` deletes one value.

Deleted definitions and kept secrets:

```
ctl deleted list
ctl deleted restore web
ctl deleted delete web      # purged 30 days later
```

Then add the `orch-control` policy to the orchestrator's OpenBao identity. The
connection must be `https` on a non-loopback address, with its CA under Trusted
CAs. Upgrade every node before using this.
