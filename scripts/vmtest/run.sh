#!/usr/bin/env bash
# vmtest/run.sh — install the orchestrator from the installer zip on a fresh
# VM and check that it comes up. Needs qemu-system-x86_64, qemu-img,
# genisoimage, ssh and /dev/kvm; no root, no libvirt.
#
#   scripts/vmtest/run.sh [path/to/orchestrator-installer-*.zip]
#
# Env: DISTRO=debian12 (default) | debian13 | ubuntu2404
#      KEEP=1     leave the VM running afterwards (ssh command is printed)
#      INSTALL_ARGS='--mesh'  extra install.sh flags
#      SCRIPTS_FROM_TREE=0  use the zip's own scripts (default: overlay install.sh,
#                           prepare-host.sh and install-openbao.sh from this checkout)
#      BOOT_ONLY=1  boot the VM, print how to ssh in, and stop (implies KEEP=1)
#      MEM=4096 CPUS=4 DISK=20G SSH_PORT=2222
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
cache="${XDG_CACHE_HOME:-$HOME/.cache}/orchestrator-vmtest"
work="$cache/run-$$"
DISTRO="${DISTRO:-debian12}"
MEM="${MEM:-4096}" CPUS="${CPUS:-4}" DISK="${DISK:-20G}" SSH_PORT="${SSH_PORT:-2222}"

log()  { printf '\033[1m[vmtest]\033[0m %s\n' "$*"; }
fail() { printf '\033[1;31m[vmtest][FAIL]\033[0m %s\n' "$*" >&2; exit 1; }

for t in qemu-system-x86_64 qemu-img genisoimage ssh scp ssh-keygen curl; do
	command -v "$t" >/dev/null || fail "missing $t"
done
[ -w /dev/kvm ] || fail "/dev/kvm is not writable"

case "$DISTRO" in
debian12)
	base_url=https://cloud.debian.org/images/cloud/bookworm/latest
	image=debian-12-genericcloud-amd64.qcow2
	sums=SHA512SUMS; algo=sha512sum ;;
debian13)
	base_url=https://cloud.debian.org/images/cloud/trixie/latest
	image=debian-13-genericcloud-amd64.qcow2
	sums=SHA512SUMS; algo=sha512sum ;;
ubuntu2404)
	base_url=https://cloud-images.ubuntu.com/noble/current
	image=noble-server-cloudimg-amd64.img
	sums=SHA256SUMS; algo=sha256sum ;;
*) fail "unknown DISTRO $DISTRO" ;;
esac

zip="${1:-}"
if [ -z "$zip" ]; then
	zip="$(ls "$repo"/dist/orchestrator-installer-*-linux-amd64.zip 2>/dev/null | sort -V | tail -1 || true)"
fi
[ -f "$zip" ] || fail "no installer zip; run 'make installer' or pass one"
log "installer: $zip"

mkdir -p "$cache" "$work"
pidfile="$work/qemu.pid"
cleanup() {
	if [ "${KEEP:-0}" = 1 ]; then
		log "VM left running (pid $(cat "$pidfile" 2>/dev/null)); stop with: kill \$(cat $pidfile)"
		return
	fi
	[ -f "$pidfile" ] && kill "$(cat "$pidfile")" 2>/dev/null || true
	rm -rf "$work"
}
trap cleanup EXIT

# Base image: downloaded once, checked against the distro's published sums.
if [ ! -f "$cache/$image" ]; then
	log "downloading $image"
	curl -fL --retry 3 -o "$cache/$image.tmp" "$base_url/$image"
	curl -fsSL "$base_url/$sums" -o "$cache/$sums.$DISTRO"
	want="$(awk -v f="$image" '$2==f || $2=="*"f {print $1}' "$cache/$sums.$DISTRO")"
	[ -n "$want" ] || fail "no checksum for $image"
	got="$($algo "$cache/$image.tmp" | cut -d' ' -f1)"
	[ "$want" = "$got" ] || { rm -f "$cache/$image.tmp"; fail "checksum mismatch for $image"; }
	mv "$cache/$image.tmp" "$cache/$image"
fi

[ -f "$cache/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -f "$cache/id_ed25519"
pub="$(cat "$cache/id_ed25519.pub")"

# Disk is a throwaway overlay; the cached base image is never written.
qemu-img create -q -f qcow2 -b "$cache/$image" -F qcow2 "$work/disk.qcow2" "$DISK"

cat >"$work/user-data" <<EOF
#cloud-config
users:
  - name: tester
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    ssh_authorized_keys: ["$pub"]
EOF
printf 'instance-id: vmtest-%s\nlocal-hostname: vmtest\n' "$$" >"$work/meta-data"
genisoimage -quiet -output "$work/seed.iso" -volid cidata -joliet -rock "$work/user-data" "$work/meta-data"

log "booting $DISTRO ($CPUS cpu, ${MEM}M) on ssh port $SSH_PORT"
qemu-system-x86_64 -enable-kvm -cpu host -smp "$CPUS" -m "$MEM" \
	-drive file="$work/disk.qcow2",if=virtio -drive file="$work/seed.iso",if=virtio,media=cdrom \
	-netdev user,id=n0,hostfwd=tcp:127.0.0.1:"$SSH_PORT"-:22 -device virtio-net-pci,netdev=n0 \
	-display none -serial file:"$work/console.log" -daemonize -pidfile "$pidfile"

sshopts=(-i "$cache/id_ed25519" -p "$SSH_PORT" -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null
	-o LogLevel=ERROR -o ConnectTimeout=5 -o IdentitiesOnly=yes -o IdentityAgent=none)
vm()  { ssh "${sshopts[@]}" tester@127.0.0.1 "$@"; }
orch() { ssh "${sshopts[@]}" orch@127.0.0.1 "$@"; }
# install.sh shows OpenBao's unseal keys on /dev/tty and waits for "saved".
# The VM is thrown away, so the harness answers for it.
orchtty() { printf 'saved\n' | ssh -tt "${sshopts[@]}" orch@127.0.0.1 "$@"; }

log "waiting for ssh"
for _ in $(seq "${SSH_WAIT:-120}"); do vm true 2>/dev/null && break; sleep 3; done
vm true 2>/dev/null || { tail -30 "$work/console.log" >&2; fail "VM never accepted ssh"; }
vm 'cloud-init status --wait' >/dev/null || true
if [ "${BOOT_ONLY:-0}" = 1 ]; then
	KEEP=1
	log "booted; ssh -i $cache/id_ed25519 -p $SSH_PORT tester@127.0.0.1  (stop: kill \$(cat $pidfile))"
	exit 0
fi

log "copying installer"
scp -i "$cache/id_ed25519" -P "$SSH_PORT" -o IdentitiesOnly=yes -o IdentityAgent=none -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
	"$zip" tester@127.0.0.1:/tmp/installer.zip

if [ "${SCRIPTS_FROM_TREE:-1}" = 1 ]; then
	log "overlaying install.sh, prepare-host.sh, install-openbao.sh from this checkout"
	scp -i "$cache/id_ed25519" -P "$SSH_PORT" -o IdentitiesOnly=yes -o IdentityAgent=none -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR \
		"$repo/scripts/install.sh" "$repo/scripts/prepare-host.sh" "$repo/scripts/install-openbao.sh" "$repo/scripts/uninstall.sh" tester@127.0.0.1:/tmp/
	overlay='cp /tmp/install.sh /tmp/prepare-host.sh /tmp/install-openbao.sh /tmp/uninstall.sh .'
else
	overlay=true
fi

log "prepare-host.sh (root, one-time)"
vm 'sudo apt-get update -qq && sudo apt-get install -y -qq unzip >/dev/null &&
	rm -rf /tmp/inst && mkdir /tmp/inst && cd /tmp/inst && unzip -q /tmp/installer.zip &&
	cd orchestrator-installer-* && '"$overlay"' && sudo bash prepare-host.sh orch &&
	sudo install -d -m 700 -o orch -g orch /home/orch/.ssh &&
	echo "'"$pub"'" | sudo tee /home/orch/.ssh/authorized_keys >/dev/null &&
	sudo chown orch:orch /home/orch/.ssh/authorized_keys && sudo chmod 600 /home/orch/.ssh/authorized_keys &&
	sudo cp -r /tmp/inst/orchestrator-installer-* /home/orch/installer && sudo chown -R orch:orch /home/orch/installer'

log "install.sh --bootstrap (as orch, real ssh login)"
if ! orchtty "cd ~/installer && bash install.sh --bootstrap --non-interactive ${INSTALL_ARGS:-}" | tee "$work/install.out"; then
	log "install.sh failed; orchestrator journal:"
	orch 'systemctl --user status orchestrator.service --no-pager -l | head -20; journalctl --user -u orchestrator.service -n 40 --no-pager' >&2 || true
	log "kernel AppArmor messages:"
	vm 'sudo dmesg | grep -i -E "apparmor.*(DENIED|denied)" | tail -8; cat /proc/sys/kernel/apparmor_restrict_unprivileged_userns 2>/dev/null' >&2 || true
	fail "install.sh failed"
fi

check() { # description, command run as orch
	if orch "$2" >/dev/null 2>&1; then log "ok   $1"; else printf '\033[1;31m[vmtest] FAIL\033[0m %s\n' "$1" >&2; failed=1; fi
}
failed=0
check "orchestrator.service active" 'systemctl --user is-active orchestrator.service'
check "containerd.service active"   'systemctl --user is-active containerd.service'
check "proxyd.service active"       'systemctl --user is-active proxyd.service'
check "web console answers"         'curl -fsS -o /dev/null http://127.0.0.1:7948/'
check "nerdctl can run a container" '~/.local/share/orchestrator/vendor/nerdctl-full/bin/nerdctl info'

log "re-running install.sh (must be idempotent)"
orchtty 'cd ~/installer && bash install.sh --bootstrap --non-interactive' >"$work/rerun.out" 2>&1 \
	&& log "ok   re-run succeeded" || { tail -20 "$work/rerun.out" >&2; failed=1; }

log "uninstall.sh, then install again on the clean account"
if orch 'cd ~/installer && bash uninstall.sh --yes' >"$work/uninstall.out" 2>&1; then log "ok   uninstall ran"; else failed=1; fi
cat "$work/uninstall.out"
for svc in orchestrator proxyd openbao containerd; do
	check "$svc.service is gone" "! systemctl --user cat $svc.service"
done
check "no files are left behind" 'for p in ~/.local/share/orchestrator ~/.local/share/containerd ~/.local/share/nerdctl ~/.local/bin/orchestrator ~/.local/bin/ctl ~/.local/bin/proxyd ~/.local/bin/bao; do [ ! -e "$p" ] || exit 1; done'
check "no processes are left"    '! pgrep -u "$(id -u)" -x "containerd|rootlesskit|orchestrator|proxyd|bao"'
orchtty 'cd ~/installer && bash install.sh --bootstrap --non-interactive' >"$work/reinstall.out" 2>&1 \
	&& log "ok   install after uninstall" || { tail -20 "$work/reinstall.out" >&2; failed=1; }
check "orchestrator.service active again" 'systemctl --user is-active orchestrator.service'
check "nerdctl works again"               '~/.local/share/orchestrator/vendor/nerdctl-full/bin/nerdctl info'

if [ "$failed" = 0 ]; then log "PASS"; else
	orch 'journalctl --user -u orchestrator.service -n 30 --no-pager' >&2 || true
	fail "one or more checks failed"
fi
if [ "${KEEP:-0}" = 1 ]; then log "ssh -i $cache/id_ed25519 -p $SSH_PORT orch@127.0.0.1"; fi
