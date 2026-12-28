#!/usr/bin/env bash
# Workload mTLS integration tests against real HAProxy and rootless nerdctl.
#
#   scripts/test-mtls.sh haproxy   rendered configurations in real HAProxy,
#                                  inside an image that has it (loopback only)
#   scripts/test-mtls.sh live      a disposable single node with the mesh: real
#                                  containers, networks, proxies and DNS
#
# "live" needs rootless nerdctl, and dist/orchestrator-full and dist/ctl built
# with the proxy image (make mtlsproxy-image dist/orchestrator-full dist/ctl).
# It uses its own namespace, data directory and ports, and never reads your ctl
# contexts. It does not test a second host.
set -uo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD
WORK=$(mktemp -d "${TMPDIR:-/tmp}/mtls-test.XXXXXX")
NS=${NS:-mtls-test}
SOCK=${CONTAINERD_ADDRESS:-$XDG_RUNTIME_DIR/containerd/containerd.sock}
N="nerdctl --address $SOCK --namespace $NS"
passed=0 failed=0

check() { # check DESCRIPTION COMMAND...
  local what=$1; shift
  if "$@" >/dev/null 2>&1; then passed=$((passed + 1)); echo "PASS  $what"
  else failed=$((failed + 1)); echo "FAIL  $what"; fi
}
summary() { echo; echo "$passed passed, $failed failed"; [ "$failed" = 0 ]; }

haproxy_tests() {
  local image=${HAPROXY_TEST_IMAGE:-}
  [ -n "$image" ] || { echo "set HAPROXY_TEST_IMAGE to an image containing haproxy (haproxy:3.0-alpine or a built ingressd image)"; exit 2; }
  CGO_ENABLED=0 go test -c -o "$WORK/wlmtls.test" ./internal/wlmtls || exit 1
  nerdctl --namespace "$NS" run --rm --user 0:0 -v "$WORK:/t:ro" --entrypoint /t/wlmtls.test "$image" -test.v -test.run HAProxy
}

IP=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')
ctl() { HOME=$WORK/home ORCHESTRATOR_TOKEN=$(cat "$WORK/data/admin-token") "$ROOT/dist/ctl" --server 127.0.0.1:27946 --server-pin "$PIN" "$@"; }
# The reply to one raw TCP connection made from inside an application container.
call() { $N exec "$1" sh -c "(sleep 1) | timeout 5 nc $2 $3" 2>/dev/null; }
answers() { call "$1" "$2" "$3" | grep -q "hello-from-$4"; }
# Fails if the container itself cannot be reached, which would prove nothing.
refused() { $N exec "$1" true && ! call "$1" "$2" "$3" | grep -q hello; }
# A plaintext client on the mesh that is not a workload: it can reach every mesh
# IP, as another node could. An application's private network may not.
outsider() { $N run --rm --network mesh0 alpine:3.20 sh -c "(sleep 1) | timeout 5 nc $1 9000" 2>/dev/null; }
outsider_reads() { outsider "$1" | grep -q "hello-from-$2"; }
# Only meaningful once outsider_reads has succeeded against an open service.
outsider_refused() { ! outsider "$1" | grep -q hello; }
enforcement() { ctl --json mtls status | python3 -I -c 'import json,sys
print(*[r["enforcement"] for s in json.load(sys.stdin)["services"] if s["service"]==sys.argv[1] for r in s["replicas"]])' "$1"; }
wait_for() { local i; for i in $(seq 90); do "$@" >/dev/null 2>&1 && return 0; sleep 2; done; return 1; }
is() { [ "$(enforcement "$1")" = "$2" ]; }
mesh_ip() { python3 -I -c 'import json,sys
for o in json.load(open(sys.argv[1]))["outbound"]:
    if o["name"]==sys.argv[2]: print(o["servers"][0]["address"].split(":")[0])' "$WORK/data/mtls/replicas/checkout/config/config.json" "$1"; }

live_tests() {
  mkdir -p "$WORK/data" "$WORK/home"
  "$ROOT/dist/orchestrator-full" --data-dir "$WORK/data" --namespace "$NS" --node-id mtls-test \
    --grpc-addr 127.0.0.1:27946 --raft-addr 127.0.0.1:27947 --registry-addr 127.0.0.1:25000 \
    --web-addr 127.0.0.1:27948 --data-addr "$IP" --dns-addr "$IP:25353" --ingress-addr "" --ingressd-http "" \
    --mesh --mesh-listen-port 51998 >"$WORK/node.log" 2>&1 &
  NODE=$!
  trap cleanup EXIT
  trap "exit 1" INT TERM
  wait_for grep -q 'orchestrator running' "$WORK/node.log" || { echo "node did not start; see $WORK/node.log"; exit 1; }
  PIN=$(grep -o 'pin=sha256:[0-9a-f]*' "$WORK/node.log" | head -1 | cut -d= -f2)
  wait_for ctl nodes || { echo "node is not answering"; exit 1; }
  wait_for grep -q 'mesh container network enabled' "$WORK/node.log" || { echo "the mesh did not come up"; exit 1; }

  local n
  for n in payments reports; do
    ctl run --name $n -p 9000 alpine:3.20 sh -c "exec nc -lk -s 0.0.0.0 -p 9000 -e echo hello-from-$n" >/dev/null
  done
  ctl run --name checkout alpine:3.20 sleep 100000 >/dev/null
  for n in checkout payments reports; do check "$n is enforced" wait_for is $n enforced; done
  ctl mtls policy payments --callers checkout >/dev/null

  check "authorized call" wait_for answers checkout payments.mesh 9000 payments
  check "second destination on the same port" wait_for answers checkout reports.mesh 9000 reports
  check "unauthorized workload denied" refused reports payments.mesh 9000
  check "receiver logged the caller" sh -c "$N logs payments.mtls 2>&1 | grep -q 'caller=\"checkout\".*authz=allow'"
  check "receiver logged the denial" sh -c "$N logs payments.mtls 2>&1 | grep -q 'caller=\"reports\".*authz=deny'"
  local pip port
  pip=$(mesh_ip payments.mesh)
  port=$($N port payments.mtls 9000 | head -1)
  check "plaintext to the real mesh IP" outsider_refused "$pip"
  check "plaintext to the published port" sh -c "[ -n '$port' ] && ! curl -s -m 4 --http0.9 http://$port/ | grep -q hello"
  check "application cannot see keys" sh -c "$N exec payments true && ! $N exec payments ls /etc/mtls /run/mtls"

  $N kill payments.mtls >/dev/null 2>&1
  check "no plaintext fallback while the proxy is down" refused checkout payments.mesh 9000
  check "proxy recovers" wait_for answers checkout payments.mesh 9000 payments
  $N restart -t 1 payments >/dev/null 2>&1
  check "application restart recovers" wait_for answers checkout payments.mesh 9000 payments

  # A replaced proxy may have a new mesh address.
  sleep 10
  pip=$(mesh_ip payments.mesh)
  ctl mtls policy payments --opt-out >/dev/null
  # This is also the control showing the outsider can reach the mesh IP at all.
  check "opt-out accepts plaintext" wait_for outsider_reads "$pip" payments
  check "opted-out service still calls with its identity" sh -c "$N logs reports.mtls 2>&1 | grep -q 'caller=\"checkout\"'"
  ctl mtls policy payments --opt-out=false >/dev/null
  check "re-enforcing closes plaintext" wait_for outsider_refused "$pip"
  ctl mtls set --prohibit-opt-out >/dev/null
  check "prohibition refuses an opt-out" sh -c "! HOME=$WORK/home ORCHESTRATOR_TOKEN=\$(cat $WORK/data/admin-token) $ROOT/dist/ctl --server 127.0.0.1:27946 --server-pin $PIN mtls policy payments --opt-out"
  check "prohibition refuses lowering the mode" sh -c "! HOME=$WORK/home ORCHESTRATOR_TOKEN=\$(cat $WORK/data/admin-token) $ROOT/dist/ctl --server 127.0.0.1:27946 --server-pin $PIN mtls set --mode off"
  ctl mtls set --prohibit-opt-out=false >/dev/null

  check "roll back to off" ctl mtls set --mode permissive --wait
  ctl mtls set --mode off --wait >/dev/null
  check "calls work with mTLS off" wait_for answers checkout payments.mesh 9000 payments
  check "off to strict is refused" sh -c "! HOME=$WORK/home ORCHESTRATOR_TOKEN=\$(cat $WORK/data/admin-token) $ROOT/dist/ctl --server 127.0.0.1:27946 --server-pin $PIN mtls set --mode strict"
  check "upgrade through permissive" ctl mtls set --mode permissive --wait
  check "then strict" ctl mtls set --mode strict --wait
  check "authorized call after the upgrade" wait_for answers checkout payments.mesh 9000 payments
  local dns
  dns=$($N exec checkout nslookup example.com 2>&1)
  echo "$dns" | sed 's/^/      /'
  check "unrelated DNS still resolves" sh -c "echo '$dns' | grep -A4 '^Name:' | grep -q '^Address'"
  echo "      control, a container without a proxy:"
  $N run --rm alpine:3.20 nslookup example.com 2>&1 | sed 's/^/      /'
}

# Removes only what this run created. The work directory is left for reading.
cleanup() {
  local id
  for id in $(ctl --json ps 2>/dev/null | python3 -I -c 'import json,sys
for w in json.load(sys.stdin).get("workloads",[]): print(w["id"])'); do ctl rm "$id" >/dev/null 2>&1; done
  sleep 20
  kill "$NODE" 2>/dev/null; wait "$NODE" 2>/dev/null
  $N stop meshrouterd >/dev/null 2>&1
  $N rm meshrouterd >/dev/null 2>&1
  summary
  echo "node log and data: $WORK   (left in place; containers left, if any: $N ps -a)"
  [ "$failed" = 0 ] || exit 1
}

case ${1:-} in
  haproxy) haproxy_tests ;;
  live) live_tests ;;
  *) echo "usage: $0 haproxy|live"; exit 2 ;;
esac
