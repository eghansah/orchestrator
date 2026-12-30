# Deploying an app

`ctl deploy` runs an app described in a [Compose](https://compose-spec.io) file:

```yaml
name: myshop
services:
  web:
    image: ghcr.io/me/myshop:1.2
    ports: ["8080"]
    environment:
      LOG_LEVEL: info
    deploy:
      replicas: 2        # spread across nodes
    x-orchestrator:
      health: /healthz   # optional
      domain: shop.example.com   # optional
```

```bash
ctl deploy                 # reads compose.yaml, follows the release
ctl deploy -f other.yaml --detach
ctl app list
ctl app releases myshop
ctl app export myshop      # the live release as a Compose file
ctl app cancel myshop      # stop a deploy in progress
ctl rollback myshop        # return to the previous good release
ctl rollback myshop --to 3
ctl app rm myshop          # list what would be removed
ctl app rm myshop --yes    # remove it
ctl app detach myshop      # keep it running, stop managing it
```

The image's tag is turned into a digest when you deploy, so each release means
one exact image.

## When a release counts as live

- **With `x-orchestrator.health`:** each instance's node sends `GET` to that path,
  every 15 seconds, on the app's port. A 2xx or 3xx answer three times running
  is healthy, so expect about 45 seconds. Redirects are not followed.
- **Without it:** every instance has stayed running for 30 seconds. That catches
  an app that exits at once, not one that runs but answers nothing.

The health check decides whether a release goes live. Afterwards, an instance
that keeps failing it is restarted (see Unhealthy instances).

## When a release fails

A release fails if a node cannot start it, or if it is not live within five
minutes. **The last live release is then restored automatically**, as a new
release. If that one fails too, nothing more is tried. A first deploy has nothing
to restore: the cluster keeps retrying it until you deploy a working one.

If the only instances not yet up are on nodes that have stopped reporting, the
release stays open instead, since nothing is known about them. Cancel it if you
do not want to wait.

With two or more replicas, a broken release replaces one replica and stops, so the
others keep serving. A single-instance app is briefly down while its container is
replaced, and down until the rollback if the new one does not work. An image that
cannot be pulled leaves the old container running until then.

A rollback restores the image and the app file's settings, including its
environment variables. Cancelling a deploy restores nothing; run `ctl rollback`
for that.

## Domains

Add the domain in the web console first, with its certificate: imported or
issued by OpenBao. `ctl deploy` does not create domains or certificates. The app
needs a port, and the name must match the domain's exactly (no wildcards).

The app's ingress rule is created when the release goes live, so nothing is
exposed before the app is up. A deploy is refused if the domain is missing,
disabled, or already serving another target on `/`. Other rules may still use
paths under it, such as `/api`.

Changing the app's port interrupts the domain until the new release is live,
because the rule keeps the old port until then. Removing the `domain` line
removes the rule on the next release.

## Seeing and exporting apps

The web console lists apps under **Workloads → Apps**: the live release's
settings, secret names and release history. It is read-only; to change an app,
deploy its file again.

`ctl app export NAME [--release N] [--output FILE]`, or **Export Compose file**
in the console, writes a release as an app file, with the image pinned to its
digest. It is generated from what was recorded, so comments and ignored settings
are not there. It includes environment values, so treat it as sensitive; secret
values are never included.

## Secrets

An app file names the secrets its service needs; each instance gets them as
files in `/run/secrets`. Values never go in the file. This needs OpenBao (see
"Per-service workload secrets" in `production.md`) and every node upgraded.

```yaml
name: myshop
services:
  web:
    image: ghcr.io/me/myshop:1.2
    secrets:
      - SESSION_KEY                  # /run/secrets/SESSION_KEY
      - DB_PASSWORD                  # a global secret, see below
    environment:
      DB_PASSWORD_FILE: /run/secrets/DB_PASSWORD
secrets:
  SESSION_KEY:
    external: true                   # optional; docker compose wants it
  DB_PASSWORD:
    external: true
    x-orchestrator:
      global: shop-db-password       # copy this global secret
```

Set the app's own secrets before the first deploy, under the app's name:

```bash
ctl secret set --workload myshop --name SESSION_KEY --value-file -
ctl deploy
```

- A deploy or rollback is refused at once if a secret has no value.
- To change a value, set it and run `ctl deploy` again; setting it alone does not
  restart the app.
- A rollback restores which secrets a release used, not their old values.
- To mount a secret elsewhere, use
  `{source: tls.key, target: /etc/app/tls.key}`.
- Removing a name from the file does not delete its value, and while the app
  still declares other secrets it is still delivered. Delete it with
  `ctl secret unset --workload myshop --name NAME`.
- `ctl app rm` moves the app's own secrets to Deleted items.

### As an environment variable

For an image that cannot read a file:

```yaml
    secrets:
      - source: DB_PASSWORD
        x-orchestrator:
          env: POSTGRES_PWD    # also set this variable to the value
```

The file is still mounted at `/run/secrets/DB_PASSWORD`. A small helper starts
as the container's entrypoint, sets the variable from that file and then runs the
image's own command, so the value is not in `nerdctl inspect` or the command
line. Note that:

- Child processes inherit the variable, and crash reports or debug pages may
  print it. Prefer a file where the app can read one.
- `ctl exec` and `nerdctl exec` sessions do not have the variable.
- The value is used byte for byte, including a trailing newline.
- The image must name an `ENTRYPOINT` or `CMD`.
- `docker compose` ignores the setting and provides only the file.
- Every node must be upgraded first. Compose stacks use `ctl stack --secret-env`;
  see "Workload secrets" in [production.md](production.md).

## What an app owns

Its workload and its ingress rule. The console, `ctl rm` and import refuse to
change or remove them, or to delete, rename or disable a domain the app is
served on. Domains, certificates and global secrets are never owned or removed by
an app.

- `ctl app rm` removes the rule, then the workload, then the release history.
  It continues on its own if a node is unreachable.
- `ctl app detach` leaves everything running as ordinary objects. To deploy
  under that name again, remove them first.

An exported bundle holds each app's live release, and importing it deploys the
app again. Release history is not exported.

## Unhealthy instances

After a release is live, an instance whose health check fails three times in a
row is restarted in place. It has two minutes after each start before this
happens again, and repeated restarts are spaced further apart, up to 30 minutes.
`ctl inspect` shows why it was restarted. While a deploy is in progress, the
release's own health rules apply instead.

## What is supported

Exactly one service, with `image`, `environment`, one TCP port (`ports` or
`expose`), `deploy.replicas`, `secrets`, `restart: always`, and limits
(`deploy.resources.limits`, or `cpus` and `mem_limit`). Anything else is
refused by name, including `build`, `volumes`, `command` and `${VARIABLES}`.
Keys starting `x-` are ignored, except `x-orchestrator`, which holds this
cluster's own settings. It accepts `health` and `domain`, which both need a port.

The host side of a port (`"9000:8080"`) is ignored: the cluster assigns one, so
the same file still works with `docker compose` on your machine.

## Things to know

- Environment variables are stored in plain text. Don't put credentials there; use `secrets`.
- For a private registry, add its login once with `ctl registry add`; every node
  then uses it to pull. See "Private registries" in `production.md`.
- The app's workload is named after the app. A deploy fails if another workload
  already has that name.
- To stop an app use `ctl app rm`; `ctl rm` refuses its workload.
