# PaaS-style app deployment

Status: proposed. Nothing here is built.

Deploy an app from a laptop with one command, served on a domain, with a
database if it needs one. The ideas come from Heroku and Railway.

## Assumptions

- One user (the cluster admin). Multiple users would need deploy tokens first.
- Images are built on the cluster's own nodes, from a Dockerfile.
- The laptop needs only `ctl` and `git`.

## Manifest

A [Compose](https://compose-spec.io) file in the application's repository,
rather than a format of our own: it is widely known and the file still runs
locally. What Compose lacks goes under the service's `x-orchestrator` key.
[`apps.md`](apps.md) says what works today; this is the aim:

```yaml
name: myshop
services:
  web:
    image: ghcr.io/me/myshop:1.2   # or: build: .
    ports: ["8080"]
    environment:
      LOG_LEVEL: info
    deploy: { replicas: 1 }        # each replica needs its own node
    x-orchestrator:
      health: /healthz
      domain: shop.example.com
      databases:
        - { name: db, type: postgres, version: "17" }
      secrets:
        - SESSION_KEY              # file at /run/secrets/SESSION_KEY (default)
        - { name: API_KEY, as: env }
```

Unsupported Compose settings are refused, never ignored. File delivery of
secrets is built ([`app-secrets-design.md`](app-secrets-design.md)). Env delivery of secrets
is opt-in per secret; see
[`workload-secrets-design.md`](workload-secrets-design.md#env-delivery-proposed).

## Model

- **App:** name, latest manifest, repository. Stored in Raft.
- **Release:** app, number, commit, image digest, manifest snapshot, status
  (`building`, `deploying`, `live`, `failed`). Stored in Raft, bounded history.

An app produces ordinary objects: a workload named after the app, a domain, an
ingress rule, and for each database a workload, volume, Service and secret.
Releases refer to images by digest, never by a movable tag. Rollback deploys an
earlier release's digest and manifest; it does not undo database migrations.

## Deploy flow

1. `ctl deploy` checks the tree is committed, pushes, and calls `Deploy` with the
   manifest and commit SHA.
2. The leader records a release.
3. A build node downloads that commit from GitHub, runs `nerdctl build` and
   `nerdctl push`, and reports the digest. Build output streams to `ctl`.
4. The leader creates missing databases, then updates the workload.
5. Once the workload is healthy, the leader creates or updates the domain and
   ingress rule and marks the release live.

## Updating a running app

Existing behaviour for two or more replicas (`reconcileReplicas`): one replica
is removed and replaced at a time, and the next waits until all are healthy.
A release that cannot start stops the rollout with the other replicas serving.

Gaps:

- "Healthy" means the container is running, not that the app answers. `health:`
  adds an HTTP check made by the node agent.
- A stalled rollout has no timeout. Add one that marks the release failed and
  redeploys the previous one.
- With one replica, the workload is removed and resubmitted, so there is
  downtime. Accepted for the first version; starting the new instance before
  stopping the old comes later.

## Building

- Needs rootless BuildKit on the build node, a new install requirement.
- Needs a persistent registry (configured under Registries). The embedded
  registry is in memory and unsuitable.
- A private repository needs a read-only GitHub token, stored in OpenBao.

## Domains

Domains, ingress rules and `ingressd` exist, and so do Let's Encrypt
certificates (HTTP-01, issued and renewed by the leader, challenge path served
by `ingressd`; see [production.md](production.md#lets-encrypt-acme-certificates)).
DNS records stay manual; a wildcard record covers all apps under one parent
domain, but a wildcard certificate needs DNS-01, which is not built.

## Databases

Postgres first: a workload with a named volume, a Service in front of it, and a
generated password in OpenBao. The app gets `DATABASE_URL_FILE`, following the
per-service secrets model (`workload-secrets-design.md`), so it depends on that
feature being released.

The data is on one node's disk. Scheduled `pg_dump` backups copied off the node
ship with the add-on. Removing an app keeps its database unless asked
explicitly.

## Build order

1. `ctl deploy` from a Compose file with an image, releases, health check, rollout
   timeout, rollback, domain wiring.
2. Building from GitHub.
3. Let's Encrypt.
4. Postgres add-on with backups.
5. Deploy tokens, then GitHub webhook auto-deploy.

## Open questions

- Which registry holds built images?
- Is one build at a time on one designated node enough?
