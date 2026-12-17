#!/usr/bin/env bash
# get.sh — download the latest release from GitHub, check it, and run its installer.
# nerdctl and OpenBao are downloaded from their own projects and checked against
# the checksums below.
#
#   curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get.sh | sudo bash
#
# Arguments are passed to install.sh:  ... | sudo bash -s -- --join node1:7946 ...
#
# With sudo, it prepares the host and installs for a dedicated user ("orch").
# The orchestrator itself never runs as root. Without sudo, it installs for
# you, on a host that is already prepared.
#
# Environment:
#   ORCHESTRATOR_VERSION   release tag to install (default: the latest)
#   ORCHESTRATOR_USER      user to install for when run with sudo (default: orch)
#   ORCHESTRATOR_BASE_URL  directory holding the release's tarball and
#                          checksums.sha256, for a mirror
#
# The release's checksum catches a damaged download. It comes from the same
# release as the tarball, so it does not prove who published it.
set -euo pipefail

REPO="https://github.com/eghansah/orchestrator"

# Keep in step with the Makefile and mk/*-checksums.mk (scripts/get_test.go).
NERDCTL_VERSION="2.3.4"
NERDCTL_SHA256="40a80a6eec6fc4f225473a87946c2098821b6ec31becef0120c8a50d7b4e432c"
OPENBAO_VERSION="2.7.3"
OPENBAO_SHA256="131df9a21cf3dd2dff47107110b369c9974cbdaa482bcbc723b81b3403c68ecd"

log()  { printf '[get.sh] %s\n' "$*"; }
fail() { printf '[get.sh][FAIL] %s\n' "$*" >&2; exit 1; }

fetch() { curl -fL --retry 3 --proto '=https,file' --proto-redir '=https' "$@"; }

# verify FILE SHA256
verify() {
	[ -n "$2" ] && printf '%s  %s\n' "$2" "$1" | sha256sum -c --quiet - ||
		fail "checksum mismatch for ${1##*/}; nothing installed"
}

installed_for() { [ -f "$1/.config/systemd/user/orchestrator.service" ]; }

# Everything runs from main, called on the last line, so that a download cut
# short runs nothing.
main() {
	local version="${ORCHESTRATOR_VERSION:-}" user="${ORCHESTRATOR_USER:-orch}"
	local base name home="" dir args=("$@")

	[ "$(uname -s)" = Linux ] || fail "Linux only"
	[ "$(uname -m)" = x86_64 ] || fail "only x86_64 is packaged; see docs/deploy.md for other machines"
	for cmd in curl sha256sum mktemp tar gzip awk; do
		command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"
	done
	if [ -z "$version" ]; then
		version="$(fetch -sS -o /dev/null -w '%{url_effective}' "$REPO/releases/latest")"
		version="${version##*/}"
	fi
	[[ "$version" =~ ^v[0-9][A-Za-z0-9._-]*$ ]] || fail "could not work out the release version (got '$version')"
	base="${ORCHESTRATOR_BASE_URL:-$REPO/releases/download/$version}"
	name="orchestrator-$version-linux-amd64"

	# /var/tmp: /tmp is often too small for the downloads.
	dir="$(mktemp -d "${TMPDIR:-/var/tmp}/orchestrator-get.XXXXXX")"
	# shellcheck disable=SC2064
	trap "rm -rf '$dir'" EXIT

	log "downloading $name"
	fetch -o "$dir/checksums.sha256" "$base/checksums.sha256" ||
		fail "release $version has no checksums; set ORCHESTRATOR_VERSION to another"
	fetch -o "$dir/$name.tar.gz" "$base/$name.tar.gz"
	verify "$dir/$name.tar.gz" "$(awk -v f="$name.tar.gz" '$2 == f {print $1}' "$dir/checksums.sha256")"
	tar -xzf "$dir/$name.tar.gz" -C "$dir"
	[ -f "$dir/$name/prepare-host.sh" ] ||
		fail "release $version is too old for this script; see docs/install.md"

	log "downloading nerdctl $NERDCTL_VERSION and OpenBao $OPENBAO_VERSION (about 350 MB)"
	fetch -o "$dir/$name/nerdctl-full-linux-amd64.tar.gz" \
		"https://github.com/containerd/nerdctl/releases/download/v$NERDCTL_VERSION/nerdctl-full-$NERDCTL_VERSION-linux-amd64.tar.gz"
	verify "$dir/$name/nerdctl-full-linux-amd64.tar.gz" "$NERDCTL_SHA256"
	fetch -o "$dir/$name/openbao-linux-amd64.tar.gz" \
		"https://github.com/openbao/openbao/releases/download/v$OPENBAO_VERSION/openbao_${OPENBAO_VERSION}_linux_amd64.tar.gz"
	verify "$dir/$name/openbao-linux-amd64.tar.gz" "$OPENBAO_SHA256"

	if [ "$(id -u)" -eq 0 ]; then
		[ "$user" != root ] || fail "ORCHESTRATOR_USER must not be root"
		if [ -n "${SUDO_USER:-}" ] && [ "$SUDO_USER" != "$user" ] &&
			installed_for "$(getent passwd "$SUDO_USER" | cut -d: -f6)"; then
			fail "$SUDO_USER already has an install: run this again without sudo to upgrade it"
		fi
		home="$(getent passwd "$user" | cut -d: -f6 || true)"
		# Preparing restarts the user's services, so only do it once.
		if [ -z "$home" ] || ! installed_for "$home"; then
			bash "$dir/$name/prepare-host.sh" "$user"
			home="$(getent passwd "$user" | cut -d: -f6)"
		fi
		chown -R "$user" "$dir"
	else
		home="$HOME"
	fi

	# With no terminal to ask at, a first install with no cluster to join starts
	# one.
	if ! { (: </dev/tty) 2>/dev/null; } && ! installed_for "$home" &&
		[[ " $* " != *" --join "* && " $* " != *" --bootstrap "* ]]; then
		args=(--bootstrap "${args[@]}")
	fi

	local run=(bash "$dir/$name/install.sh" "${args[@]}")
	if [ "$(id -u)" -eq 0 ]; then
		local runtime
		runtime="/run/user/$(id -u "$user")"
		run=(runuser -u "$user" -- env "HOME=$home" "USER=$user" "LOGNAME=$user"
			"XDG_RUNTIME_DIR=$runtime" "DBUS_SESSION_BUS_ADDRESS=unix:path=$runtime/bus" "${run[@]}")
		cd "$home"
	fi
	# stdin is this script when piped, so take answers from the terminal.
	if (: </dev/tty) 2>/dev/null; then
		"${run[@]}" </dev/tty
	else
		"${run[@]}"
	fi
}

main "$@"
