#!/usr/bin/env bash
# Two orchestrator nodes in two local VMs: the mesh and workload mTLS across
# hosts. Needs KVM, qemu, genisoimage and ssh; no root on this machine.
#
#   scripts/test-two-node.sh run    boot, test, delete the VMs
#   scripts/test-two-node.sh keep   the same, leaving the VMs up
#   scripts/test-two-node.sh down   delete VMs left by "keep"
#
# It downloads nothing on this machine. Put these in $VMTEST_DL first
# (default ~/.cache/orchestrator-vmtest/mtls/dl):
#   debian-13-genericcloud-amd64.qcow2    cloud.debian.org/images/cloud/trixie
#   nerdctl-full-*-linux-amd64.tar.gz     github.com/containerd/nerdctl/releases
# The VMs themselves install uidmap, iptables and dbus-user-session from Debian
# mirrors and pull alpine:3.20.
#
# ORCHESTRATOR, CTL and PROXYD name the binaries under test (defaults in dist/).
# ORCHESTRATOR must embed the meshrouterd and mtlsproxy images built from this
# tree: an older meshrouterd image tests the old router.
# NODE_FLAGS adds orchestrator flags, for example --mesh-roaming.
# MESH_ONLY=1 stops after the mesh checks, for a build without workload mTLS.
set -uo pipefail
cd "$(dirname "$0")/.."
ORCHESTRATOR=${ORCHESTRATOR:-dist/orchestrator-full} CTL=${CTL:-dist/ctl} PROXYD=${PROXYD:-dist/proxyd}
DL=${VMTEST_DL:-$HOME/.cache/orchestrator-vmtest/mtls/dl}
W=${VMTEST_DIR:-$HOME/.cache/orchestrator-vmtest/two-node}
passed=0 failed=0

say() { echo; echo "== $*"; }
check() { # check DESCRIPTION COMMAND...
  local what=$1; shift
  if "$@" >/dev/null 2>&1; then passed=$((passed + 1)); echo "PASS  $what"
  else failed=$((failed + 1)); echo "FAIL  $what"; fi
}
die() { echo "error: $*" >&2; exit 1; }
wait_for() { local i; for i in $(seq 45); do "$@" >/dev/null 2>&1 && return 0; sleep 2; done; return 1; }

# on N COMMAND: run it in VM N.
on() { local n=$1; shift
  ssh -i "$W/key" -p "222$n" -o IdentitiesOnly=yes -o StrictHostKeyChecking=no \
    -o UserKnownHostsFile="$W/known_hosts" -o LogLevel=ERROR orch@127.0.0.1 "$@"; }
ENV='export XDG_RUNTIME_DIR=/run/user/$(id -u) PATH=$PATH:/usr/local/bin:/usr/sbin:/sbin;'
nerd() { local n=$1; shift; on "$n" "$ENV nerdctl --namespace orchestrator $*"; }
# Writes must reach the leader, which may be either node.
ctl() { on 1 "for i in 1 2; do out=\$(ORCHESTRATOR_TOKEN=\$(cat token) ./ctl --server 10.77.0.\$i:7946 --server-pin \$(cat pin\$i) $* 2>&1); rc=\$?; case \$out in *'not the leader'*) ;; *) break ;; esac; done; printf '%s\n' \"\$out\"; exit \$rc"; }

down() {
  local n p
  for n in 1 2; do
    p=$(cat "$W/vm$n.pid" 2>/dev/null) || continue
    grep -q "two-node-$n" "/proc/$p/cmdline" 2>/dev/null || continue
    kill "$p"
    # The next run needs its ports.
    while [ -d "/proc/$p" ]; do sleep 0.2; done
  done
  rm -rf "$W"
}

boot() {
  local n base tools lan
  base=$(ls "$DL"/debian-13-genericcloud-amd64.qcow2 2>/dev/null) || die "no Debian cloud image in $DL"
  tools=$(ls "$DL"/nerdctl-full-*-linux-amd64.tar.gz 2>/dev/null | tail -1); [ -n "$tools" ] || die "no nerdctl-full archive in $DL"
  for n in "$ORCHESTRATOR" "$CTL" "$PROXYD"; do [ -x "$n" ] || die "missing binary $n"; done
  [ -e "$W" ] && die "$W exists; run \"$0 down\" first"
  mkdir -p "$W"; ssh-keygen -q -t ed25519 -N '' -f "$W/key"
  for n in 1 2; do
    mkdir "$W/seed$n"
    printf 'instance-id: n%s\nlocal-hostname: node%s\n' $n $n >"$W/seed$n/meta-data"
    cat >"$W/seed$n/network-config" <<E
version: 2
ethernets:
  wan: {match: {macaddress: "52:54:00:0a:00:0$n"}, dhcp4: true}
  lan: {match: {macaddress: "52:54:00:0b:00:0$n"}, addresses: [10.77.0.$n/24]}
E
    cat >"$W/seed$n/user-data" <<E
#cloud-config
users:
  - name: orch
    shell: /bin/bash
    sudo: ALL=(ALL) NOPASSWD:ALL
    ssh_authorized_keys: ["$(cat "$W/key.pub")"]
package_update: true
packages: [uidmap, iptables, dbus-user-session]
write_files:
  - path: /etc/systemd/system/user@.service.d/delegate.conf
    content: |
      [Service]
      Delegate=cpu cpuset io memory pids
E
    genisoimage -quiet -output "$W/seed$n.iso" -volid cidata -joliet -rock "$W/seed$n"/*
    qemu-img create -q -f qcow2 -b "$(realpath "$base")" -F qcow2 "$W/disk$n.qcow2" 20G
    lan=listen=127.0.0.1:23456; [ $n = 2 ] && lan=connect=127.0.0.1:23456
    # The first network avoids 10.0.2.0/24, which rootless containers use.
    qemu-system-x86_64 -name two-node-$n -enable-kvm -cpu host -smp 4 -m 4096 -display none \
      -daemonize -pidfile "$W/vm$n.pid" -serial "file:$W/console$n.log" \
      -drive "file=$W/disk$n.qcow2,if=virtio" -drive "file=$W/seed$n.iso,media=cdrom,readonly=on" \
      -netdev "user,id=wan,net=192.168.76.0/24,hostfwd=tcp:127.0.0.1:222$n-:22" \
      -device "virtio-net-pci,netdev=wan,mac=52:54:00:0a:00:0$n" \
      -netdev "socket,id=lan,$lan" -device "virtio-net-pci,netdev=lan,mac=52:54:00:0b:00:0$n" || die "qemu did not start"
    sleep 1
  done
  for n in 1 2; do
    say "preparing node$n"
    wait_for on $n true || die "node$n is not reachable; see $W/console$n.log"
    on $n 'cloud-init status --wait' >/dev/null || die "node$n: cloud-init failed"
    on $n 'cat > tools.tar.gz' <"$tools"
    on $n 'cat > orchestrator; chmod +x orchestrator' <"$ORCHESTRATOR"
    on $n 'cat > ctl; chmod +x ctl' <"$CTL"
    on $n 'cat > proxyd; chmod +x proxyd' <"$PROXYD"
    on $n "$ENV"' set -e
      sudo tar xzf tools.tar.gz -C /usr/local
      sudo loginctl enable-linger orch; sudo systemctl daemon-reload; sudo systemctl restart user@$(id -u)
      containerd-rootless-setuptool.sh install >containerd-setup.log 2>&1
      nerdctl run --rm alpine:3.20 true' || die "node$n: rootless containerd did not come up"
  done
}

start_node() { # start_node N FLAGS...
  local n=$1; shift
  on $n "$ENV systemd-run --user --quiet --collect --unit=orch -p StandardOutput=append:\$HOME/orch.log -p StandardError=append:\$HOME/orch.log -E PATH=\$PATH \$HOME/orchestrator \
    --data-dir \$HOME/data --node-id node$n --grpc-addr 10.77.0.$n:7946 --raft-addr 10.77.0.$n:7947 --data-addr 10.77.0.$n \
    --dns-addr 10.77.0.$n:15353 --ingress-addr '' --ingressd-http '' --mesh ${NODE_FLAGS:-} $*"
}
pin() { on $1 'grep -o "pin=sha256:[0-9a-f]*" orch.log | head -1 | cut -d= -f2'; }

cluster() {
  local n token join
  say "forming the cluster"
  start_node 1 --bootstrap
  wait_for on 1 'grep -q "orchestrator running" orch.log && test -s data/join-token' || die "node1 did not start"
  token=$(on 1 'cat data/admin-token'); join=$(on 1 'cat data/join-token')
  printf %s "$token" | on 2 'mkdir -p data; cat > data/admin-token; chmod 600 data/admin-token'
  start_node 2 --join 10.77.0.1:7946 --join-token "$join"
  wait_for on 2 'grep -q "orchestrator running" orch.log' || die "node2 did not join"
  printf %s "$token" | on 1 'cat > token; chmod 600 token'
  for n in 1 2; do pin $n | on 1 "cat > pin$n"; done
  for n in 1 2; do
    wait_for on $n 'test -s data/proxy/config.json' || die "node$n wrote no proxy config"
    on $n "$ENV systemd-run --user --quiet --collect --unit=proxyd \$HOME/proxyd --config \$HOME/data/proxy/config.json --node-id node$n"
  done
}

# The workloads: one server, and two replicas each of an authorized client and
# another, so that whichever node the server is on, one of each is remote.
deploy() {
  say "deploying"
  ctl "run --name payments -p 9000 --wait alpine:3.20 sh -c 'exec nc -lk -s 0.0.0.0 -p 9000 -e echo hello-from-payments'" | tail -1
  ctl "run --name client --replicas 2 --wait alpine:3.20 sleep 100000" | tail -1
  ctl "run --name intruder --replicas 2 --wait alpine:3.20 sleep 100000" | tail -1
  ctl "service create --name payments --fqdn payments --port 9000" | tail -1
}
# Which node runs a replica.
node_of() { ctl ps | awk -v name="$1" '$5==name {sub("node","",$2); print $2}'; }
call() { nerd "$(node_of $1)" "exec $1 sh -c '(sleep 1) | timeout 6 nc $2 $3'" 2>/dev/null; }
answers() { call "$@" | grep -q hello-from-payments; }
# Fails if the caller cannot be run at all, which would prove nothing.
refused() { nerd "$(node_of $1)" "exec $1 true" >/dev/null 2>&1 && ! call "$@" | grep -q hello; }
# A plaintext client on the mesh that is no workload, on node N.
outsider() { nerd $1 "run --rm --network mesh0 alpine:3.20 sh -c '(sleep 1) | timeout 6 nc $2 9000'" 2>/dev/null; }
outsider_reads() { outsider "$@" | grep -q hello; }
outsider_refused() { ! outsider_reads "$@"; }
mesh_ip() { local n; n=$(node_of client-0)
  on "$n" "python3 -c 'import json
print([o for o in json.load(open(\"data/mtls/replicas/client-0/config/config.json\"))[\"outbound\"] if o[\"name\"]==\"payments.mesh\"][0][\"servers\"][0][\"address\"].split(\":\")[0])'"; }

tests() {
  local c port ip n
  port=$(ctl "service list" | awk '$2=="payments" {print $3}')
  say "the mesh, without mTLS (server on node$(node_of payments))"
  for c in client-0 client-1; do
    check "$c on node$(node_of $c): payments.mesh" wait_for answers $c payments.mesh 9000
    check "$c on node$(node_of $c): payments.svc.local" wait_for answers $c payments.svc.local "$port"
  done
  [ -n "${MESH_ONLY:-}" ] && return

  say "enabling mTLS"
  check "permissive" ctl "mtls set --mode permissive --wait"
  check "strict" ctl "mtls set --mode strict --wait"
  for c in client-0 client-1; do
    check "$c: payments.mesh over mTLS" wait_for answers $c payments.mesh 9000
  done

  say "authorization"
  ctl "mtls policy payments --callers client" >/dev/null
  for c in intruder-0 intruder-1; do check "$c is refused" wait_for refused $c payments.mesh 9000; done
  for c in client-0 client-1; do
    check "$c is allowed" wait_for answers $c payments.mesh 9000
    check "$c is allowed by service name" wait_for answers $c payments.svc.local "$port"
  done

  say "plaintext"
  ctl "mtls policy payments --opt-out" >/dev/null
  ip=$(mesh_ip)
  # The control: without it a refusal could be a network that never worked.
  for n in 1 2; do check "opted out, an outsider on node$n reads it" wait_for outsider_reads $n "$ip"; done
  ctl "mtls policy payments --opt-out=false" >/dev/null
  for n in 1 2; do check "enforced, an outsider on node$n is refused" wait_for outsider_refused $n "$ip"; done

  say "prohibition"
  ctl "mtls set --prohibit-opt-out" >/dev/null
  check "an opt-out is refused" opt_out_refused
}
# ctl exits non-zero here, so its output is matched outside a pipeline.
opt_out_refused() { [[ $(ctl "mtls policy payments --opt-out") == *prohibits* ]]; }

case ${1:-} in
  run | keep)
    [ "$1" = run ] && trap down EXIT
    trap 'exit 1' INT TERM
    boot; cluster; deploy; tests
    echo; echo "$passed passed, $failed failed"
    [ "$failed" = 0 ] ;;
  down) down ;;
  *) echo "usage: $0 run|keep|down"; exit 2 ;;
esac
