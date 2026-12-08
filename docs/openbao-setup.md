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

## Per-service workload secrets

[Workload secrets](templates-secrets-config.md) give each service its own OpenBao login. The installer zip sets this up on a new install. To add it to an install it made earlier, run the new `install.sh` on the node that runs OpenBao with `BAO_TOKEN=<root token>` set and OpenBao unsealed, then `systemctl --user restart orchestrator`.

For your own OpenBao:

1. The connection must be `https` on an address containers can reach (not localhost), with certificate verification on and its CA under **Trusted CAs**, marked for OpenBao.
2. As an OpenBao admin, run `openbao-workload-setup.sh` (in the release download) once, with `BAO_ADDR` and `BAO_TOKEN` set. Pass `--kv-mount` if your KV mount is not `secret`. It creates the `approle-workloads` auth method and the `orch-workload` and `orch-control` policies.
3. Give the orchestrator `orch-control` as well as its own policy. List every policy it should keep:

   ```
   bao write auth/approle/role/orchestrator token_policies="orchestrator,orch-control"
   ```

   With a static token, mint a new one with both policies instead.
4. Restart the orchestrator so it logs in again (otherwise the change can take up to the token's maximum lifetime).

The **Secrets** page then shows "Workload secrets can be delivered", or says what is missing. Upgrade every node before using them.

`orch-control` lets the orchestrator create, update and delete workload secrets and roles, but not read or list those secrets.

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
