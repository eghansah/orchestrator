# Secrets in app files

Date: 2026-12-21. Status: built (file delivery); not released, not run against a
real cluster. User documentation: "Secrets" in [`apps.md`](apps.md).

## Goal

Let an app deployed with `ctl deploy` use credentials without writing them in its
file or its environment, which are stored in plain text.

## Approach

Reuse [per-service workload secrets](workload-secrets-design.md). An app's
workload is a container named after the app, so its secrets are that container's:
`ctl secret set --workload APP` writes them, the leader mints a login for each
start, and the node's fetcher mounts the files. The release only records names.

## Decisions

- **Syntax** is Compose's `secrets`, so the file still runs locally. The app's own
  secret is the default. `x-orchestrator.global` on a top-level entry copies a
  global secret. Values from `file:` or `environment:` are refused.
- **Files only.** [`paas-implementation-plan.md`](paas-implementation-plan.md)
  put env delivery first; files ship first because they need nothing new on the
  node, and env delivery can be added as `as: env` on the same entries.
- **Check early.** A deploy or rollback is refused if a value was never written, a
  global secret is missing, OpenBao is not ready or the name is in Deleted items.
  The check reads cluster state: the orchestrator cannot read the values.
- **Upgrade safety.** Releases that declare secrets need protocol 9 on every node.
  `ctl` and MCP also check node versions before sending them, because an older
  leader would drop the unknown field and deploy without the secrets.
- **Rollback** restores declarations, not values.
- **Lifetime.** While the app exists it keeps its secrets, including when it
  replaces its workload (one instance to several). Removing the app moves them to
  Deleted items. `ctl app detach` leaves an ordinary workload, which does the same
  when removed.
- **MCP** accepts the app's own secrets but not global ones. An agent picks the
  image, so naming a global secret would let it read any shared credential.

## Saved definitions

The app file itself is not stored. Each release holds the parsed settings (the
manifest), including secret names, and the last 20 are kept. Apps therefore do
not appear among the console's saved definitions; the console's Apps page shows
them, and can export a release as a new file.

## Not built

- File owner or mode settings. (Env delivery was built later, as
  `x-orchestrator: {env: NAME}`; see [`apps.md`](apps.md).)
- Generating values (`--generate-secret`), and sharing one generated value between
  services.
- Setting an app's secret values from the console's Apps page.
- Several services per app.

## Known gaps

- Values set for an app that is never deployed, or removed before its workload was
  created, stay under its name, and a later app of that name would get them.
- An exported bundle holds names only. Importing into a new cluster refuses the
  app until its values are set.
