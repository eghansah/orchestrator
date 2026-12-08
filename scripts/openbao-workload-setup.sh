#!/usr/bin/env bash
# openbao-workload-setup.sh — one-time admin setup for per-service workload
# secrets (docs/workload-secrets-design.md). Safe to re-run.
#
# Needs the bao CLI, BAO_ADDR and an admin BAO_TOKEN. The orchestrator itself
# must never hold these rights: it only gets the orch-control policy.
set -euo pipefail

BAO="${BAO:-bao}"
KV_MOUNT=secret
AUTH_MOUNT=approle-workloads
while [ $# -gt 0 ]; do
	case "$1" in
	--kv-mount) KV_MOUNT="$2"; shift 2 ;;
	--auth-mount) AUTH_MOUNT="$2"; shift 2 ;;
	*) echo "unknown argument: $1" >&2; exit 1 ;;
	esac
done

accessor() {
	"$BAO" auth list -format=json |
		awk -v m="\"$AUTH_MOUNT/\":" '$1 == m {f=1} f && $1 == "\"accessor\":" {gsub(/[",]/, "", $2); print $2; exit}'
}

ACCESSOR="$(accessor)"
if [ -z "$ACCESSOR" ]; then
	"$BAO" auth enable -path="$AUTH_MOUNT" approle
	ACCESSOR="$(accessor)"
fi
[ -n "$ACCESSOR" ] || { echo "no accessor for auth mount $AUTH_MOUNT" >&2; exit 1; }
NAME="{{identity.entity.aliases.${ACCESSOR}.metadata.role_name}}"

# What a service may do: read its own path and nothing else.
"$BAO" policy write orch-workload - <<EOF
path "$KV_MOUNT/data/orchestrator-workloads/$NAME/*"    { capabilities = ["read"] }
path "$KV_MOUNT/metadata/orchestrator-workloads/$NAME/" { capabilities = ["list"] }
EOF

# What the orchestrator may do. The parameter constraints stop it creating a
# role with any other policy. Values are strings on purpose: a numeric
# constraint never matches a JSON number.
"$BAO" policy write orch-control - <<EOF
path "auth/$AUTH_MOUNT/role/+" {
  capabilities = ["create", "update", "read", "delete"]
  allowed_parameters = {
    "token_policies"     = [["orch-workload"]]
    "secret_id_num_uses" = ["1"]
    "secret_id_ttl"      = ["300s"]
    "token_ttl"          = ["300s"]
    "token_max_ttl"      = ["300s"]
  }
  required_parameters = ["token_policies", "secret_id_num_uses", "secret_id_ttl", "token_ttl", "token_max_ttl"]
}
path "auth/$AUTH_MOUNT/role/+/role-id" { capabilities = ["read"] }
path "auth/$AUTH_MOUNT/role/+/secret-id" {
  capabilities     = ["update"]
  min_wrapping_ttl = "1s"
  max_wrapping_ttl = "300s"
}
path "$KV_MOUNT/data/orchestrator-workloads/+/+"     { capabilities = ["create", "update"] }
path "$KV_MOUNT/metadata/orchestrator-workloads/+/+" { capabilities = ["delete"] }
EOF

echo "done. Add the orch-control policy to the orchestrator's own AppRole or token."
