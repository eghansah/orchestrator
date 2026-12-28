# Using the orchestrator from scripts and AI agents

## Give it as little access as it needs

The admin token is equivalent to shell access on every node. For anything that
only needs to look, create a read-only token. It is optional, never generated for
you, and **must be the same file on every node**:

```bash
openssl rand -hex 32 > ~/.local/share/orchestrator/readonly-token
chmod 600 ~/.local/share/orchestrator/readonly-token
# copy it to the other nodes, then restart each orchestrator
```

Use it with `ctl` as `ORCHESTRATOR_TOKEN`. It works on the gRPC API only, not the
web console. It can list the cluster's state, which includes workload
environment variables, compose files and config values. Keep credentials in
secrets, not in those.

## JSON output and exit codes

`ctl --json ...` prints results to stdout and errors to stderr as JSON:

```json
{"error":{"code":"rejected","message":"..."}}
```

`--json` may also follow the command, except for `run` and `cron`, where put it
first. Errors in the flags themselves are reported as plain text.

| Exit | Code | Meaning |
|---|---|---|
| 0 | | success |
| 1 | `error` | anything else |
| 2 | `usage` | bad flags or arguments |
| 3 | `auth` | token missing, wrong, or read-only |
| 4 | `not_found` | |
| 5 | `rejected` | the cluster refused; change the request |
| 6 | `retryable` | no leader, unreachable or timed out; try again |
| 7 | `failed` | the workload was created but failed (it stays and is retried until removed), a stack update failed, or `ctl doctor` found a failing check |
| 8 | `timeout` | still not running when `--timeout` ran out |

## Waiting

`ctl run --wait` and `ctl stack --wait` return once the workload is running or has
failed. `ctl wait ID` does the same for an existing workload. `--timeout` defaults
to 5 minutes. "Running" means the containers started; there is no health check.
When a workload fails, the error includes the reason the leader has for it and the
commands to look closer: `ctl inspect ID` and `ctl logs ID`.

## Finding out why something is not working

`ctl status --json` has `problems`: faults on a node that need attention, such as
a failing `ingressd`. Check it first.

None of these need SSH. Go from the cheapest to the most detailed:

| Question | Command | MCP tool | Token |
|---|---|---|---|
| Why is this workload not running? | `ctl inspect NAME_OR_ID` | `inspect_workload` | read-only is enough |
| What did its containers print? | `ctl logs NAME_OR_ID [--service S] [--tail N]` | `workload_logs` | admin |
| Is what a deployment needs in place (registry login, OpenBao, DNS, ingress, certificates)? | `ctl doctor [--image REF] [-f FILE] [--domain D] [--secrets]` | `run_doctor` | admin |

Start with `inspect`. Its `summary` field is one sentence naming the cause (a
service that exited with code 1, a failing health check, a silent node, the last
placement error), and `services` lists every service with its `state`,
`exit_code` and `health`. It never contains environment values, secrets or the
compose file. `ctl logs` returns at most 5000 lines per container; an entry's
`error` says why one could not be read (not placed yet, node unreachable, node too
old), and the others are still returned.

`ctl doctor` runs from the node you are connected to and changes nothing. Each
check in its `--json` output has `id`, `subject`, `status` (`pass`, `warn`, `fail`
or `skip`), `scope` and `next`. Read `scope` before acting: `cluster` faults can
be fixed with the commands in `next`; `external` ones (public DNS, a provider
firewall, the host HAProxy) need the person who owns that system, and the tool
says only what it saw from the node, never that it inspected a firewall. It exits
7 when any check fails, so `ctl doctor && ctl deploy ...` works in a script. Run
it again after fixing something to confirm.

## Running a command

`ctl exec WORKLOAD [--service NAME] [-i] [--timeout 1m] --json -- COMMAND ...`
prints `{"stdout","stderr","exit_code","container","node_id","truncated"}` and
exits with the command's exit code. Those codes overlap the ones above, so with
`--json` tell them apart by the output: a result has `exit_code`, a failure of
`ctl` has `error` on stderr. There is no terminal. Admin token only, and each use
is logged. There is deliberately no MCP tool for it.

## Limits and placement

Set `cpus` and `memory` on `run_container` (or `ctl run --cpus 0.5 --memory 256m`);
stacks and apps use `deploy.resources.limits` in the compose file. The amount is
reserved on one node. "no node has room for ..." (exit 5) means ask for less,
remove something or add a node; the message gives what each node has free.
`ctl nodes --json` has `memory_bytes`, `cpu_millis_reserved` and
`memory_bytes_reserved` per node, and `inspect_workload` shows a workload's limits.

## Node maintenance

`ctl drain --wait NODE` moves the node's workloads elsewhere and returns when
they run there; exit 8 names what has not moved, and `ctl inspect ID` says why.
Do the maintenance, then `ctl undrain NODE`. Over MCP: `drain_node` and
`undrain_node` (need `--allow-writes`).

## Changing a stack

`ctl stack --update --name NAME -f FILE` replaces the compose file of an existing
stack in place. Without `--update`, submitting an existing name is refused.

- The file is checked first; a refusal changes nothing (exit 5).
- It keeps the workload ID, node, secrets and volumes. Secret and config flags you
  leave out keep their current values.
- If the new definition fails to start, the previous one is started again. The
  command exits 7, and with `--json` the error object has `rolled_back: true` and the `workload_id` when that
  worked. If it did not, the message says the cluster keeps retrying the previous
  definition, so run `ctl inspect NAME`.
- Containers are recreated even when the file is unchanged. Put data in named
  volumes: anonymous volumes are kept but not reused by the new containers.

Over MCP this is `update_stack` (needs `--allow-writes`).

## Apps

`ctl deploy` and `ctl rollback` follow a release until it finishes, and exits 0 (live), 5
(cancelled), 7 (failed) or 8 (still deploying at `--timeout`). See [apps.md](apps.md).

`ctl app rm NAME` only lists what would be removed and exits 2; add `--yes` to
remove. The `remove_app` MCP tool likewise removes only with `confirm`. A write
to something an app owns is refused with exit 5.

## Workload mTLS

`ctl mtls status --json` reports the configured mode and, separately, what is
enforced for each replica: `enforced`, `permissive`, `opted-out`,
`not-enforced` or `unsupported`, with a reason. Only `enforced` means a caller
without an authorized certificate is refused.

`ctl mtls set --mode permissive --wait` and then `--mode strict --wait` enable
it; `--wait` exits 8 if replicas still do not match at `--timeout`.
`ctl mtls policy SERVICE --callers a,b` restricts who may call a service. Do not
opt a service out or lift the prohibition unless the person asked for exactly
that. MCP offers `mtls_status`, and `restrict_mtls_callers` with
`--allow-writes`. See [workload-mtls.md](workload-mtls.md).

## MCP

`ctl mcp` serves the cluster over the Model Context Protocol on stdio. For
example, with a read-only token:

```json
{
  "mcpServers": {
    "orchestrator": {
      "command": "ctl",
      "args": ["--server", "node1:7946", "mcp"],
      "env": {"ORCHESTRATOR_TOKEN": "<read-only token>"}
    }
  }
}
```

Run `ctl --server node1:7946 login` first so that `ctl` can verify the server.

| Tool | Available |
|---|---|
| `cluster_status`, `inspect_workload`, `workload_logs`, `run_doctor`, `export_app`, `list_apps`, `list_releases`, `wait_for_release`, `list_services`, `list_ingress`, `list_config`, `list_cron_jobs`, `list_registries`, `wait_for_workload` | always |
| `deploy_app`, `update_stack`, `remove_app`, `detach_app`, `rollback_app`, `cancel_deploy`, `run_container`, `remove_workload`, `drain_node`, `undrain_node`, `add_registry`, `update_registry`, `remove_registry` | with `ctl mcp --allow-writes` and the admin token |

`workload_logs` returns whatever the application printed, so it needs the admin
token: with a read-only token it is refused, and `inspect_workload` (which holds
only fields the orchestrator assembles, never environment or secret values)
still works. Call `inspect_workload` first; it usually names the failing service
and the reason without reading any logs.

The registry tools never take a password as an argument, because anything in a
tool call passes through the model and its transcript. `add_registry` and
`update_registry` take `password_file`, the path of a file on the machine running
`ctl mcp` that holds the token on its first line. Ask the person to create it, use
a token that can only read images, and delete the file afterwards. `list_registries`
shows where each password is kept but never the password.

`export_app` writes each environment value as `${NAME}`, so values do not enter a
transcript; `ctl deploy` refuses such a file until they are filled in.

`export_app`, `run_doctor` and `workload_logs` appear in the tool list for every token but are
refused with a read-only token, because they open connections or return what the
application printed.

`deploy_app` accepts `secrets` in the file, naming only the app's own secrets. A
person sets their values first with `ctl secret set --workload APP --name NAME
--value-file -`; the deploy error says which is missing. It refuses global
secrets, so that an agent choosing an image cannot read a shared credential.

The write tools cannot mount host paths, set a container command or create a
compose stack (`update_stack` only replaces the compose file of one that exists,
and cannot attach secrets). That limits the tools, not the token: an agent that can also run
shell commands can use the admin token directly. An agent can still run any
image, so only allow writes for one you trust.
