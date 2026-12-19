# OpenBao setup

Secrets are stored in OpenBao (Vault-compatible) as KV v2 values. The orchestrator is a pure client of an existing OpenBao instance — it never calls OpenBao's `sys/mounts` or `sys/auth` APIs, so a few things must be created manually before you configure the connection on this page.

## Where orchestrator secrets live

Every secret the orchestrator creates is written to `<mount>/data/orchestrator/<secret_name>` (and `<mount>/metadata/orchestrator/<secret_name>` for KV v2 metadata), where `<mount>` is whatever you set as the KV mount below — it defaults to `secret` if left blank. The `orchestrator/` prefix is fixed; every secret this cluster creates lands under that one subtree, no matter what mount you point it at.

## 1. Enable the KV v2 secrets engine

In OpenBao's dev mode, `secret/` is already enabled as a KV v2 engine. In a real deployment it usually isn't, so enable one at whatever mount path you plan to use:

```
bao secrets enable -path=secret -version=2 kv
```

## 2. Choose an auth method: AppRole (recommended) or static token

### AppRole

```
bao auth enable approle

bao policy write orchestrator - <<EOF
path "secret/data/orchestrator/*"     { capabilities = ["create", "read", "update"] }
path "secret/metadata/orchestrator/*" { capabilities = ["delete"] }
EOF

bao write auth/approle/role/orchestrator token_policies="orchestrator" secret_id_ttl=0 token_ttl=1h token_max_ttl=4h

bao read auth/approle/role/orchestrator/role-id
bao write -f auth/approle/role/orchestrator/secret-id
```

Enter the resulting `role_id` and `secret_id` (plus the address, mount, and auth mount if not the default `approle`) in the connection form. The orchestrator logs in and renews its token automatically — only the current cluster leader ever performs a login.

### Static token (legacy)

Alternatively, mint a token scoped to the same policy shown above and paste it directly into the connection form's Token field. This still works and requires no other setup, but the token is long-lived and doesn't rotate on its own.

## 3. Policy requirements

Whichever auth method you use, the identity must be able to:

- `create`, `update`, `read` on `<mount>/data/orchestrator/*`
- `delete` on `<mount>/metadata/orchestrator/*`

"Save & test" on the connection form checks exactly these capabilities before the config is persisted, so a missing policy grant fails immediately here rather than silently later when a secret is created or placed.

## Starting over on a node

Stop the services before deleting the data directory:

```bash
systemctl --user stop proxyd orchestrator openbao
```

Deleting it while they run leaves them holding files that are gone, and the
installer then stops with a message saying so. A fresh OpenBao has new unseal
keys and a new root token, so the old ones no longer work. Containers from the
old cluster stay in nerdctl until you remove them.

## TLS and the CA certificate

When OpenBao serves HTTPS with a certificate from a private CA (the installer creates one), clients do not trust it by default. The CA certificate is how a client verifies that the server answering at your OpenBao address really is your OpenBao, and not something posing as it to capture credentials or hand out false secrets.

You do not generate this CA for the orchestrator. Register the one that signed OpenBao's server certificate:

1. Open **Trusted CAs** and choose **Add trusted CA**.
2. Paste the CA certificate in PEM format. For an installer-made OpenBao it is `<data-dir>/openbao/tls/ca.crt`. Add only the certificate, never `ca.key`.
3. Tick **Apply to OpenBao connection**.

Trusted CAs are stored in the cluster, so this is done once, not per node.

[Workload secrets](templates-secrets-config.md) require it. A short-lived `secret-fetcher` container logs in to OpenBao for each service, and it cannot see the host's trust store: it trusts only the CAs marked for OpenBao. For the same reason "skip TLS verification" is not accepted, even if the connection shows as connected with it.

Once a CA is marked for OpenBao, the orchestrator trusts **only** the marked CAs for this connection, not the host's system store. This applies to a publicly issued certificate too: register its issuer's root.

| Problem | What the Secrets page shows |
|---|---|
| Wrong CA | Unreachable, `x509: certificate signed by unknown authority` |
| Certificate does not cover the address | Unreachable, `x509: certificate is valid for ..., not ...` |
| No unexpired CA marked for OpenBao | Workload secrets are not set up: OpenBao's CA certificate is needed |

These checks run from the orchestrator on the host. They do not prove that containers can reach the address, so deploy one test service with a secret to confirm that.

To replace the CA, add the new one before changing OpenBao's server certificate, then delete the old one. All marked CAs are trusted together.

### Services that use different CAs

The CA marked **Apply to OpenBao connection** is only about OpenBao's own certificate. Every service fetches its secrets from the same OpenBao, so one CA covers all of them, whatever certificates the services themselves use.

Trusted CAs are not installed into your service containers. If a service calls another endpoint signed by a private CA, give it that CA yourself: build it into the image, or mount it into the container and point the application at it. This includes a service that calls OpenBao directly. A service that serves HTTPS with its own certificate needs nothing here; its clients need to trust its issuer.

**Apply to registries** is separate: it controls which CAs are used to verify image registries.

## Per-service workload secrets

[Workload secrets](templates-secrets-config.md) give each service its own OpenBao login, which can read that service's secrets and nothing else. This page covers the one-time OpenBao setup; the linked page covers declaring and setting the secrets.

How a start works: the orchestrator creates an AppRole for the service under `approle-workloads` and issues a single-use, response-wrapped secret ID. The `secret-fetcher` container uses it to log in and read the service's secrets from `<mount>/data/orchestrator-workloads/`. The orchestrator can write and delete these secrets but cannot read them back.

### Installer-made OpenBao

A new install sets this up. To add it to an earlier install, run the new `install.sh` on the node that runs OpenBao with `BAO_TOKEN=<root token>` set and OpenBao unsealed, then `systemctl --user restart orchestrator`.

### Your own OpenBao

1. The connection must use `https` on an address containers can reach (not localhost), with certificate verification on and its CA registered as described under **TLS and the CA certificate** above.
2. As an OpenBao admin, run `openbao-workload-setup.sh` (in the release download) once, with `BAO_ADDR` and `BAO_TOKEN` set (and `BAO_CACERT` for a private CA). Pass `--kv-mount` if your KV mount is not `secret`. It is safe to re-run. It creates the `approle-workloads` auth method and two policies:
   - `orch-workload`: what a service may do, which is read its own secrets.
   - `orch-control`: what the orchestrator may do, which is manage those roles and write and delete those secrets.
3. Give the orchestrator `orch-control` as well as its own policy. The command replaces the list, so name every policy it should keep:

   ```
   bao write auth/approle/role/orchestrator token_policies="orchestrator,orch-control"
   ```

   With a static token, create a new one with both policies instead.
4. Restart the orchestrator so it logs in again. Otherwise the change can take up to the token's maximum lifetime.

The **Secrets** page then shows "Workload secrets can be delivered", or says what is missing. Upgrade every node before using them.

The admin token is needed only for this setup. Do not give it to the orchestrator.

## Individual secrets

Nothing about individual secret values needs manual setup in OpenBao — once the mount and auth are in place, use "Create secret" on this page (or `ctl secret create`) to write values.

## Managed ingress certificates

Orchestrator can request and renew domain certificates from a separate OpenBao PKI secrets engine. Configure an intermediate CA and a role that permits only the DNS names you intend to serve. The offline root CA signs the intermediate; clients must trust that root CA. See the [OpenBao intermediate CA setup](https://openbao.org/docs/secrets/pki/quick-start-intermediate-ca/).

For a PKI mount named `pki` and a role named `ingress-domains`, add this capability to the AppRole or token policy used by orchestrator:

```hcl
path "pki/sign/ingress-domains" { capabilities = ["update"] }
```

Set the role's `allowed_domains`, `allow_subdomains`, `max_ttl`, and wildcard policy narrowly. The orchestrator uses `pki/sign/<role>` to sign a locally generated CSR; the domain private key is not sent to OpenBao. The returned leaf and CA chain are validated and stored with the domain in Raft, then ingressd deploys them through its normal HAProxy reload. This follows the existing domain-key storage model: Raft members and configured ingress nodes can access the leaf private key.

In the admin console, choose **Issue and renew with OpenBao** when creating a domain, or open an existing domain and select **OpenBao**. Enter the PKI mount, role, and requested lifetime (1 hour to 90 days). The leader checks managed certificates every five minutes and replaces them before expiry. **Renew now** requests a replacement immediately. If OpenBao is unavailable, the last certificate remains in service and renewal is retried; check orchestrator logs and the domain expiry in the console.
