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
| 7 | `failed` | the workload was created but failed. It stays and is retried until removed |
| 8 | `timeout` | still not running when `--timeout` ran out |

## Waiting

`ctl run --wait` and `ctl stack --wait` return once the workload is running or has
failed. `ctl wait ID` does the same for an existing workload. `--timeout` defaults
to 5 minutes. "Running" means the containers started; there is no health check.

## Apps

`ctl deploy` and `ctl rollback` follow a release until it finishes, and exits 0 (live), 5
(cancelled), 7 (failed) or 8 (still deploying at `--timeout`). See [apps.md](apps.md).

`ctl app rm NAME` only lists what would be removed and exits 2; add `--yes` to
remove. The `remove_app` MCP tool likewise removes only with `confirm`. A write
to something an app owns is refused with exit 5.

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
| `cluster_status`, `inspect_workload`, `workload_logs`, `run_doctor`, `list_apps`, `list_releases`, `wait_for_release`, `list_services`, `list_ingress`, `list_config`, `list_cron_jobs`, `list_registries`, `wait_for_workload` | always |
| `deploy_app`, `update_stack`, `remove_app`, `detach_app`, `rollback_app`, `cancel_deploy`, `run_container`, `remove_workload`, `add_registry`, `update_registry`, `remove_registry` | with `ctl mcp --allow-writes` and the admin token |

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

The write tools cannot mount host paths, set a container command or submit a
compose stack. That limits the tools, not the token: an agent that can also run
shell commands can use the admin token directly. An agent can still run any
image, so only allow writes for one you trust.
