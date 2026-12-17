# Security

## Reporting a vulnerability

Please report it privately through GitHub's "Report a vulnerability" button on
the repository's Security tab, not in a public issue.

## Trust model

Read this before deploying.

- **Administrators have shell-level access to every node.** Submitting a workload
  lets you mount host paths and run any image as the orchestrator's user. The
  admin token and every web console user have this power; there are no roles.
- **Cluster members trust each other fully.** A node that joins receives the whole
  cluster state, including TLS private keys, registry passwords and the OpenBao
  credential, and can instruct other nodes. Only join machines you control, and
  treat a compromised node as a compromised cluster.
- **State is not encrypted at rest.** Protect the data directory and any backup or
  export of it. Exports include TLS private keys and registry passwords.
- **The web console listens on localhost by default.** If you expose it with
  `--web-addr`, also use `--web-tls` or put it behind a TLS proxy.
- **Ports 7946 and 7947** are for cluster members and operators. Do not expose
  them, or the console, to the internet.

Removing a node does not take back what it already received; see "Removing a
node from the cluster" in `docs/production.md`.
