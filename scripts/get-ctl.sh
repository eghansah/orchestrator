#!/usr/bin/env bash
# get-ctl.sh — install ctl, the command-line client, from the latest release.
#
#   curl -fsSL https://raw.githubusercontent.com/eghansah/orchestrator/main/scripts/get-ctl.sh | bash
#
# This is for a laptop or a workstation that drives a cluster. It installs one
# file and needs no root, no container runtime and no running services. To run a
# node, use get.sh instead.
#
# Then connect it to a node and sign in:
#   ctl login --server HOST:PORT
#
# Environment:
#   ORCHESTRATOR_VERSION   release tag to install (default: the latest)
#   INSTALL_DIR            where to put ctl (default: ~/.local/bin)
#   ORCHESTRATOR_BASE_URL  directory holding the release's ctl files and
#                          checksums.sha256, for a mirror
#
# The release's checksum catches a damaged download. It comes from the same
# release as the file, so it does not prove who published it.
set -euo pipefail

REPO="https://github.com/eghansah/orchestrator"

log()  { printf '[get-ctl.sh] %s\n' "$*"; }
warn() { printf '[get-ctl.sh][WARN] %s\n' "$*" >&2; }
fail() { printf '[get-ctl.sh][FAIL] %s\n' "$*" >&2; exit 1; }

fetch() { curl -fL --retry 3 --proto '=https,file' --proto-redir '=https' "$@"; }

# sha256_of FILE: Linux has sha256sum, macOS has shasum.
sha256_of() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1" | awk '{print $1}'
	else
		shasum -a 256 "$1" | awk '{print $1}'
	fi
}

# Everything runs from main, called on the last line, so that a download cut
# short runs nothing.
main() {
	local version="${ORCHESTRATOR_VERSION:-}" os arch name base dir want got dest
	local install_dir="${INSTALL_DIR:-${HOME:?HOME is not set}/.local/bin}"

	case "$(uname -s)" in
		Linux) os=linux ;;
		Darwin) os=darwin ;;
		*) fail "only Linux and macOS are packaged (this is $(uname -s))" ;;
	esac
	case "$(uname -m)" in
		x86_64 | amd64) arch=amd64 ;;
		aarch64 | arm64) arch=arm64 ;;
		*) fail "no ctl build for $(uname -m)" ;;
	esac
	for cmd in curl awk mktemp; do
		command -v "$cmd" >/dev/null 2>&1 || fail "$cmd is required"
	done
	command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 ||
		fail "sha256sum or shasum is required"

	if [ -z "$version" ]; then
		version="$(fetch -sS -o /dev/null -w '%{url_effective}' "$REPO/releases/latest")"
		version="${version##*/}"
	fi
	case "$version" in
		v[0-9]*) ;;
		*) fail "could not work out the release version (got '$version')" ;;
	esac
	case "$version" in
		*[!A-Za-z0-9._-]*) fail "unexpected characters in the release version '$version'" ;;
	esac
	base="${ORCHESTRATOR_BASE_URL:-$REPO/releases/download/$version}"
	name="ctl-$version-$os-$arch"

	dir="$(mktemp -d "${TMPDIR:-/tmp}/ctl-get.XXXXXX")"
	# shellcheck disable=SC2064
	trap "rm -rf '$dir'" EXIT

	log "downloading $name"
	fetch -sS -o "$dir/checksums.sha256" "$base/checksums.sha256" ||
		fail "could not fetch the checksums for $version"
	want="$(awk -v f="$name" '$2 == f {print $1}' "$dir/checksums.sha256")"
	[ -n "$want" ] ||
		fail "release $version has no ctl build for $os/$arch. Releases before the standalone client carry ctl only inside orchestrator-$version-linux-<arch>.tar.gz; or set ORCHESTRATOR_VERSION to a newer release"
	fetch -sS -o "$dir/$name" "$base/$name"
	got="$(sha256_of "$dir/$name")"
	[ "$got" = "$want" ] || fail "checksum mismatch for $name; nothing installed"
	chmod +x "$dir/$name"

	mkdir -p "$install_dir"
	dest="$install_dir/ctl"
	if [ -e "$dest" ]; then
		log "replacing the ctl in $install_dir"
	fi
	# Copy beside the target, then rename, so a running ctl is never half-written.
	cp "$dir/$name" "$dest.new"
	mv -f "$dest.new" "$dest"

	log "installed $("$dest" version 2>/dev/null || echo "$version") to $dest"
	case ":$PATH:" in
		*":$install_dir:"*) ;;
		*) warn "$install_dir is not on your PATH; add it, or run $dest directly" ;;
	esac
	log "next: ctl login --server HOST:PORT"
}

main "$@"
