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
      replicas: 2        # each replica needs its own node
```

```bash
ctl deploy                 # reads compose.yaml, follows the release
ctl deploy -f other.yaml --detach
ctl app list
ctl app releases myshop
ctl app cancel myshop      # stop a deploy in progress
```

The image's tag is turned into a digest when you deploy, so each release means
one exact image. A release is `live` once its containers are running. **There is
no health check or rollback yet**: a release that has not started within five
minutes is marked `failed` and nothing is put back. The cluster keeps retrying
it until you deploy a working one. A single-instance app is briefly down while
its container is replaced; an image that cannot be pulled leaves the old
container running.

## What is supported

Exactly one service, with `image`, `environment`, one TCP port (`ports` or
`expose`), `deploy.replicas` and `restart: always`. Anything else is refused by
name, including `build`, `volumes`, `secrets`, `command` and `${VARIABLES}`.
Keys starting `x-` are ignored, except `x-orchestrator`, which is reserved for
this cluster's own settings and has none yet.

The host side of a port (`"9000:8080"`) is ignored: the cluster assigns one, so
the same file still works with `docker compose` on your machine.

## Things to know

- Environment variables are stored in plain text. Don't put credentials there.
- Nodes need their own access to a private registry (`nerdctl login`); the
  cluster does not hand out its registry credentials yet.
- The app's workload is named after the app. A deploy fails if another workload
  already has that name.
- Removing that workload (`ctl rm`) stops the app; its release history stays and
  the next deploy creates it again.
