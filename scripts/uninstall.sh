#!/usr/bin/env bash
# uninstall.sh — removes what install.sh put into this user's home directory.
# It never uses root: the user account, OS packages, subuid/subgid, cgroup
# delegation, lingering and any AppArmor profile stay.
set -euo pipefail

log()  { printf '[uninstall] %s\n' "$*"; }
warn() { printf '[uninstall][WARN] %s\n' "$*" >&2; }
fail() { printf '[uninstall][FAIL] %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<'EOF'
Usage: uninstall.sh [options]

Removes the orchestrator from this user: its services, containers, volumes,
images, data directory (including OpenBao and its secrets), binaries and the
container runtime that install.sh set up. This cannot be undone.

  --dry-run        Show what would be removed; change nothing
  --yes            Do not ask for confirmation (needed without a terminal)
  --keep-data      Keep the data directory and the volumes. Services,
                   containers and binaries are still removed
  --data-dir DIR   Data directory (default: the installed service's, else
                   ~/.local/share/orchestrator)
  -h, --help       Show this help

A runtime that holds containers or volumes of your own (another nerdctl
namespace) is kept. ~/.config/orchestrator (ctl's saved logins) is kept.
EOF
}

DRY_RUN=false YES=false KEEP_DATA=false DATA_DIR=""
while [ $# -gt 0 ]; do
	case "$1" in
	--dry-run) DRY_RUN=true; shift ;;
	--yes) YES=true; shift ;;
	--keep-data) KEEP_DATA=true; shift ;;
	--data-dir) [ $# -ge 2 ] || fail "--data-dir needs a folder"; DATA_DIR="$2"; shift 2 ;;
	-h | --help) usage; exit 0 ;;
	*) fail "unknown argument: $1 (see --help)" ;;
	esac
done

[ "$(id -u)" -ne 0 ] || fail "run as the user that installed the orchestrator, not as root"
[ -n "${HOME:-}" ] && [ "$HOME" != / ] || fail "HOME is not set"
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"

UNIT_DIR="$HOME/.config/systemd/user"
previous() { # value of an option in the installed orchestrator unit
	[ -f "$UNIT_DIR/orchestrator.service" ] || return 0
	sed -n "s/.*$1 \([^ \"]*\).*/\1/p" "$UNIT_DIR/orchestrator.service" | head -n1
}

[ -n "$DATA_DIR" ] || DATA_DIR="$(previous --data-dir)"
[ -n "$DATA_DIR" ] || DATA_DIR="$HOME/.local/share/orchestrator"
DATA_DIR="${DATA_DIR%/}"
NAMESPACE="$(previous --namespace)"
NAMESPACE="${NAMESPACE:-orchestrator}"

# The runtime is the installer's if containerd's PATH drop-in points into the
# vendored bundle. A runtime the user set up themselves is never removed.
DROPIN="$UNIT_DIR/containerd.service.d/path-override.conf"
OWN_RUNTIME=false VENDOR_BIN=""
if [ -f "$DROPIN" ] && grep -q '/vendor/nerdctl-full/bin' "$DROPIN"; then
	OWN_RUNTIME=true
	VENDOR_BIN="$(sed -n 's/^Environment=PATH=\([^:]*\).*/\1/p' "$DROPIN" | head -n1)"
fi
[ -z "$VENDOR_BIN" ] || PATH="$VENDOR_BIN:$PATH"

NERDCTL="$(previous --nerdctl)"
[ -x "$NERDCTL" ] || NERDCTL="$(command -v nerdctl || true)"

# Refuse to delete a folder that is not one of ours.
if [ -d "$DATA_DIR" ] && ! $KEEP_DATA; then
	case "$DATA_DIR" in
	/*) ;;
	*) fail "--data-dir must be an absolute path" ;;
	esac
	[ "$DATA_DIR" != "$HOME" ] && [ "$DATA_DIR" != / ] || fail "refusing to delete $DATA_DIR"
	found=false
	for marker in node.crt admin-token raft vendor/nerdctl-full openbao; do
		[ ! -e "$DATA_DIR/$marker" ] || found=true
	done
	$found || [ -z "$(ls -A "$DATA_DIR")" ] || fail "$DATA_DIR does not look like an orchestrator data directory; check --data-dir"
fi

run() {
	if $DRY_RUN; then log "[DRY-RUN] would run: $*"; return 0; fi
	"$@"
}

# Files written from inside containers belong to subordinate user IDs, which
# only a user namespace (rootlesskit) can delete.
remove_tree() {
	local path
	for path in "$@"; do
		[ -e "$path" ] || [ -L "$path" ] || continue
		if $DRY_RUN; then log "[DRY-RUN] would delete $path"; continue; fi
		if command -v rootlesskit >/dev/null 2>&1; then
			rootlesskit rm -rf -- "$path" >/dev/null 2>&1 || true
		fi
		rm -rf -- "$path" 2>/dev/null || true
		if [ -e "$path" ]; then
			warn "could not delete all of $path; remove the rest with: sudo rm -rf $path"
		else
			log "deleted $path"
		fi
	done
}

if ! $DRY_RUN && ! $YES; then
	[ -t 0 ] || fail "no terminal to confirm on; pass --yes"
	echo "This removes the orchestrator for user $(id -un):"
	echo "  services and containers (your applications stop)"
	if $KEEP_DATA; then
		echo "  binaries; the data directory and volumes are kept"
	else
		echo "  volumes, images and $DATA_DIR, including OpenBao's secrets"
		echo "It cannot be undone."
	fi
	read -r -p 'Type "remove" to continue: ' answer
	[ "$answer" = remove ] || fail "nothing was removed"
fi

# The orchestrator first, or it would recreate what is removed below.
for svc in proxyd orchestrator openbao; do
	[ -f "$UNIT_DIR/$svc.service" ] || continue
	run systemctl --user disable --now "$svc.service" || warn "could not stop $svc.service"
done

# The runtime must be up to remove containers, and to see who else uses it.
RUNTIME_UP=false
if [ -n "$NERDCTL" ] && [ -x "$NERDCTL" ]; then
	$DRY_RUN || [ ! -f "$UNIT_DIR/containerd.service" ] || systemctl --user start containerd.service 2>/dev/null || true
	"$NERDCTL" namespace ls -q >/dev/null 2>&1 && RUNTIME_UP=true
fi

nc() { "$NERDCTL" -n "$NAMESPACE" "$@"; }
SHARED=false
if $RUNTIME_UP; then
	while read -r ns; do
		[ -n "$ns" ] && [ "$ns" != "$NAMESPACE" ] || continue
		if [ -n "$("$NERDCTL" -n "$ns" ps -aq 2>/dev/null)$("$NERDCTL" -n "$ns" volume ls -q 2>/dev/null)" ]; then
			SHARED=true
			warn "nerdctl namespace \"$ns\" has containers or volumes of its own: the container runtime is kept"
		fi
	done < <("$NERDCTL" namespace ls -q)

	for id in $(nc ps -aq); do
		run nc rm -f "$id" >/dev/null || warn "could not remove container $id"
	done
	if ! $KEEP_DATA; then
		for v in $(nc volume ls -q); do run nc volume rm -f "$v" >/dev/null || warn "could not remove volume $v"; done
		for i in $(nc images -q | sort -u); do run nc rmi -f "$i" >/dev/null || true; done
		# The built-in networks refuse removal, which is expected.
		for n in $(nc network ls -q); do run nc network rm "$n" >/dev/null 2>&1 || true; done
	fi
elif ! $OWN_RUNTIME; then
	warn "nerdctl is not answering; containers and volumes in namespace \"$NAMESPACE\" were not removed"
fi

REMOVE_RUNTIME=false
if $OWN_RUNTIME && ! $SHARED; then
	# A vendored nerdctl that is still there but not answering cannot say who
	# else uses the runtime. One that is gone serves nobody.
	if $RUNTIME_UP || [ ! -x "$VENDOR_BIN/nerdctl" ]; then
		REMOVE_RUNTIME=true
	else
		warn "the container runtime is not answering, so it is kept; start it (systemctl --user start containerd) and run this again"
		SHARED=true
	fi
fi

if $REMOVE_RUNTIME; then
	run systemctl --user disable --now containerd.service || warn "could not stop containerd.service"
	run rm -rf "$UNIT_DIR/containerd.service" "$UNIT_DIR/containerd.service.d"
	for link in "$HOME"/.local/lib/cni/*; do
		[ -L "$link" ] || continue
		case "$(readlink "$link")" in */vendor/nerdctl-full/*) run rm -f "$link" ;; esac
	done
	# Only if it holds nothing but what install.sh added.
	config="$HOME/.config/containerd/config.toml"
	if [ -f "$config" ] && [ "$(grep -v '^[[:space:]]*$' "$config")" = '[plugins."io.containerd.nri.v1.nri"]
  disable = true' ]; then
		run rm -f "$config"
	fi
	$KEEP_DATA || remove_tree "$HOME/.local/share/containerd" "$HOME/.local/share/nerdctl" "$HOME/.config/cni"
fi

for svc in proxyd orchestrator openbao; do
	[ ! -f "$UNIT_DIR/$svc.service" ] || run rm -f "$UNIT_DIR/$svc.service"
done
run systemctl --user daemon-reload || true
run systemctl --user reset-failed || true

for bin in orchestrator ctl proxyd bao; do
	[ ! -f "$HOME/.local/bin/$bin" ] || run rm -f "$HOME/.local/bin/$bin"
done

# A kept runtime may be the vendored one, which lives in the data directory.
if ! $KEEP_DATA && [ -d "$DATA_DIR" ]; then
	if $OWN_RUNTIME && ! $REMOVE_RUNTIME; then
		for entry in "$DATA_DIR"/* "$DATA_DIR"/.[!.]*; do
			[ "$entry" = "$DATA_DIR/vendor" ] || remove_tree "$entry"
		done
		log "kept $DATA_DIR/vendor, which the container runtime runs from"
	else
		remove_tree "$DATA_DIR"
	fi
fi

marker="# added by orchestrator install.sh"
for rcfile in "$HOME/.bashrc" "$HOME/.bash_profile" "$HOME/.profile"; do
	[ -f "$rcfile" ] && grep -qF "$marker" "$rcfile" || continue
	run sed -i "/^$marker\$/,+1d" "$rcfile"
done

if $DRY_RUN; then
	log "dry run: nothing was changed"
else
	log "done. Left in place (they need root): the user account, OS packages, subuid/subgid,"
	log "cgroup delegation, lingering, and any AppArmor profile in /etc/apparmor.d."
fi
