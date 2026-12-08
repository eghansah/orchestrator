#!/usr/bin/env bash
# prepare-host.sh — one-time root setup of a new box, before install.sh.
#   sudo bash prepare-host.sh <user>
# Creates <user> if missing, installs the OS packages rootless containers need,
# and configures subuid/subgid, cgroup delegation and lingering. Packages come
# from the host's configured repositories (on an air-gapped box, a local mirror
# or install media); they are not bundled.
set -euo pipefail

log()  { printf '[prepare-host] %s\n' "$*"; }
fail() { printf '[prepare-host][FAIL] %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || fail "run as root: sudo bash prepare-host.sh <user>"
TARGET="${1:-}"
[ -n "$TARGET" ] && [ "$TARGET" != root ] || fail "usage: sudo bash prepare-host.sh <non-root user>"

if ! id "$TARGET" >/dev/null 2>&1; then
	useradd -m -s /bin/bash "$TARGET"
	log "created user $TARGET (set a password or SSH key before logging in)"
fi

# command:debian-package:rhel-package
missing_deb=() missing_rpm=()
for spec in newuidmap:uidmap:shadow-utils newgidmap:uidmap:shadow-utils \
	iptables:iptables:iptables-nft openssl:openssl:openssl curl:curl:curl \
	tar:tar:tar unzip:unzip:unzip; do
	IFS=: read -r cmd deb rpm <<<"$spec"
	command -v "$cmd" >/dev/null 2>&1 && continue
	missing_deb+=("$deb")
	missing_rpm+=("$rpm")
done

if command -v apt-get >/dev/null 2>&1; then
	dpkg -s dbus-user-session >/dev/null 2>&1 || missing_deb+=(dbus-user-session)
	if [ "${#missing_deb[@]}" -gt 0 ]; then
		log "installing: ${missing_deb[*]}"
		apt-get install -y "${missing_deb[@]}" || fail "could not install ${missing_deb[*]}; make them available from a mirror or media and re-run"
	fi
elif command -v dnf >/dev/null 2>&1; then
	if [ "${#missing_rpm[@]}" -gt 0 ]; then
		log "installing: ${missing_rpm[*]}"
		dnf install -y "${missing_rpm[@]}" || fail "could not install ${missing_rpm[*]}; make them available from a mirror or media and re-run"
	fi
else
	fail "neither apt-get nor dnf found; only Debian/Ubuntu and RHEL-family hosts are supported"
fi

# Next free 65536-wide range above every existing allocation.
next_range() {
	awk -F: 'BEGIN{m=100000} $2+$3>m{m=$2+$3} END{print m"-"m+65535}' "$1"
}
touch /etc/subuid /etc/subgid
if ! grep -q "^$TARGET:" /etc/subuid; then
	usermod --add-subuids "$(next_range /etc/subuid)" "$TARGET"
fi
if ! grep -q "^$TARGET:" /etc/subgid; then
	usermod --add-subgids "$(next_range /etc/subgid)" "$TARGET"
fi
log "subuid/subgid OK"

mkdir -p /etc/systemd/system/user@.service.d
printf '[Service]\nDelegate=cpu cpuset io memory pids\n' >/etc/systemd/system/user@.service.d/delegate.conf
systemctl daemon-reload
log "cgroup delegation configured"

# Ubuntu 23.10+ blocks unprivileged user namespaces unless an AppArmor profile
# allows the binary. This matches install.sh's default --data-dir.
if [ "$(cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null || echo 0)" = 1 ]; then
	home="$(getent passwd "$TARGET" | cut -d: -f6)"
	rootlesskit="$home/.local/share/orchestrator/vendor/nerdctl-full/bin/rootlesskit"
	cat >"/etc/apparmor.d/orchestrator-rootlesskit-$TARGET" <<APPARMOR
abi <abi/4.0>,
include <tunables/global>

"$rootlesskit" flags=(unconfined) {
  userns,
}
APPARMOR
	apparmor_parser -r "/etc/apparmor.d/orchestrator-rootlesskit-$TARGET"
	log "AppArmor profile added for $rootlesskit"
fi

loginctl enable-linger "$TARGET"
# Restart the user manager so it picks up the delegated controllers.
systemctl restart "user@$(id -u "$TARGET").service"
log "done. Now log in as $TARGET directly (ssh, not su/sudo) and run: bash install.sh --bootstrap"
