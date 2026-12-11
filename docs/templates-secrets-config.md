# Secrets and Config in definitions

Workload definitions can reference two kinds of externally-stored values instead of baking them into the definition as literal text: **Secrets** (sensitive, OpenBao-backed) and **Config** (plaintext, shared, stored directly in cluster state). Both are resolved fresh into environment variables every time a definition is deployed — rotating a secret or updating a config value takes effect on the next deploy without editing the definition.

## Workload secrets

A **workload secret** is delivered as a read-only file, `/run/secrets/<NAME>`, by an OpenBao login that can read only that one service's secrets. Prefer this to secret refs: the value never appears in environment variables. It needs the one-time setup in [OpenBao setup](openbao-setup.md); the **Secrets** page says whether it is done.

There are two kinds, and one service can use both:

- **This workload's own** — you type the value in the definition or submit form. It is stored in OpenBao under the workload's name and cannot be read back.
- **Global secret** — one made on the **Secrets** page and shared. Each service that lists it gets a copy.

In the console, use **Secrets** in a definition or in either submit form. For a compose stack, name the service on each row. With `ctl`:

```bash
ctl secret set --workload web --name DB_PASS --value-file -
ctl run --name web --workload-secret DB_PASS --global-secret shared-key IMAGE

ctl secret set --workload shop --service db --name PASS --value-file -
ctl stack --name shop -f compose.yml --workload-secret db:PASS --secret-owner db=999
```

A global secret can appear under another file name. Write `[FILE=]NAME`, for
example `--global-secret DB_PASSWORD=prod-db-pass` (or `db:DB_PASSWORD=prod-db-pass`
for a stack) to get `/run/secrets/DB_PASSWORD`. In the web console, fill in
**File name**.

Things to know:

- **Names.** The workload (and compose service) name must be lowercase letters, digits, `_` or `-`.
- **File owner.** By default any user in the container can read its secret files (mode `0444`), so there is nothing to set. To restrict them to one user, give a numeric `uid[:gid]` as seen inside the container; the files are then `0400`.
- **New values** reach a service when it next starts. **Redeploy** the definition. Replicas are replaced one at a time, and the rollout stops if a replacement does not come up.
- **Removing a secret** from a definition does not delete its value, and the value is still delivered while the service has other secrets. Use **Delete stored value** (or `ctl secret unset --workload web --name DB_PASS`). This is immediate and permanent.
- **Without a definition,** removing a workload that has its own secrets moves them to Deleted items. Run `ctl deleted restore NAME` before submitting it again.
- **Renaming** a definition that has its own secrets is not allowed.
- **Export and import** carry secret names, never values. The import report lists the values you still need to set.

## Deleting a definition

Deleting a definition moves it to **Deleted items**, where its name stays reserved. Restore or remove it from **Workloads → Deleted items**, or with `ctl`:

```bash
ctl deleted list
ctl deleted restore NAME
ctl deleted delete NAME     # permanently deleted 30 days later
```

## When to use which

| | Secrets | Config |
|---|---|---|
| Use for | passwords, API keys, tokens | database hosts/ports, feature flags, anything non-sensitive |
| Stored in | OpenBao (KV v2) | Raft cluster state, plaintext |
| Value visible after creation | No — write-only | Yes — listable and editable in place |
| Requires OpenBao configured | Yes | No |

If you're unsure, ask: "would it be a problem if this value showed up in `ctl config list`?" If yes, it's a secret.

## Create the values first

Both must exist before a definition can reference them.

```bash
ctl secret create --name db-password --value 's3cr3t'
ctl config create --name db-ip --value '10.0.0.5'
ctl config create --name db-port --value '5432'
```

Or use the **Secrets** and **Config** pages in the web console.

## Reference them in a definition

On the Definitions page, open **New definition** (or **Edit** on an existing one). Below the image / compose YAML field you'll find repeatable row editors:

- **Secret env vars** — `ENV_VAR → secret name`
- **Config refs** — `ENV_VAR → config value name`

Each secret/config ref row injects one environment variable, resolved at deploy time. The **Secrets** list is different: each entry becomes a read-only file in the container (default `/run/secrets/<name>`, or the mount path you give), staged on tmpfs. Choose "Global secret" to reuse one from the Secrets page. The old *Secret mounts* field is gone from the console; existing definitions load into the Secrets list, though a custom file mode is dropped (files are 0444, or 0400 with a file owner). `ctl`'s `--secret-mount` still works.

### Container definition example

| Env var | Secret ref | Config ref |
|---|---|---|
| `DB_PASSWORD` | `db-password` | |
| `DB_HOST` | | `db-ip` |
| `DB_PORT` | | `db-port` |

Deploying this definition runs the container with:

```
DB_PASSWORD=s3cr3t
DB_HOST=10.0.0.5
DB_PORT=5432
```

### Compose stack definition example

For a stack, the same refs resolve into env vars usable via standard `${VAR}` substitution in the compose YAML — the compose file itself never contains the actual values:

```yaml
services:
  api:
    image: myregistry/billing-api:latest
    environment:
      - DATABASE_URL=postgres://user:${DB_PASSWORD}@${DB_HOST}:${DB_PORT}/billing
```

Set the same `DB_PASSWORD` / `DB_HOST` / `DB_PORT` refs on the definition as in the container example above.

## One-off stack deploys

The **Deployed** page's **Submit Compose Stack** modal has the same three row editors (Secret env vars, Config refs, Config file mounts, Secrets) for deploying a stack directly, without saving it as a definition first.

## Equivalent `ctl` commands

The same refs also work from the CLI, for one-off, deploys without a definition:

```bash
ctl run --name billing-api \
  --secret DB_PASSWORD=db-password \
  --config DB_HOST=db-ip --config DB_PORT=db-port \
  myregistry/billing-api:latest

ctl stack --name billing-stack -f docker-compose.yml \
  --secret DB_PASSWORD=db-password \
  --config DB_HOST=db-ip --config DB_PORT=db-port
```

## Notes

- Config values with no OpenBao configured at all still resolve fine — config resolution never depends on OpenBao's availability.
- Rotating `db-password` (`ctl secret create` again won't work — use the web console's Secrets page "Edit value", which overwrites the value at the existing OpenBao path) or updating `db-ip` (`ctl config update db-ip --value 10.0.0.6`) takes effect the next time the definition is deployed; it does not retroactively affect already-running containers until they're redeployed.
- `ctl export` / `ctl import` (or the web console's Export/Import page) carries `secret_refs`/`config_refs`/`secret_mounts`/`config_mounts` on definitions through as name references. Config *values* export with their real value (safe to round-trip); secret values never do — you'll need to recreate secrets with real values on the target cluster. Import validates resource structure before applying it and `--overwrite` updates existing named resources in place where supported.
