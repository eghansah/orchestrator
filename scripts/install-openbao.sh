#!/usr/bin/env bash
# install-openbao.sh — installs a single-node OpenBao as a systemd --user
# service and connects the orchestrator to it. Called by install.sh on the
# bootstrap node; safe to re-run. Unseal keys and the root token are printed
# once and never written to disk. OpenBao must be unsealed after every restart.
# To add per-service workload secrets to an install that predates them, re-run
# with BAO_TOKEN=<root token> while OpenBao is unsealed. If OpenBao is already
# initialised and BAO_TOKEN is not set, a terminal run asks for the token.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
log()  { printf '[install-openbao] %s\n' "$*"; }
fail() { printf '[install-openbao][FAIL] %s\n' "$*" >&2; exit 1; }

DATA_DIR="${HOME}/.local/share/orchestrator"
ADDR="" # advertised and listen IP
PORT=8200
CLUSTER_PORT=8201
WEB_HOST=127.0.0.1
WEB_PORT=7948
WEB_SCHEME=http
PROMPT=true
while [ $# -gt 0 ]; do
	case "$1" in
	--data-dir) DATA_DIR="$2"; shift 2 ;;
	--addr) ADDR="$2"; shift 2 ;;
	--port) PORT="$2"; shift 2 ;;
	--cluster-port) CLUSTER_PORT="$2"; shift 2 ;;
	--web-host) WEB_HOST="$2"; shift 2 ;;
	--web-port) WEB_PORT="$2"; shift 2 ;;
	--web-tls) WEB_SCHEME=https; shift ;;
	--no-prompt) PROMPT=false; shift ;;
	*) fail "unknown argument: $1" ;;
	esac
done

[ "$(id -u)" -ne 0 ] || fail "must not be run as root"
for c in openssl curl tar systemctl awk; do
	command -v "$c" >/dev/null 2>&1 || fail "required command '$c' not found on PATH"
done
[ -n "$ADDR" ] || ADDR="$(hostname -I 2>/dev/null | awk '{print $1}')"
[ -n "$ADDR" ] || fail "could not detect this node's IP; pass --openbao-addr to install.sh"

BUNDLE="$(find "$SCRIPT_DIR" -maxdepth 1 -name 'openbao-linux-*.tar.gz' | head -1)"
[ -n "$BUNDLE" ] || fail "no openbao-linux-*.tar.gz next to this script"
WORKLOAD_SETUP="$SCRIPT_DIR/openbao-workload-setup.sh"
[ -f "$WORKLOAD_SETUP" ] || fail "openbao-workload-setup.sh is missing from $SCRIPT_DIR"

BAO="$HOME/.local/bin/bao"
BAO_DIR="$DATA_DIR/openbao"
TLS_DIR="$BAO_DIR/tls"
CONNECTED="$BAO_DIR/.connected"
WORKLOADS_ENABLED="$BAO_DIR/.workload-secrets"
umask 077

# openbao_running: succeeds while the OpenBao service is active.
openbao_running() { systemctl --user is-active --quiet openbao.service 2>/dev/null; }

# check_openbao_in_step DATA_EXISTED TLS_EXISTED: stops the install when a
# running OpenBao no longer matches the files on disk. That happens when the
# data directory is deleted while OpenBao runs: the process keeps its old data
# and certificate in memory, enable --now leaves it alone, and a new CA made
# now would never be loaded, so the health check fails 30 seconds later with
# "bad certificate". Say so now instead.
check_openbao_in_step() {
	openbao_running || return 0
	if [ "$1" != true ]; then
		fail "OpenBao is running, but its data directory $BAO_DIR/data does not exist. It was probably removed while OpenBao was running, so the running process still holds the old data, which is gone from disk, and a certificate this install would not load. Stop it, then run the installer again (it will set up OpenBao afresh, with new unseal keys): systemctl --user stop openbao"
	fi
	if [ "$2" != true ]; then
		fail "OpenBao is running, but its TLS files in $TLS_DIR are missing. Installing now would make a new CA that the running OpenBao would never load, and the orchestrator would stop trusting it. Restore the folder from a backup, or stop OpenBao (systemctl --user stop openbao) and run the installer again, then register the new CA in the web console as a trusted CA for OpenBao."
	fi
}

DATA_EXISTED=true
[ -d "$BAO_DIR/data" ] || DATA_EXISTED=false
TLS_EXISTED=true
{ [ -s "$TLS_DIR/ca.crt" ] && [ -s "$TLS_DIR/server.crt" ]; } || TLS_EXISTED=false
check_openbao_in_step "$DATA_EXISTED" "$TLS_EXISTED"

mkdir -p "$BAO_DIR/data" "$TLS_DIR" "$HOME/.local/bin" "$HOME/.config/systemd/user"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
tar -xzf "$BUNDLE" -C "$TMP" bao
install -m755 "$TMP/bao" "$BAO"

# ── TLS: a private CA plus a server certificate for $ADDR ────────────────────
NEW_CA=false
if [ ! -s "$TLS_DIR/ca.crt" ]; then
	NEW_CA=true
	openssl req -x509 -newkey rsa:3072 -nodes -days 3650 -subj "/CN=orchestrator OpenBao CA" \
		-addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
		-keyout "$TLS_DIR/ca.key" -out "$TLS_DIR/ca.crt" 2>/dev/null
fi
if [ ! -s "$TLS_DIR/server.crt" ]; then
	openssl req -newkey rsa:3072 -nodes -subj "/CN=openbao" \
		-keyout "$TLS_DIR/server.key" -out "$TLS_DIR/server.csr" 2>/dev/null
	printf 'subjectAltName=IP:%s,IP:127.0.0.1,DNS:localhost\nextendedKeyUsage=serverAuth\nbasicConstraints=CA:FALSE\n' \
		"$ADDR" >"$TLS_DIR/server.ext"
	openssl x509 -req -in "$TLS_DIR/server.csr" -CA "$TLS_DIR/ca.crt" -CAkey "$TLS_DIR/ca.key" \
		-CAcreateserial -days 825 -extfile "$TLS_DIR/server.ext" -out "$TLS_DIR/server.crt" 2>/dev/null
	log "generated TLS certificates in $TLS_DIR (server certificate expires in 825 days)"
fi

# ── config and service ───────────────────────────────────────────────────────
cat >"$BAO_DIR/config.hcl" <<HCL
ui = true
api_addr = "https://$ADDR:$PORT"
cluster_addr = "https://127.0.0.1:$CLUSTER_PORT"

storage "raft" {
  path    = "$BAO_DIR/data"
  node_id = "openbao1"
}

listener "tcp" {
  address         = "$ADDR:$PORT"
  cluster_address = "127.0.0.1:$CLUSTER_PORT"
  tls_cert_file   = "$TLS_DIR/server.crt"
  tls_key_file    = "$TLS_DIR/server.key"
}
HCL

cat >"$HOME/.config/systemd/user/openbao.service" <<UNIT
[Unit]
Description=OpenBao secrets server
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=$BAO server -config=$BAO_DIR/config.hcl
Restart=on-failure
RestartSec=5s
LimitCORE=0

[Install]
WantedBy=default.target
UNIT
systemctl --user daemon-reload
systemctl --user enable --now openbao.service

export BAO_ADDR="https://$ADDR:$PORT"
export BAO_CACERT="$TLS_DIR/ca.crt"

# `bao status` exits 0 when unsealed, 2 when sealed, 1 when unreachable.
status_code() { local rc=0; "$BAO" status >/dev/null 2>&1 || rc=$?; echo "$rc"; }
for _ in $(seq 30); do
	[ "$(status_code)" != 1 ] && break
	sleep 1
done
[ "$(status_code)" != 1 ] || fail "OpenBao did not come up; check: journalctl --user -u openbao"

# Needs an admin BAO_TOKEN. Creates the mount and policies for per-service
# workload secrets and lets the orchestrator's AppRole manage them.
enable_workload_secrets() {
	BAO="$BAO" bash "$WORKLOAD_SETUP" >/dev/null || fail "workload secret setup failed (see above)"
	"$BAO" write auth/approle/role/orchestrator token_policies=orchestrator,orch-control >/dev/null
}

if [ -f "$CONNECTED" ]; then
	log "already initialised and connected"
	if $NEW_CA; then
		log "WARNING: a new OpenBao CA was made, and the orchestrator still trusts the old one."
		log "  Add $TLS_DIR/ca.crt as a trusted CA for OpenBao in the web console, or the orchestrator cannot reach OpenBao."
	fi
	if [ "$(status_code)" != 0 ]; then
		log "OpenBao is SEALED: unseal with 'ctl bao unseal' (3 times) or the web console"
	elif [ ! -f "$WORKLOADS_ENABLED" ] && [ -n "${BAO_TOKEN:-}" ]; then
		enable_workload_secrets
		touch "$WORKLOADS_ENABLED"
		log "workload secrets enabled. Restart the orchestrator so it logs in again:"
		log "  systemctl --user restart orchestrator"
	fi
	[ -f "$WORKLOADS_ENABLED" ] ||
		log "workload secrets are not enabled: with OpenBao unsealed, re-run with BAO_TOKEN=<root token>"
	exit 0
fi

# listed PATTERN COMMAND...: succeeds if the command's output has a line matching
# PATTERN. The output is captured first: with `cmd | grep -q`, grep exits at the
# first match, cmd is killed by SIGPIPE, and pipefail then reports a failure even
# though the line was there.
listed() {
	local pattern="$1" out
	shift
	out="$("$@")"
	grep -q "$pattern" <<<"$out"
}

# ── root token ───────────────────────────────────────────────────────────────
# Where prompts are shown and answers read. Kept in variables so the tests can
# stand in for a terminal.
TTY_IN=/dev/tty
TTY_OUT=/dev/tty

# check_token TOKEN: succeeds if OpenBao accepts the token. A bad token gets
# "permission denied"; any other error is taken to mean OpenBao has not
# finished becoming active after the unseal, so wait for it. The reply is
# not shown: on success it contains the token.
check_token() {
	local out="" i
	for i in $(seq 30); do
		if out="$(BAO_TOKEN="$1" "$BAO" token lookup 2>&1)"; then return 0; fi
		case "$out" in *"permission denied"*) return 1 ;; esac
		sleep 1
	done
	return 1
}

# ask_root_token: reads the root token without echoing it, up to three times,
# and sets ROOT_TOKEN. Needs a terminal.
ask_root_token() {
	local attempt
	$PROMPT && { : >"$TTY_OUT"; } 2>/dev/null ||
		fail "OpenBao is initialised but not connected; re-run with BAO_TOKEN=<root token>"
	printf 'OpenBao is already initialised, so its keys cannot be shown again.\nEnter the root token to connect the orchestrator.\n' >"$TTY_OUT"
	exec 3<"$TTY_IN" || fail "cannot read from the terminal; re-run with BAO_TOKEN=<root token>"
	for attempt in 1 2 3; do
		ROOT_TOKEN=""
		printf 'OpenBao root token (typing is hidden): ' >"$TTY_OUT"
		read -rs ROOT_TOKEN <&3 || true
		printf '\n' >"$TTY_OUT"
		if [ -n "$ROOT_TOKEN" ] && check_token "$ROOT_TOKEN"; then
			exec 3<&-
			return 0
		fi
		printf 'OpenBao did not accept that token.\n' >"$TTY_OUT"
	done
	exec 3<&-
	ROOT_TOKEN=""
	fail "no valid root token entered; re-run with BAO_TOKEN=<root token>"
}

# ── initialise and unseal ────────────────────────────────────────────────────
ROOT_TOKEN="${BAO_TOKEN:-}"
initialized="$("$BAO" status -format=json 2>/dev/null | awk -F'[:,]' '/"initialized"/{gsub(/ /,"",$2); print $2}' || true)"
if [ "$initialized" != true ]; then
	{ : >/dev/tty; } 2>/dev/null || fail "initialising prints the unseal keys, so it needs an interactive terminal"
	init="$("$BAO" operator init -key-shares=5 -key-threshold=3)"
	# Printed to the terminal only, so redirected install logs never hold keys.
	printf '\n%s\n\n' "$init" >/dev/tty
	printf 'Store the 5 unseal keys and the root token somewhere safe, off this machine.\nThey are shown ONCE. Type "saved" to continue: ' >/dev/tty
	answer=""
	while [ "$answer" != saved ]; do read -r answer </dev/tty; done
	ROOT_TOKEN="$(awk -F': ' '/^Initial Root Token:/{print $2}' <<<"$init")"
	mapfile -t keys < <(awk -F': ' '/^Unseal Key [0-9]+:/{print $2}' <<<"$init")
	for key in "${keys[@]:0:3}"; do
		# Via the API on stdin, keeping the key out of the process list.
		printf '{"key":"%s"}' "$key" |
			curl -fsS --cacert "$BAO_CACERT" -X PUT --data-binary @- "$BAO_ADDR/v1/sys/unseal" >/dev/null
	done
	unset init keys key
fi
for _ in $(seq 30); do
	[ "$(status_code)" = 0 ] && break
	sleep 1
done
[ "$(status_code)" = 0 ] || fail "OpenBao is sealed. Unseal it ('$BAO operator unseal', 3 times with BAO_ADDR=$BAO_ADDR BAO_CACERT=$BAO_CACERT), then re-run with BAO_TOKEN=<root token>."
if [ -z "$ROOT_TOKEN" ]; then
	ask_root_token
elif ! check_token "$ROOT_TOKEN"; then
	fail "BAO_TOKEN was not accepted by OpenBao; check the root token"
fi
export BAO_TOKEN="$ROOT_TOKEN"

# ── KV engine, policy and AppRole (see docs/openbao-setup.md) ────────────────
# The active node needs a moment after unsealing before it accepts writes.
for _ in $(seq 30); do
	"$BAO" secrets list >/dev/null 2>&1 && break
	sleep 1
done
listed '^secret/' "$BAO" secrets list || "$BAO" secrets enable -path=secret -version=2 kv >/dev/null
listed '^approle/' "$BAO" auth list || "$BAO" auth enable approle >/dev/null
"$BAO" policy write orchestrator - >/dev/null <<'POLICY'
path "secret/data/orchestrator/*"     { capabilities = ["create", "read", "update"] }
path "secret/metadata/orchestrator/*" { capabilities = ["delete"] }
POLICY
"$BAO" write auth/approle/role/orchestrator token_policies=orchestrator \
	secret_id_ttl=0 token_ttl=1h token_max_ttl=4h >/dev/null
enable_workload_secrets # before the first login, which fixes the token's policies
role_id="$("$BAO" read -field=role_id auth/approle/role/orchestrator/role-id)"
secret_id="$("$BAO" write -f -field=secret_id auth/approle/role/orchestrator/secret-id)"
unset BAO_TOKEN ROOT_TOKEN
log "configured KV engine, policies and AppRole"

# ── connect the orchestrator ─────────────────────────────────────────────────
for _ in $(seq 60); do
	[ -s "$DATA_DIR/admin-token" ] && break
	sleep 1
done
[ -s "$DATA_DIR/admin-token" ] || fail "no admin token at $DATA_DIR/admin-token; is orchestrator running?"
WEB="$WEB_SCHEME://$WEB_HOST:$WEB_PORT"

# api PATH: POSTs stdin as JSON. The token goes through a curl config file
# descriptor so it never appears in the process list. -k is limited to this
# node's own console, whose certificate is self-signed.
api() {
	curl -sS --fail-with-body -k --noproxy '*' --connect-timeout 5 \
		-K <(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$DATA_DIR/admin-token")") \
		-H 'Content-Type: application/json' --data-binary @- "$WEB$1"
}

ca_json="$(awk '{printf "%s\\n", $0}' "$TLS_DIR/ca.crt")"
# Retries cover the wait for the web console and for Raft leader election.
ca_added=false
log "connecting to the web console at $WEB"
for _ in $(seq 60); do
	if printf '{"label":"installer OpenBao CA","pem":"%s","appliesToOpenBao":true}' "$ca_json" |
		api /api/trusted-cas >"$TMP/api.out" 2>&1; then
		ca_added=true
		break
	fi
	# A re-run after a failure past this step: an earlier run registered it.
	if grep -q 'already exists' "$TMP/api.out"; then
		log "the OpenBao CA is already registered"
		ca_added=true
		break
	fi
	sleep 2
done
$ca_added || fail "could not register the OpenBao CA at $WEB: $(cat "$TMP/api.out"); check: journalctl --user -u orchestrator"

printf '{"address":"https://%s:%s","mount":"secret","roleId":"%s","secretId":"%s"}' \
	"$ADDR" "$PORT" "$role_id" "$secret_id" | api /api/openbao/config >/dev/null ||
	fail "orchestrator rejected the OpenBao connection (see the message above)"
touch "$CONNECTED" "$WORKLOADS_ENABLED"
log "orchestrator connected to OpenBao at https://$ADDR:$PORT"

status="$(curl -sS -k --noproxy '*' \
	-K <(printf 'header = "Authorization: Bearer %s"\n' "$(cat "$DATA_DIR/admin-token")") \
	"$WEB/api/openbao/status" || true)"
case "$status" in
*'"workloadSecretsReady":true'*) log "workload secrets are ready" ;;
*) log "WARNING: workload secrets are not ready; see the Secrets page in the web console" ;;
esac
