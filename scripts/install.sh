#!/usr/bin/env bash
# install.sh — sets up a usermode orchestrator node: rootless container
# runtime, orchestrator/ctl/proxyd binaries, and systemd --user services.
#
# This script never runs as root and never invokes sudo. Anything that
# genuinely requires root (cgroup delegation, lingering) is a one-time host
# prerequisite it only checks for; it prints the exact command for an
# administrator to run separately if a check fails.
#
# Auto-detects mode by looking for a vendored nerdctl-full-linux-*.tar.gz
# next to this script:
#   - present  -> "offline" mode: extract and install that bundle. No network
#                 access is used by this script in this mode.
#   - absent   -> "online" mode: assume rootless nerdctl is already installed
#                 (see docs/deploy.md §1) and just probe for it.
#
# See docs/install.md for the full walkthrough.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

DRY_RUN=false

# ── logging ──────────────────────────────────────────────────────────────────
log()  { printf '[install.sh] %s\n' "$*"; }
warn() { printf '[install.sh][WARN] %s\n' "$*" >&2; }
fail() { printf '[install.sh][FAIL] %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] && fail "install.sh must not be run as root (this is a strictly usermode installer with no root/sudo steps of its own). Run it as the target user."

# ── defaults ─────────────────────────────────────────────────────────────────
DATA_DIR="${HOME}/.local/share/orchestrator"
NODE_ID="$(hostname)"
GRPC_ADDR="0.0.0.0:7946"
RAFT_ADDR="0.0.0.0:7947"
WEB_ADDR="127.0.0.1:7948"
WEB_ADDR_GIVEN=false
# ingressd owns the public ingress ports in the packaged deployment. The
# in-process proxy can still be enabled explicitly with --ingress-addr.
INGRESS_ADDR=""
INGRESS_TLS_ADDR=""
DNS_ADDR="0.0.0.0:5353"
DATA_ADDR=""
REGISTRY_ADDR="127.0.0.1:5000"
INGRESSD_HTTP="127.0.0.1:8080"
INGRESSD_HTTPS="127.0.0.1:8443"
INGRESSD_GIVEN=false
INGRESSD_PROXY_PROTOCOL=""  # true, false, or "" to keep what is installed
LDAP_ADDR=""
LDAP_TLS=false
LDAP_INSECURE=false
LDAP_BIND_DN_TEMPLATE=""
LDAP_BASE_DN=""
LDAP_USER_FILTER=""
LDAP_GROUP_DN=""
NO_LDAP=false
MESH=false
MESH_LISTEN_PORT=51820
MESH_ENDPOINT=""
MESH_ROAMING=false
MESH_BACKEND="container"
MESH_CIDR=""
# The range a new cluster starts on; keep in step with meshcidr.Default (a test checks).
MESH_CIDR_DEFAULT="172.29.0.0/16"
WEB_TLS=false
WEB_TLS_CERT=""
WEB_TLS_KEY=""
NAMESPACE="orchestrator"
ADMIN_TOKEN=""
BOOTSTRAP=false
JOIN=""
JOIN_TOKEN=""
NERDCTL_OVERRIDE=""
DRY_RUN=false
NO_RESTART=false
SKIP_RUNTIME_SETUP=false
SKIP_OPENBAO=false
OPENBAO_ADDR=""
LOKI_URL=""
LOKI_USERNAME=""
LOKI_PASSWORD_FILE=""
LOKI_TENANT=""
NON_INTERACTIVE=false
NODE_ID_GIVEN=false
DATA_DIR_GIVEN=false

run() {
	if $DRY_RUN; then
		printf '[install.sh][DRY-RUN] %s\n' "$*"
	else
		"$@"
	fi
}

usage() {
	cat <<'EOF'
Usage: install.sh [options]

Cluster topology (passed through to the orchestrator systemd unit):
  --bootstrap              Bootstrap a brand-new cluster (use once, on the first node)
  --join HOST:PORT         Join an existing cluster through this node's gRPC address
  --join-token TOKEN       Cluster join secret (omit to load <data-dir>/join-token on restart)
  --node-id ID             This node's ID (default: hostname)
  --grpc-addr ADDR         gRPC listen address (default: 0.0.0.0:7946)
  --raft-addr ADDR         Raft transport address (default: 0.0.0.0:7947)
  --web-addr ADDR[,ADDR]   Web console listen addresses (default: 127.0.0.1:7948, or the installed value)
  --ingress-addr ADDR      In-process HTTP ingress address (default: disabled; ingressd owns 8080)
  --ingress-tls-addr ADDR  In-process HTTPS ingress address (default: disabled; ingressd owns 8443)
  --dns-addr ADDR          svc.local DNS listen address (default: 0.0.0.0:5353)
  --data-addr IP           Routable node address for container traffic
  --registry-addr ADDR     Local image registry address (empty disables it)
  --ingressd-http ADDR[,ADDR]   ingressd host HTTP bindings (default: 127.0.0.1:8080)
  --ingressd-https ADDR[,ADDR]  ingressd host HTTPS bindings (default: 127.0.0.1:8443)
  --ingressd-proxy-protocol  Require the PROXY protocol on ingressd (default), as sent
                           by a host HAProxy with send-proxy
  --no-ingressd-proxy-protocol  accept plain HTTP/HTTPS instead, for clients or a
                           proxy that connect directly (kept on a re-run)
  --mesh                   Enable the WireGuard mesh overlay
  --mesh-listen-port PORT  Mesh UDP listen port (default: 51820)
  --mesh-endpoint ADDR     Public mesh endpoint (default: data address:port)
  --mesh-roaming           Learn mesh peers' addresses from their packets; only
                           for peers whose endpoint cannot be reached (NAT)
  --mesh-backend BACKEND   Mesh backend: container or netstack (default: container)
  --mesh-cidr CIDR         Mesh address range for a NEW cluster (default: 172.29.0.0/16).
                           It must not overlap any network containers reach; it is
                           checked against this host and fixed once the cluster has nodes
  --web-tls                Serve the web console over HTTPS
  --web-tls-cert FILE      Web console TLS certificate
  --web-tls-key FILE       Web console TLS private key
  --data-dir DIR           Persistent storage dir (default: ~/.local/share/orchestrator)
  --admin-token TOKEN      Bearer token for ControlService/web console (default: auto-generated)
  --namespace NS           nerdctl namespace for managed containers (default: orchestrator)
  --nerdctl PATH           Use this nerdctl binary instead of auto-detecting one
  --ldap-addr HOST:PORT    LDAP / Active Directory server for web console sign-in
                           (asked for in a terminal; kept on a re-run)
  --ldap-tls               use LDAPS (usually port 636); otherwise StartTLS
  --ldap-bind-dn-template T  how a user name becomes a bind name, e.g. %s@corp.example
  --ldap-group-dn DN       only members of this group may sign in; also needs
                           --ldap-base-dn and --ldap-user-filter
  --ldap-base-dn DN        where to search for the user, e.g. DC=corp,DC=example
  --ldap-user-filter F     e.g. (sAMAccountName=%s)
  --ldap-insecure          do not verify the server's certificate
  --no-ldap                turn LDAP sign-in off
  --loki-url URL           Forward this node's container logs to Loki (asked for
                           when omitted and run in a terminal)
  --loki-username USER     Loki basic auth username
  --loki-password-file F   File holding the Loki password (absolute path, not under /tmp)
  --loki-tenant ID         Loki tenant ID

Installer behavior:
  --no-restart             Do not restart running services after installing a new
                           version (they keep running the old one until restarted)
  --dry-run                Print what would happen without doing it
  --non-interactive        Never ask questions (the default without a terminal).
                           In a terminal, settings not given as options are asked
  --skip-runtime-setup     Don't touch the container runtime; assume nerdctl already works
  --openbao-addr IP        IP OpenBao listens on (default: --data-addr, else the first host IP)
  --skip-openbao           Don't install the bundled OpenBao
  -h, --help               Show this help
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
	--bootstrap) BOOTSTRAP=true; shift ;;
	--join) JOIN="$2"; shift 2 ;;
	--join-token) JOIN_TOKEN="$2"; shift 2 ;;
	--node-id) NODE_ID="$2"; NODE_ID_GIVEN=true; shift 2 ;;
	--grpc-addr) GRPC_ADDR="$2"; shift 2 ;;
	--raft-addr) RAFT_ADDR="$2"; shift 2 ;;
	--web-addr) WEB_ADDR="$2"; WEB_ADDR_GIVEN=true; shift 2 ;;
	--ingress-addr) INGRESS_ADDR="$2"; shift 2 ;;
	--ingress-tls-addr) INGRESS_TLS_ADDR="$2"; shift 2 ;;
	--dns-addr) DNS_ADDR="$2"; shift 2 ;;
	--data-addr) DATA_ADDR="$2"; shift 2 ;;
	--registry-addr) REGISTRY_ADDR="$2"; shift 2 ;;
	--ingressd-http) INGRESSD_HTTP="$2"; INGRESSD_GIVEN=true; shift 2 ;;
	--ingressd-https) INGRESSD_HTTPS="$2"; INGRESSD_GIVEN=true; shift 2 ;;
	--ingressd-proxy-protocol) INGRESSD_PROXY_PROTOCOL=true; shift ;;
	--no-ingressd-proxy-protocol) INGRESSD_PROXY_PROTOCOL=false; shift ;;
	--mesh) MESH=true; shift ;;
	--mesh-listen-port) MESH_LISTEN_PORT="$2"; shift 2 ;;
	--mesh-endpoint) MESH_ENDPOINT="$2"; shift 2 ;;
	--mesh-roaming) MESH_ROAMING=true; shift ;;
	--mesh-backend) MESH_BACKEND="$2"; shift 2 ;;
	--mesh-cidr) MESH_CIDR="$2"; shift 2 ;;
	--web-tls) WEB_TLS=true; shift ;;
	--web-tls-cert) WEB_TLS_CERT="$2"; shift 2 ;;
	--web-tls-key) WEB_TLS_KEY="$2"; shift 2 ;;
	--data-dir) DATA_DIR="$2"; DATA_DIR_GIVEN=true; shift 2 ;;
	--admin-token) ADMIN_TOKEN="$2"; shift 2 ;;
	--namespace) NAMESPACE="$2"; shift 2 ;;
	--nerdctl) NERDCTL_OVERRIDE="$2"; shift 2 ;;
	--no-restart) NO_RESTART=true; shift ;;
	--dry-run) DRY_RUN=true; shift ;;
	--non-interactive) NON_INTERACTIVE=true; shift ;;
	--skip-runtime-setup) SKIP_RUNTIME_SETUP=true; shift ;;
	--openbao-addr) OPENBAO_ADDR="$2"; shift 2 ;;
	--skip-openbao) SKIP_OPENBAO=true; shift ;;
	--ldap-addr) LDAP_ADDR="$2"; shift 2 ;;
	--ldap-tls) LDAP_TLS=true; shift ;;
	--ldap-insecure) LDAP_INSECURE=true; shift ;;
	--ldap-bind-dn-template) LDAP_BIND_DN_TEMPLATE="$2"; shift 2 ;;
	--ldap-base-dn) LDAP_BASE_DN="$2"; shift 2 ;;
	--ldap-user-filter) LDAP_USER_FILTER="$2"; shift 2 ;;
	--ldap-group-dn) LDAP_GROUP_DN="$2"; shift 2 ;;
	--no-ldap) NO_LDAP=true; shift ;;
	--loki-url) LOKI_URL="$2"; shift 2 ;;
	--loki-username) LOKI_USERNAME="$2"; shift 2 ;;
	--loki-password-file) LOKI_PASSWORD_FILE="$2"; shift 2 ;;
	--loki-tenant) LOKI_TENANT="$2"; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	*) fail "unknown argument: $1 (see --help)" ;;
	esac
done

# ── optional settings, asked for when running in a terminal ─────────────────
# Without a terminal (scripts, CI) nothing is asked and only the options apply.
interactive() { ! $NON_INTERACTIVE && [ -t 0 ]; }

# On a re-run, offer what the installed service already uses.
UNIT_FILE="$HOME/.config/systemd/user/orchestrator.service"
previous() { # value of an option in the installed unit
	[ -f "$UNIT_FILE" ] || return 0
	sed -n "s/.*$1 \([^ \"]*\).*/\1/p" "$UNIT_FILE" | head -n1
}
had() { [ -f "$UNIT_FILE" ] && grep -qE -- "$1( |\$)" "$UNIT_FILE"; }
UPGRADE=false
[ -f "$UNIT_FILE" ] && UPGRADE=true

# valid_host HOST succeeds for an IPv4 address, an IPv6 address in brackets, or
# something shaped like a host name. A bare number such as "3" is none of these.
valid_host() {
	local o octets
	if [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]]; then
		IFS=. read -ra octets <<<"$1"
		for o in "${octets[@]}"; do [ "$((10#$o))" -le 255 ] || return 1; done
		return 0
	fi
	[[ "$1" =~ ^\[[0-9A-Fa-f:.]+(%[A-Za-z0-9_.-]+)?\]$ ]] && return 0
	[[ "$1" =~ ^[A-Za-z0-9._-]+$ && "$1" =~ [A-Za-z] ]]
}

# valid_listen LIST succeeds if every entry of a comma-separated listen option
# is host:port. An empty host means every interface, and an empty list is left
# to the caller: it switches the listener off.
valid_listen() {
	local a list host port
	IFS=, read -ra list <<<"$1"
	for a in "${list[@]}"; do
		host="${a%:*}" port="${a##*:}"
		[[ "$a" == *:* && "$port" =~ ^[0-9]{1,5}$ ]] || return 1
		[ "$((10#$port))" -le 65535 ] || return 1
		[ -z "$host" ] || valid_host "$host" || return 1
	done
}

# previous_listen OPTION prints the installed value of a listen option, or
# nothing if it is not usable: earlier installers saved whatever was typed.
previous_listen() {
	local value
	value="$(previous "$1")"
	if ! valid_listen "$value"; then
		warn "ignoring the installed $1 $value: not a list of host:port"
		return 0
	fi
	printf '%s' "$value"
}

# The unit file splits words at spaces.
WEB_ADDR="${WEB_ADDR// /}" INGRESSD_HTTP="${INGRESSD_HTTP// /}" INGRESSD_HTTPS="${INGRESSD_HTTPS// /}"
for pair in "--web-addr=$WEB_ADDR" "--ingressd-http=$INGRESSD_HTTP" "--ingressd-https=$INGRESSD_HTTPS"; do
	valid_listen "${pair#*=}" || fail "${pair%%=*} ${pair#*=}: expected host:port, comma-separated for several"
done

# A re-run keeps the console address already installed, so that upgrading does
# not cut off access to it.
if ! $WEB_ADDR_GIVEN && [ -n "$(previous --web-addr)" ]; then
	saved="$(previous_listen --web-addr)"
	WEB_ADDR="${saved:-$WEB_ADDR}"
fi

# Likewise for where apps are served.
if ! $INGRESSD_GIVEN; then
	INGRESSD_HTTP="$(previous_listen --ingressd-http)"
	INGRESSD_HTTP="${INGRESSD_HTTP:-127.0.0.1:8080}"
	INGRESSD_HTTPS="$(previous_listen --ingressd-https)"
	INGRESSD_HTTPS="${INGRESSD_HTTPS:-127.0.0.1:8443}"
fi

if [ -z "$INGRESSD_PROXY_PROTOCOL" ]; then
	INGRESSD_PROXY_PROTOCOL=true
	had --ingressd-proxy-protocol=false && INGRESSD_PROXY_PROTOCOL=false
fi

# LDAP values hold spaces and '%', so they are kept in a file of their own
# rather than read back from the service unit.
LDAP_KEYS="LDAP_ADDR LDAP_TLS LDAP_INSECURE LDAP_BIND_DN_TEMPLATE LDAP_BASE_DN LDAP_USER_FILTER LDAP_GROUP_DN"

# load_ldap fills in, from the last install, what was not given as an option.
load_ldap() {
	local key value
	if $NO_LDAP || [ ! -f "$DATA_DIR/ldap.conf" ]; then
		return 0
	fi
	while IFS='=' read -r key value; do
		case " $LDAP_KEYS " in *" $key "*) ;; *) continue ;; esac
		case "$key" in
		LDAP_TLS | LDAP_INSECURE) [ "$value" != true ] || printf -v "$key" true ;;
		*) [ -n "${!key}" ] || printf -v "$key" '%s' "$value" ;;
		esac
	done <"$DATA_DIR/ldap.conf"
}

save_ldap() {
	local key
	if [ -z "$LDAP_ADDR" ]; then
		rm -f "$DATA_DIR/ldap.conf"
		return 0
	fi
	for key in $LDAP_KEYS; do
		printf '%s=%s\n' "$key" "${!key}"
	done >"$DATA_DIR/ldap.conf"
}

# unit_quote quotes one argument for ExecStart, where spaces split words and
# '%' and '$' are expanded.
unit_quote() {
	local s="$1"
	s="${s//\\/\\\\}"
	s="${s//\"/\\\"}"
	s="${s//%/%%}"
	s="${s//\$/\$\$}"
	printf '"%s"' "$s"
}

ldap_flags() {
	[ -n "$LDAP_ADDR" ] || return 0
	printf ' --ldap-addr %s' "$(unit_quote "$LDAP_ADDR")"
	! $LDAP_TLS || printf ' --ldap-tls'
	! $LDAP_INSECURE || printf ' --ldap-insecure'
	[ -z "$LDAP_BIND_DN_TEMPLATE" ] || printf ' --ldap-bind-dn-template %s' "$(unit_quote "$LDAP_BIND_DN_TEMPLATE")"
	[ -z "$LDAP_BASE_DN" ] || printf ' --ldap-base-dn %s' "$(unit_quote "$LDAP_BASE_DN")"
	[ -z "$LDAP_USER_FILTER" ] || printf ' --ldap-user-filter %s' "$(unit_quote "$LDAP_USER_FILTER")"
	[ -z "$LDAP_GROUP_DN" ] || printf ' --ldap-group-dn %s' "$(unit_quote "$LDAP_GROUP_DN")"
}

# prompt_line VAR "question" [default] — like ask, but the answer may hold spaces.
prompt_line() {
	local line
	read -r -p "$2${3:+ [$3]}: " line
	printf -v "$1" '%s' "${line:-${3:-}}"
}

prompt_ldap() {
	local default=n
	load_ldap
	! $NO_LDAP || return 0
	[ -z "$LDAP_ADDR" ] || default=y
	yes_no "Sign in to the web console with LDAP / Active Directory?" "$default" || {
		NO_LDAP=true
		LDAP_ADDR=""
		return 0
	}
	while true; do
		ask LDAP_ADDR "LDAP server (host:port)" "$LDAP_ADDR"
		[ -z "$LDAP_ADDR" ] || break
	done
	default=n
	if $LDAP_TLS || [[ "$LDAP_ADDR" == *:636 ]]; then default=y; fi
	if yes_no "Use LDAPS? (no means StartTLS)" "$default"; then LDAP_TLS=true; else LDAP_TLS=false; fi
	prompt_line LDAP_BIND_DN_TEMPLATE "Bind name, %s for the user name (e.g. %s@corp.example)" "$LDAP_BIND_DN_TEMPLATE"
	prompt_line LDAP_GROUP_DN "Group allowed to sign in, as a DN (Enter for no group check)" "$LDAP_GROUP_DN"
	if [ -n "$LDAP_GROUP_DN" ]; then
		prompt_line LDAP_BASE_DN "Search base DN (e.g. DC=corp,DC=example)" "$LDAP_BASE_DN"
		prompt_line LDAP_USER_FILTER "User search filter" "${LDAP_USER_FILTER:-(sAMAccountName=%s)}"
	fi
}

# ask VAR "question" [default] — an answer may not contain spaces.
ask() {
	local reply
	while true; do
		read -r -p "$2${3:+ [$3]}: " reply
		reply="${reply:-${3:-}}"
		case "$reply" in
		*[[:space:]]*) warn "spaces are not allowed" ;;
		*) break ;;
		esac
	done
	printf -v "$1" '%s' "$reply"
}

# addresses prints "ip interface" for each address this machine has, leaving
# out container bridges.
addresses() {
	command -v ip >/dev/null 2>&1 || return 0
	ip -o -4 addr show scope global 2>/dev/null |
		awk '$2 !~ /^(docker|br-|veth|virbr|cni|nerdctl)/ { sub(/\/.*/, "", $4); print $4, $2 }'
}

# The listen options take a comma-separated list of host:port.
# hosts_of LIST prints the hosts, with_port HOSTS PORT puts a port on each, and
# port_of LIST prints the first port.
hosts_of() {
	local a out="" list
	IFS=, read -ra list <<<"$1"
	for a in "${list[@]}"; do out="$out${out:+,}${a%:*}"; done
	printf '%s' "$out"
}
with_port() {
	local h out="" list
	IFS=, read -ra list <<<"$1"
	for h in "${list[@]}"; do out="$out${out:+,}$h:$2"; done
	printf '%s' "$out"
}
port_of() {
	local first="${1%%,*}"
	printf '%s' "${first##*:}"
}

# typed_host_ok HOST MULTI checks an address typed at a menu. A host name must
# resolve. Where one address is asked for, IPv6 needs no brackets.
typed_host_ok() {
	if ! $2 && [[ "$1" == *:*:* && "$1" =~ ^[0-9A-Fa-f:.]+$ ]]; then return 0; fi
	valid_host "$1" || return 1
	case "$1" in
	\[*) return 0 ;;
	*[A-Za-z]*) getent hosts "$1" >/dev/null 2>&1 ;;
	esac
}

# choose_address VAR "question" default "extra choice|value"... — offers the
# extra choices, then this machine's addresses. An address may also be typed.
# With MULTI=true several may be picked, and default and VAR are comma-separated.
choose_address() {
	local var="$1" question="$2" default="$3" line choice i=0 picked=""
	local multi="${MULTI:-false}" prompt="Choose a number or type an address" part parts found bad
	shift 3
	local values=() labels=()
	for line in "$@"; do
		labels+=("${line%|*}")
		values+=("${line#*|}")
	done
	while read -r line; do
		[ -n "$line" ] || continue
		values+=("${line%% *}")
		labels+=("$(printf '%-16s %s' "${line%% *}" "${line#* }")")
	done < <(addresses)
	echo "$question:"
	for i in "${!values[@]}"; do
		printf '  %d) %s\n' "$((i + 1))" "${labels[$i]}"
	done
	if $multi; then
		prompt="Choose one or more, e.g. 1,3 (numbers or addresses)"
	fi
	# Show the default as menu numbers where it is in the menu.
	IFS=, read -ra parts <<<"$default"
	for part in "${parts[@]}"; do
		found="$part"
		for i in "${!values[@]}"; do
			[ "${values[$i]}" != "$part" ] || found=$((i + 1))
		done
		picked="$picked${picked:+,}$found"
	done
	while true; do
		if $multi; then
			read -r -p "$prompt [${picked:-1}]: " choice
			choice="${choice:-${picked:-1}}"
			choice="${choice// /}"
		else
			ask choice "$prompt" "${picked:-1}"
		fi
		IFS=, read -ra parts <<<"$choice"
		choice="" bad=false
		for part in "${parts[@]}"; do
			[ -n "$part" ] || continue
			if [[ "$part" =~ ^[0-9]+$ ]]; then
				if [ "$part" -lt 1 ] || [ "$part" -gt "${#values[@]}" ]; then
					bad=true
					continue
				fi
				part="${values[$((part - 1))]}"
			elif ! typed_host_ok "$part" "$multi"; then
				bad=true
				continue
			fi
			case ",$choice," in *",$part,"*) ;; *) choice="$choice${choice:+,}$part" ;; esac
		done
		if $bad; then
			warn "choose 1 to ${#values[@]}, or type an IP address or a host name (without a port)"
		elif ! $multi && [[ "$choice" == *,* ]]; then
			warn "choose only one"
		elif [ -n "$choice" ]; then
			break
		fi
	done
	# Every interface already covers the others.
	if $multi; then
		case ",$choice," in *,0.0.0.0,*) choice=0.0.0.0 ;; esac
	fi
	printf -v "$var" '%s' "$choice"
}

# yes_no "question" y|n — succeeds for yes.
yes_no() {
	local reply hint="y/N"
	[ "$2" = y ] && hint="Y/n"
	while true; do
		read -r -p "$1 [$hint]: " reply
		case "${reply:-$2}" in
		[Yy] | [Yy][Ee][Ss]) return 0 ;;
		[Nn] | [Nn][Oo]) return 1 ;;
		*) warn "answer y or n" ;;
		esac
	done
}

# prompt_web_addr asks which interface the web console listens on, keeping its
# port. The default is the address already installed (so a re-run changes
# nothing), otherwise the address the other nodes reach this node on, otherwise
# this server only. Skipped when --web-addr was given.
prompt_web_addr() {
	local host default
	! $WEB_ADDR_GIVEN || return 0
	if [ -n "$(previous --web-addr)" ]; then
		default="$(hosts_of "$WEB_ADDR")"
	elif [ -n "$DATA_ADDR" ]; then
		default="$DATA_ADDR"
	elif [ "$(addresses | wc -l)" -eq 1 ]; then
		default="$(addresses | awk '{print $1}')"
	else
		default="$(hosts_of "$WEB_ADDR")"
	fi
	MULTI=true choose_address host "Where the web console listens (port $(port_of "$WEB_ADDR"))" "$default" \
		"this server only|127.0.0.1" "every interface|0.0.0.0"
	WEB_ADDR="$(with_port "$host" "$(port_of "$WEB_ADDR")")"
}

# web_addr_is_local succeeds when the console is reachable only from this server.
web_addr_is_local() {
	local a list
	IFS=, read -ra list <<<"$WEB_ADDR"
	for a in "${list[@]}"; do
		case "$a" in 127.0.0.1:* | localhost:* | "[::1]:"*) ;; *) return 1 ;; esac
	done
}

# web_dial_addr prints the console address to use from this server: a loopback
# or wildcard one if there is one, or else the first.
web_dial_addr() {
	local a list
	IFS=, read -ra list <<<"$WEB_ADDR"
	for a in "${list[@]}"; do
		case "${a%:*}" in "" | 127.0.0.1 | localhost | 0.0.0.0 | "[::]" | "[::1]") printf '%s' "$a"; return 0 ;; esac
	done
	printf '%s' "${list[0]}"
}

# warn_cgnat_apps warns about publishing apps on a Tailscale (100.64.0.0/10)
# address, which rootless port forwarding does not always survive.
warn_cgnat_apps() {
	local a list
	IFS=, read -ra list <<<"$INGRESSD_HTTP,$INGRESSD_HTTPS"
	for a in "${list[@]}"; do
		if [[ "${a%:*}" =~ ^100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])\. ]]; then
			warn "apps on ${a%:*}: publishing on a Tailscale address can crash rootless containerd (seen with RootlessKit 3.4.0). 127.0.0.1, or every interface behind a firewall, avoids it"
			return 0
		fi
	done
}

# mesh_cidr_check prints why a range cannot be used on this host, and fails; the
# orchestrator binary does the check, so there is one implementation of it.
mesh_cidr_check() { "$SCRIPT_DIR/orchestrator" --check-mesh-cidr "$1"; }

# resolve_mesh_cidr decides the mesh range and checks it against this host's
# networks. Only a new cluster chooses a range (the first node, with no unit
# installed yet): it asks, defaulting to MESH_CIDR_DEFAULT, and asks again until
# the answer overlaps nothing. A node that is already installed keeps what it
# has. Without a terminal an overlap fails the install instead of asking.
resolve_mesh_cidr() {
	local given=false problem
	$MESH || return 0
	[ -z "$MESH_CIDR" ] || given=true
	if ! $given; then
		MESH_CIDR="$(previous --mesh-cidr)"
		[ -z "$MESH_CIDR" ] || return 0
		$BOOTSTRAP && [ ! -f "$UNIT_FILE" ] || return 0
		MESH_CIDR="$MESH_CIDR_DEFAULT"
		if interactive; then
			echo "The mesh gives containers private addresses from one range. It must not overlap"
			echo "any network they need to reach (your LAN, a VPN, Tailscale, Docker)."
			ask MESH_CIDR "Mesh address range" "$MESH_CIDR"
		fi
	fi
	while ! problem="$(mesh_cidr_check "$MESH_CIDR" 2>&1)"; do
		warn "$problem"
		interactive || fail "choose a mesh range that overlaps none of this host's networks with --mesh-cidr"
		ask MESH_CIDR "Mesh address range" "$MESH_CIDR_DEFAULT"
	done
}

prompt_settings() {
	interactive || return 0
	local answer default

	if ! $DATA_DIR_GIVEN; then
		default="$(previous --data-dir)"
		ask DATA_DIR "Data directory" "${default:-$DATA_DIR}"
	fi
	if ! $NODE_ID_GIVEN; then
		default="$(previous --node-id)"
		ask NODE_ID "Node ID" "${default:-$NODE_ID}"
	fi

	if ! $BOOTSTRAP && [ -z "$JOIN" ]; then
		default=1
		if [ -n "$(previous --join)" ]; then
			default=2
		elif [ -f "$UNIT_FILE" ] && ! had --bootstrap; then
			default=3
		fi
		echo "Cluster role:"
		echo "  1) first node of a new cluster"
		echo "  2) join an existing cluster"
		echo "  3) neither (already a member)"
		while true; do
			ask answer "Choose" "$default"
			case "$answer" in
			1) BOOTSTRAP=true; break ;;
			2)
				while [ -z "$JOIN" ]; do
					ask JOIN "Address of an existing node (host:port)" "$(previous --join)"
				done
				break
				;;
			3) break ;;
			*) warn "choose 1, 2 or 3" ;;
			esac
		done
	fi
	if [ -n "$JOIN" ] && [ -z "$JOIN_TOKEN" ]; then
		read -r -s -p "Join token (Enter to use the saved one): " JOIN_TOKEN
		printf '\n'
		JOIN_TOKEN="${JOIN_TOKEN:-$(previous --join-token)}"
	fi
	if [ -n "$JOIN" ] && [ -z "$ADMIN_TOKEN" ] && [ ! -s "$DATA_DIR/admin-token" ]; then
		read -r -s -p "The cluster's admin token: " ADMIN_TOKEN
		printf '\n'
	fi

	if [ -z "$DATA_ADDR" ]; then
		default="$(previous --data-addr)"
		if [ "$(addresses | wc -l)" -gt 1 ]; then
			choose_address DATA_ADDR "This node's IP, which other nodes use to reach it" "$default"
		else
			DATA_ADDR="$default" # one address or none: the node detects it
		fi
	fi
	if ! $INGRESSD_GIVEN; then
		local host
		default="$(hosts_of "$INGRESSD_HTTPS")"
		MULTI=true choose_address host "Where apps are served (ports $(port_of "$INGRESSD_HTTP") and $(port_of "$INGRESSD_HTTPS"))" "${default:-127.0.0.1}" \
			"this server only, behind your own proxy|127.0.0.1" "every interface|0.0.0.0"
		INGRESSD_HTTP="$(with_port "$host" "$(port_of "$INGRESSD_HTTP")")"
		INGRESSD_HTTPS="$(with_port "$host" "$(port_of "$INGRESSD_HTTPS")")"
	fi

	if ! $MESH; then
		default=n
		had --mesh && default=y
		yes_no "Enable the WireGuard mesh overlay?" "$default" && MESH=true
	fi
	if $MESH && [ -z "$MESH_ENDPOINT" ]; then
		ask MESH_ENDPOINT "Public mesh endpoint host:port (Enter for the default)" "$(previous --mesh-endpoint)"
	fi

	prompt_web_addr
	if ! $WEB_TLS; then
		default=n
		had --web-tls && default=y
		# A console reachable from the network carries passwords: lean towards TLS.
		web_addr_is_local || default=y
		yes_no "Serve the web console over HTTPS?" "$default" && WEB_TLS=true
	fi
	if $WEB_TLS; then
		[ -n "$WEB_TLS_CERT" ] || WEB_TLS_CERT="$(previous --web-tls-cert)"
		[ -n "$WEB_TLS_KEY" ] || WEB_TLS_KEY="$(previous --web-tls-key)"
	fi

	prompt_ldap

	if $BOOTSTRAP && ! $SKIP_OPENBAO && compgen -G "$SCRIPT_DIR/openbao-linux-*.tar.gz" >/dev/null; then
		yes_no "Install the bundled OpenBao secret store?" y || SKIP_OPENBAO=true
	fi
}

prompt_loki() {
	[ -z "$LOKI_URL" ] && interactive || return 0

	local old_url old_user old_file old_tenant answer password
	old_url="$(previous --loki-url)"
	old_user="$(previous --loki-username)"
	old_file="$(previous --loki-password-file)"
	old_tenant="$(previous --loki-tenant)"

	while true; do
		if [ -n "$old_url" ]; then
			read -r -p "Loki URL for container logs [$old_url] ('none' to disable): " answer
			answer="${answer:-$old_url}"
		else
			read -r -p "Loki URL for container logs, e.g. http://loki:3100 (Enter to skip): " answer
		fi
		case "$answer" in
		"" | none) return 0 ;;
		*[[:space:]]*) warn "the URL must not contain spaces" ;;
		http://?* | https://?*) break ;;
		*) warn "the URL must start with http:// or https://" ;;
		esac
	done
	LOKI_URL="$answer"

	if [ -z "$LOKI_USERNAME" ]; then
		read -r -p "Loki username [${old_user:-none}] ('none' for no auth): " answer
		answer="${answer:-$old_user}"
		[ "$answer" = none ] || LOKI_USERNAME="$answer"
	fi
	if [ -n "$LOKI_USERNAME" ] && [ -z "$LOKI_PASSWORD_FILE" ]; then
		if [ -n "$old_file" ]; then
			read -r -s -p "Loki password (Enter to keep the current one): " password
		else
			read -r -s -p "Loki password: " password
		fi
		printf '\n'
		if [ -n "$password" ]; then
			LOKI_PASSWORD_FILE="$DATA_DIR/loki-password"
			if $DRY_RUN; then
				log "dry run: would save the password to $LOKI_PASSWORD_FILE"
			else
				LOKI_PASSWORD="$password"
			fi
		elif [ -n "$old_file" ]; then
			LOKI_PASSWORD_FILE="$old_file"
		else
			fail "a Loki username needs a password"
		fi
		case "$LOKI_URL" in
		http://*) warn "the Loki password will be sent unencrypted over http" ;;
		esac
	fi
	if [ -z "$LOKI_TENANT" ]; then
		read -r -p "Loki tenant ID [${old_tenant:-none}]: " answer
		answer="${answer:-$old_tenant}"
		[ "$answer" = none ] || LOKI_TENANT="$answer"
	fi
}

prompt_settings
warn_cgnat_apps
resolve_mesh_cidr
prompt_loki

if $NO_LDAP; then
	LDAP_ADDR=""
else
	load_ldap
fi
if [ -n "$LDAP_ADDR" ]; then
	for key in $LDAP_KEYS; do
		[[ "${!key}" != *$'\n'* ]] || fail "$key must be a single line"
	done
	if [ -n "$LDAP_GROUP_DN" ] && { [ -z "$LDAP_BASE_DN" ] || [ -z "$LDAP_USER_FILTER" ]; }; then
		fail "--ldap-group-dn also needs --ldap-base-dn and --ldap-user-filter"
	fi
	if ! $WEB_TLS && ! web_addr_is_local; then
		warn "the web console is reachable over the network without TLS: directory passwords would be sent in clear; add --web-tls"
	fi
fi
if interactive; then
	yes_no "Proceed with the installation?" y || fail "cancelled; nothing was installed"
fi

# rootless tooling (systemctl --user, the vendored containerd-rootless-setuptool.sh)
# needs XDG_RUNTIME_DIR pointed at this user's runtime dir. Parse arguments first
# so --help and --dry-run do not depend on the runtime being available.
if [ -z "${XDG_RUNTIME_DIR:-}" ]; then
	XDG_RUNTIME_DIR="/run/user/$(id -u)"
	export XDG_RUNTIME_DIR
	[ -d "$XDG_RUNTIME_DIR" ] || fail "XDG_RUNTIME_DIR is unset and $XDG_RUNTIME_DIR doesn't exist — user@$(id -u).service probably isn't running. Enable lingering ('sudo loginctl enable-linger $USER') or log in as $USER directly, then re-run install.sh."
fi

if [ -n "$JOIN" ] && [ -z "$ADMIN_TOKEN" ] && [ ! -s "$DATA_DIR/admin-token" ]; then
	fail "--admin-token is required when joining a cluster (it must match the existing cluster's admin token)"
fi

# Persist the runtime export only after parsing, so --dry-run remains
# side-effect-free.
XDG_RUNTIME_DIR_MARKER="# added by orchestrator install.sh"
for rcfile in "$HOME/.bashrc" "$HOME/.bash_profile" "$HOME/.profile"; do
	[ "$rcfile" = "$HOME/.bashrc" ] || [ -f "$rcfile" ] || continue
	if [ -f "$rcfile" ] && grep -qF "$XDG_RUNTIME_DIR_MARKER" "$rcfile" 2>/dev/null; then
		continue
	fi
	if $DRY_RUN; then
		log "[DRY-RUN] would persist XDG_RUNTIME_DIR export to $rcfile"
	else
		printf '\n%s\nexport XDG_RUNTIME_DIR=/run/user/%s\n' "$XDG_RUNTIME_DIR_MARKER" "$(id -u)" >>"$rcfile"
		log "persisted XDG_RUNTIME_DIR export to $rcfile"
	fi
done

for c in tar sha256sum systemctl loginctl grep id uname; do
	command -v "$c" >/dev/null 2>&1 || fail "required command '$c' not found on PATH"
done

NERDCTL_BUNDLE="$(find "$SCRIPT_DIR" -maxdepth 1 -name 'nerdctl-full-linux-*.tar.gz' | head -1)"
if [ -n "$NERDCTL_BUNDLE" ]; then
	MODE=offline
else
	MODE=online
fi
log "mode: $MODE $([ "$MODE" = offline ] && echo "(bundle: $(basename "$NERDCTL_BUNDLE"))")"

# ── Phase 1: preflight (read-only) ──────────────────────────────────────────

check_kernel_version() {
	local kver min="5.11"
	kver="$(uname -r | grep -oE '^[0-9]+\.[0-9]+')"
	if [ "$(printf '%s\n%s\n' "$min" "$kver" | sort -V | head -1)" != "$min" ]; then
		fail "kernel $kver is older than the required $min (cgroup v2 + user namespace delegation)"
	fi
	log "kernel $kver OK"
}

check_cgroup_v2() {
	[ -f /sys/fs/cgroup/cgroup.controllers ] || fail "cgroup v2 not active (no /sys/fs/cgroup/cgroup.controllers). See docs/deploy.md §1."
	local slice_dir missing=""
	slice_dir="/sys/fs/cgroup/user.slice/user-$(id -u).slice"
	if [ ! -d "$slice_dir" ]; then
		fail "no cgroup slice at $slice_dir — user@$(id -u).service isn't running for this account. This usually means you reached this shell via 'sudo -u $USER' or 'su $USER' instead of a real login: those skip the PAM session that starts the systemd --user manager, so there's nothing for cgroup delegation to attach to. Fix by logging in as $USER directly (e.g. ssh), or ask an administrator to run once: 'sudo loginctl enable-linger $USER' (this also starts user@$(id -u).service immediately, independent of any session). Then re-run install.sh."
	fi
	local slice="$slice_dir/cgroup.controllers"
	if [ -r "$slice" ]; then
		for ctrl in cpu memory pids; do
			grep -qw "$ctrl" "$slice" || missing="$missing $ctrl"
		done
	else
		missing=" cpu memory pids"
	fi
	if [ -n "$missing" ]; then
		fail "cgroup controllers$missing are not delegated to your user slice ($slice). This is a one-time host change that requires root and is out of scope for this installer — it will not run sudo on your behalf. Ask an administrator to run once, on this host:
  sudo mkdir -p /etc/systemd/system/user@.service.d
  printf '[Service]\nDelegate=cpu cpuset io memory pids\n' | sudo tee /etc/systemd/system/user@.service.d/delegate.conf
  sudo systemctl daemon-reload
Then re-run install.sh."
	fi
	log "cgroup v2 delegation OK"
}

check_lingering() {
	local linger
	linger="$(loginctl show-user "$USER" -p Linger --value 2>/dev/null || echo no)"
	if [ "$linger" != "yes" ]; then
		warn "lingering is not enabled for $USER, so orchestrator/proxyd will stop when you log out. This requires root and is out of scope for this installer. Ask an administrator to run once: 'sudo loginctl enable-linger $USER'."
	else
		log "lingering already enabled for $USER"
	fi
}

check_uidmap() {
	command -v newuidmap >/dev/null 2>&1 || fail \
		"newuidmap not found. Install it via your OS package manager (e.g. 'dnf install shadow-utils' on Fedora/RHEL, 'apt install uidmap' on Debian/Ubuntu) — this installer does not fetch packages."
	command -v newgidmap >/dev/null 2>&1 || fail "newgidmap not found (see newuidmap message above)"
	# `getent subuid` depends on an optional NSS module and can report "unknown
	# database" even when /etc/subuid has a valid entry, so read the files
	# directly instead.
	grep -q "^${USER}:" /etc/subuid 2>/dev/null || fail \
		"no /etc/subuid entry for $USER. As root: 'usermod --add-subuids 100000-165535 $USER'"
	grep -q "^${USER}:" /etc/subgid 2>/dev/null || fail \
		"no /etc/subgid entry for $USER. As root: 'usermod --add-subgids 100000-165535 $USER'"
	log "newuidmap/newgidmap + subuid/subgid OK"
}

check_kernel_version
check_cgroup_v2
check_uidmap
check_lingering

# ── Phase 2: runtime install ─────────────────────────────────────────────────

VENDOR_DIR="$DATA_DIR/vendor/nerdctl-full"
NERDCTL_PATH=""
# The path inside rootlesskit's namespace. nerdctl names its data root (and so
# where named volumes are) after this path, so it must not change.
CONTAINERD_ADDR="/run/containerd/containerd.sock"
RUNTIME_PATH_PREFIX=""

if $SKIP_RUNTIME_SETUP; then
	log "skipping runtime setup (--skip-runtime-setup)"
	NERDCTL_PATH="$(command -v nerdctl || true)"
	[ -n "$NERDCTL_PATH" ] || fail "nerdctl not found on PATH and --skip-runtime-setup was given"
	RUNTIME_PATH_PREFIX="$(dirname "$NERDCTL_PATH")"
elif [ "$MODE" = offline ]; then
	BUNDLE_SHA="$(sha256sum "$NERDCTL_BUNDLE" | awk '{print $1}')"
	MARKER="$VENDOR_DIR/.bundle-sha256"
	if [ -f "$MARKER" ] && [ "$(cat "$MARKER")" = "$BUNDLE_SHA" ]; then
		log "vendored nerdctl-full already extracted at $VENDOR_DIR (unchanged)"
	else
		log "extracting vendored nerdctl-full bundle to $VENDOR_DIR"
		run mkdir -p "$VENDOR_DIR"
		run tar -xzf "$NERDCTL_BUNDLE" -C "$VENDOR_DIR"
		$DRY_RUN || echo "$BUNDLE_SHA" >"$MARKER"
	fi

	CNI_DIR="$HOME/.local/lib/cni"
	run mkdir -p "$CNI_DIR"
	if $DRY_RUN; then
		log "[DRY-RUN] would link CNI plugins from $VENDOR_DIR/libexec/cni into $CNI_DIR"
	else
		for f in "$VENDOR_DIR"/libexec/cni/*; do
			case "$(basename "$f")" in LICENSE | README.md) continue ;; esac
			ln -sf "$f" "$CNI_DIR/$(basename "$f")"
		done
		log "CNI plugins linked into $CNI_DIR (nerdctl's default --cni-path)"
	fi

	VENDOR_BIN="$VENDOR_DIR/bin"
	NERDCTL_PATH="$VENDOR_BIN/nerdctl"
	RUNTIME_PATH_PREFIX="$VENDOR_BIN"

	# containerd's CRI plugin defaults to an NRI socket at /var/run/nri/nri.sock,
	# which is root's /run and isn't writable under rootless — this makes CRI
	# (and so containerd startup) fail with "bind: permission denied". NRI has no
	# use here (no Kubernetes/kubelet involved), so disable it outright rather
	# than try to relocate the socket under XDG_RUNTIME_DIR.
	CONTAINERD_CONFIG="$HOME/.config/containerd/config.toml"
	run mkdir -p "$(dirname "$CONTAINERD_CONFIG")"
	if $DRY_RUN; then
		log "[DRY-RUN] would ensure NRI is disabled in $CONTAINERD_CONFIG"
	elif [ -f "$CONTAINERD_CONFIG" ] && grep -qF '[plugins."io.containerd.nri.v1.nri"]' "$CONTAINERD_CONFIG"; then
		log "containerd config already has an NRI section at $CONTAINERD_CONFIG (leaving as-is)"
	else
		printf '\n[plugins."io.containerd.nri.v1.nri"]\n  disable = true\n' >>"$CONTAINERD_CONFIG"
		log "disabled NRI in $CONTAINERD_CONFIG"
	fi

	# containerd-rootless-setuptool.sh generates containerd.service without a PATH
	# override, but its ExecStart (containerd-rootless.sh) execs a bare
	# "rootlesskit" by name — that only resolves if VENDOR_BIN is on PATH, which
	# it isn't under the user manager's default environment. Pin it via drop-in
	# rather than relying on ambient shell PATH (absent for linger-only accounts
	# with no real login session).
	CONTAINERD_DROPIN_DIR="$HOME/.config/systemd/user/containerd.service.d"
	run mkdir -p "$CONTAINERD_DROPIN_DIR"
	if $DRY_RUN; then
		log "[DRY-RUN] would write $CONTAINERD_DROPIN_DIR/path-override.conf (PATH=$VENDOR_BIN:...)"
	else
		cat >"$CONTAINERD_DROPIN_DIR/path-override.conf" <<EOF
[Service]
Environment=PATH=$VENDOR_BIN:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
EOF
	fi
	run systemctl --user daemon-reload

	if systemctl --user is-active containerd.service >/dev/null 2>&1; then
		log "containerd.service already running"
	else
		log "running vendored containerd-rootless-setuptool.sh install"
		if $DRY_RUN; then
			log "[DRY-RUN] would run: PATH=$VENDOR_BIN:/usr/sbin:/sbin:/usr/bin:/bin $VENDOR_BIN/containerd-rootless-setuptool.sh install"
		else
			PATH="$VENDOR_BIN:/usr/sbin:/sbin:/usr/bin:/bin" "$VENDOR_BIN/containerd-rootless-setuptool.sh" install
		fi
	fi
else
	NERDCTL_PATH="$(command -v nerdctl || true)"
	[ -n "$NERDCTL_PATH" ] || fail "nerdctl not found on PATH. Install rootless nerdctl per docs/deploy.md §1, or run this script next to a nerdctl-full-linux-*.tar.gz bundle for offline mode."
	RUNTIME_PATH_PREFIX="$(dirname "$NERDCTL_PATH")"
	"$NERDCTL_PATH" info >/dev/null 2>&1 || fail "nerdctl found at $NERDCTL_PATH but 'nerdctl info' failed — is rootless containerd running?"
	log "using existing nerdctl at $NERDCTL_PATH"
fi

[ -n "$NERDCTL_OVERRIDE" ] && { NERDCTL_PATH="$NERDCTL_OVERRIDE"; RUNTIME_PATH_PREFIX="$(dirname "$NERDCTL_OVERRIDE")"; }

# ── Phase 3: install orchestrator binaries ──────────────────────────────────

# Noted before it is created: see check_orchestrator_in_step.
DATA_DIR_EXISTED=true
[ -d "$DATA_DIR" ] || DATA_DIR_EXISTED=false
run mkdir -p "$HOME/.local/bin" "$DATA_DIR"
$DRY_RUN || save_ldap
if [ -n "${LOKI_PASSWORD:-}" ] && ! $DRY_RUN; then
	(umask 077 && printf '%s\n' "$LOKI_PASSWORD" >"$LOKI_PASSWORD_FILE")
	chmod 600 "$LOKI_PASSWORD_FILE"
fi
# A running service keeps the code it started with, so note which binaries
# differ from the ones installed: those services are restarted further down.
ORCH_CHANGED=false
PROXYD_CHANGED=false
file_sum() { sha256sum "$1" 2>/dev/null | awk '{print $1}'; }
for bin in orchestrator ctl proxyd; do
	[ -f "$SCRIPT_DIR/$bin" ] || fail "$bin binary not found next to install.sh"
	if [ "$(file_sum "$SCRIPT_DIR/$bin")" != "$(file_sum "$HOME/.local/bin/$bin")" ]; then
		[ "$bin" != orchestrator ] || ORCH_CHANGED=true
		[ "$bin" != proxyd ] || PROXYD_CHANGED=true
	fi
	run install -m755 "$SCRIPT_DIR/$bin" "$HOME/.local/bin/$bin"
done
log "installed orchestrator, ctl, proxyd to ~/.local/bin"

# ── Phase 4: systemd --user units ───────────────────────────────────────────

TOPOLOGY_FLAGS=""
if $BOOTSTRAP; then
	TOPOLOGY_FLAGS="--bootstrap"
elif [ -n "$JOIN" ]; then
	TOPOLOGY_FLAGS="--join $JOIN"
	[ -n "$JOIN_TOKEN" ] && TOPOLOGY_FLAGS="$TOPOLOGY_FLAGS --join-token $JOIN_TOKEN"
fi
[ -n "$ADMIN_TOKEN" ] && TOPOLOGY_FLAGS="$TOPOLOGY_FLAGS --admin-token $ADMIN_TOKEN"

unit_value() {
	[ -n "$1" ] && printf '%s' "$1" || printf '""'
}

RUNTIME_FLAGS=""
[ -n "$DATA_ADDR" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --data-addr $(unit_value "$DATA_ADDR")"
RUNTIME_FLAGS="$RUNTIME_FLAGS --registry-addr $(unit_value "$REGISTRY_ADDR")"
RUNTIME_FLAGS="$RUNTIME_FLAGS --ingressd-http $(unit_value "$INGRESSD_HTTP") --ingressd-https $(unit_value "$INGRESSD_HTTPS")"
$INGRESSD_PROXY_PROTOCOL || RUNTIME_FLAGS="$RUNTIME_FLAGS --ingressd-proxy-protocol=false"
RUNTIME_FLAGS="$RUNTIME_FLAGS$(ldap_flags)"
$MESH && RUNTIME_FLAGS="$RUNTIME_FLAGS --mesh --mesh-listen-port $MESH_LISTEN_PORT"
$MESH && [ -n "$MESH_CIDR" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --mesh-cidr $MESH_CIDR"
[ -n "$MESH_ENDPOINT" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --mesh-endpoint $MESH_ENDPOINT"
# Kept across re-runs: losing it would cut off a peer behind NAT.
if $MESH && { $MESH_ROAMING || grep -qs -- ' --mesh-roaming' "$UNIT_FILE"; }; then
	RUNTIME_FLAGS="$RUNTIME_FLAGS --mesh-roaming"
fi
RUNTIME_FLAGS="$RUNTIME_FLAGS --mesh-backend $MESH_BACKEND"
$WEB_TLS && RUNTIME_FLAGS="$RUNTIME_FLAGS --web-tls"
[ -n "$WEB_TLS_CERT" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --web-tls-cert $WEB_TLS_CERT"
[ -n "$WEB_TLS_KEY" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --web-tls-key $WEB_TLS_KEY"
[ -n "$LOKI_URL" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --loki-url $LOKI_URL"
[ -n "$LOKI_USERNAME" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --loki-username $LOKI_USERNAME"
[ -n "$LOKI_PASSWORD_FILE" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --loki-password-file $LOKI_PASSWORD_FILE"
[ -n "$LOKI_TENANT" ] && RUNTIME_FLAGS="$RUNTIME_FLAGS --loki-tenant $LOKI_TENANT"

# No PrivateTmp=: in a user service it runs the process in a namespace of its own,
# and on Ubuntu 24.04 and Debian 13 nsenter into rootlesskit then fails with
# "Operation not permitted", so the orchestrator exits at its nerdctl probe.
render_orchestrator_unit() {
	cat <<EOF
[Unit]
Description=Container Orchestrator Node
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment=PATH=$RUNTIME_PATH_PREFIX:/usr/sbin:/sbin:/usr/bin:/bin

ExecStart=$HOME/.local/bin/orchestrator \\
  --nerdctl $NERDCTL_PATH \\
  --containerd-addr $CONTAINERD_ADDR \\
  --namespace $NAMESPACE \\
  --node-id $NODE_ID \\
  --grpc-addr $GRPC_ADDR \\
  --raft-addr $RAFT_ADDR \\
  --data-dir $DATA_DIR \\
  --web-addr $WEB_ADDR \\
  --ingress-addr $(unit_value "$INGRESS_ADDR") \\
  --ingress-tls-addr $(unit_value "$INGRESS_TLS_ADDR") \\
	--dns-addr $DNS_ADDR $RUNTIME_FLAGS $TOPOLOGY_FLAGS

Restart=on-failure
RestartSec=5s
TimeoutStopSec=30s

StandardOutput=journal
StandardError=journal
SyslogIdentifier=orchestrator

NoNewPrivileges=yes

[Install]
WantedBy=default.target
EOF
}

render_proxyd_unit() {
	cat <<EOF
[Unit]
Description=Service Proxy and DNS (svc.local)
After=network-online.target orchestrator.service
Requires=orchestrator.service
Wants=network-online.target

[Service]
Type=simple

ExecStart=$HOME/.local/bin/proxyd \\
  --config $DATA_DIR/proxy/config.json \\
  --node-id $NODE_ID

Restart=on-failure
RestartSec=3s
TimeoutStopSec=15s

StandardOutput=journal
StandardError=journal
SyslogIdentifier=proxyd

NoNewPrivileges=yes

[Install]
WantedBy=default.target
EOF
}

# services_to_restart ORCH_CHANGED PROXYD_CHANGED prints the services that must
# be restarted for a new binary or unit to take effect. proxyd requires
# orchestrator, so a new orchestrator restarts both.
services_to_restart() {
	if [ "$1" = true ]; then
		echo "orchestrator proxyd"
	elif [ "$2" = true ]; then
		echo "proxyd"
	fi
}

# active_services prints " name name " for the services running right now.
active_services() {
	local svc out=" "
	for svc in orchestrator proxyd; do
		if systemctl --user is-active --quiet "$svc.service" 2>/dev/null; then
			out="$out$svc "
		fi
	done
	echo "$out"
}

# restart_changed_services ACTIVE_BEFORE ORCH_CHANGED PROXYD_CHANGED restarts
# the services that were already running and whose binary or unit changed.
# A service that was not running is started by enable --now instead. With
# --no-restart it only says what to run.
restart_changed_services() {
	local active="$1" svc list=()
	for svc in $(services_to_restart "$2" "$3"); do
		case "$active" in
		*" $svc "*) list+=("$svc.service") ;;
		esac
	done
	[ "${#list[@]}" -gt 0 ] || return 0
	if $NO_RESTART; then
		warn "${list[*]} keep running the old version until restarted: systemctl --user restart ${list[*]}"
		return 0
	fi
	log "restarting ${list[*]} to run the new version"
	run systemctl --user restart "${list[@]}"
}

# check_orchestrator_in_step ACTIVE_BEFORE ORCH_CHANGED DATA_DIR_EXISTED: stops
# when the orchestrator is running but its data directory did not exist. With
# its unit unchanged, nothing here would restart it, so it would go on running
# on state that was deleted under it, while the installer set up everything
# else around a data directory the process never uses.
check_orchestrator_in_step() {
	case "$1" in *" orchestrator "*) ;; *) return 0 ;; esac
	[ "$2" != true ] || return 0 # a changed unit restarts it further down
	[ "$3" != true ] || return 0
	local msg="the orchestrator is running, but its data directory $DATA_DIR did not exist. It was probably removed while the orchestrator ran, so the running process still holds the old cluster state, which is gone from disk. Stop the services, then run the installer again to start afresh: systemctl --user stop proxyd orchestrator"
	if $DRY_RUN; then warn "$msg"; else fail "$msg"; fi
}

install_unit_if_changed() {
	local name="$1" content="$2" path="$HOME/.config/systemd/user/$1"
	mkdir -p "$(dirname "$path")"
	if [ -f "$path" ] && [ "$(cat "$path")" = "$content" ]; then
		log "$name unchanged"
		return 1
	fi
	if $DRY_RUN; then
		log "[DRY-RUN] would write $path"
		return 0
	fi
	printf '%s\n' "$content" >"$path"
	log "wrote $path"
	return 0
}

# A host HAProxy forwarding to ingressd without send-proxy gets every request
# refused while all workloads show as running, so say so now.
check_proxy_protocol() { # haproxy_cfg ingressd_listen_list
	local cfg="$1" ports bad
	ports="$(printf '%s' "$2" | tr ',' '\n' | sed 's/.*://' | paste -sd'|' -)"
	if [ ! -r "$cfg" ]; then
		$UPGRADE || return 0
		warn "ingressd requires the PROXY protocol. If a proxy forwards to it, its server lines need send-proxy-v2 (or re-run with --no-ingressd-proxy-protocol). Check with: ctl doctor"
		return 0
	fi
	# send-proxy on a default-server line covers the server lines after it.
	grep -Eq '^[[:space:]]*default-server[[:space:]].*send-proxy' "$cfg" && return 0
	bad="$(grep -E "^[[:space:]]*server[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]*:($ports)([[:space:]]|\$)" "$cfg" | grep -Ev '[[:space:]]send-proxy' || true)"
	[ -n "$bad" ] || return 0
	warn "ingressd requires the PROXY protocol, but these lines in $cfg do not send it, so requests will fail:
$bad
  Add send-proxy-v2 to each and reload (sudo systemctl reload haproxy), or re-run with --no-ingressd-proxy-protocol."
}

CHANGED=false
if install_unit_if_changed orchestrator.service "$(render_orchestrator_unit)"; then CHANGED=true; ORCH_CHANGED=true; fi
if install_unit_if_changed proxyd.service "$(render_proxyd_unit)"; then CHANGED=true; PROXYD_CHANGED=true; fi

ACTIVE_BEFORE="$(active_services)"
check_orchestrator_in_step "$ACTIVE_BEFORE" "$ORCH_CHANGED" "$DATA_DIR_EXISTED"
if $CHANGED || ! systemctl --user is-enabled orchestrator.service >/dev/null 2>&1; then
	run systemctl --user daemon-reload
fi
# enable --now starts a stopped service but leaves a running one alone.
run systemctl --user enable --now orchestrator.service
run systemctl --user enable --now proxyd.service
restart_changed_services "$ACTIVE_BEFORE" "$ORCH_CHANGED" "$PROXYD_CHANGED"

if $INGRESSD_PROXY_PROTOCOL; then
	check_proxy_protocol "${HAPROXY_CONFIG:-/etc/haproxy/haproxy.cfg}" "$INGRESSD_HTTP,$INGRESSD_HTTPS"
fi

# ── OpenBao (bootstrap node only, when bundled) ─────────────────────────────

OPENBAO_BUNDLE="$(find "$SCRIPT_DIR" -maxdepth 1 -name 'openbao-linux-*.tar.gz' | head -1)"
# A re-run without --bootstrap still counts if this node already has OpenBao.
if [ -n "$OPENBAO_BUNDLE" ] && ! $SKIP_OPENBAO && { $BOOTSTRAP || [ -d "$DATA_DIR/openbao" ]; }; then
	bao_web="$(web_dial_addr)"
	bao_args=(--data-dir "$DATA_DIR" --web-port "${bao_web##*:}")
	[ -n "${OPENBAO_ADDR:-$DATA_ADDR}" ] && bao_args+=(--addr "${OPENBAO_ADDR:-$DATA_ADDR}")
	$WEB_TLS && bao_args+=(--web-tls)
	interactive || bao_args+=(--no-prompt)
	# A console bound to one address is not reachable over loopback.
	case "${bao_web%:*}" in
	""|0.0.0.0|"[::]") ;;
	*) bao_args+=(--web-host "${bao_web%:*}") ;;
	esac
	run bash "$SCRIPT_DIR/install-openbao.sh" "${bao_args[@]}"
fi

# ── Phase 5: summary ─────────────────────────────────────────────────────────

if $DRY_RUN; then
	log "dry run complete — no changes were made"
	exit 0
fi

DETECTED_IP="${DATA_ADDR:-$(hostname -I 2>/dev/null | awk '{print $1}')}"
GRPC_PORT="${GRPC_ADDR##*:}"
WEB_SCHEME=http
$WEB_TLS && WEB_SCHEME=https
WEB_URL=""
IFS=, read -ra WEB_LIST <<<"$WEB_ADDR"
for web in "${WEB_LIST[@]}"; do
	port="${web##*:}"
	case "${web%:*}" in
	127.0.0.1|localhost|"[::1]")
		url="$WEB_SCHEME://127.0.0.1:$port on this node; from elsewhere: ssh -L $port:127.0.0.1:$port $USER@${DETECTED_IP:-<this-node-ip>}" ;;
	""|0.0.0.0|"[::]") url="$WEB_SCHEME://${DETECTED_IP:-<this-node-ip>}:$port" ;;
	*) url="$WEB_SCHEME://$web" ;;
	esac
	WEB_URL="$WEB_URL${WEB_URL:+$'\n               '}$url"
done

cat <<EOF

==> Orchestrator installed and started.

Node ID:       $NODE_ID
Data dir:      $DATA_DIR
Admin token:   $DATA_DIR/admin-token
Join string:   $DATA_DIR/join-string  (token@certificate-pin; share with operators adding nodes)
Web console:   $WEB_URL
               (user: admin, password in $DATA_DIR/web-password)

Check status:
  export ORCHESTRATOR_TOKEN=\$(cat $DATA_DIR/admin-token)
  $HOME/.local/bin/ctl --server ${DETECTED_IP:-<this-node-ip>}:${GRPC_PORT} status

To add another node, on that machine run:
  ./install.sh --node-id nodeN --join ${DETECTED_IP:-<this-node-ip>}:${GRPC_PORT}
It asks for the join token and the admin token. On this node they are in
  $DATA_DIR/join-string
  $DATA_DIR/admin-token

Logs:
  journalctl --user -u orchestrator -f
  journalctl --user -u proxyd -f
EOF
