#!/usr/bin/env bash
# Proves with real traffic that isolation blocks, spares bystanders, and undoes cleanly.
# Needs `make cluster deploy` first. Takes about a minute.
if [ "${BASH_SOURCE[0]:-}" != "$0" ]; then
  echo "Run this script directly, not with 'source': it could not clean up after itself."
  return 1
fi

set -euo pipefail
cd "$(dirname "$0")"

k() { kubectl --context "kind-${CLUSTER:-tyk-sre}" "$@"; }
TOOL=deploy/tyk-sre-tool-controller-manager
failures=0

existing=$(k get workloadisolation,clusternetworkpolicy -o name)
if [ -n "$existing" ]; then
  printf 'These would affect the results. Delete them first:\n%s\n' "$existing"
  exit 1
fi

cleanup() {
  k delete workloadisolation verify-isolation verify-isolation-2 --ignore-not-found >/dev/null
  k -n tenant-b delete service verify-nodeport --ignore-not-found >/dev/null
  k -n tenant-a delete pod gateway-host --ignore-not-found --grace-period=0 --force >/dev/null 2>&1
  k -n tyk-sre-tool-system scale "$TOOL" --replicas=1 >/dev/null
}
trap cleanup EXIT

step() { printf '\n%s\n' "$1"; }
pass() { echo "  PASS  $1"; }
fail() { echo "  FAIL  $1"; failures=$((failures + 1)); }

metric() {
  local line; line=$(./metrics.sh | grep -F "${1% *}" || true)
  if [ "$line" = "$1" ]; then pass "metric $line"; else fail "metric is '$line', expected '$1'"; fi
}

# "tenant-a/deploy/gateway" "dashboard.tenant-b"
reaches() { k -n "${1%%/*}" exec "${1#*/}" -- curl -s -o /dev/null -m 2 "http://$2/hostname" 2>/dev/null; }

# Policies take a moment to reach every node, so retry until the result is the expected one.
expect() { # open|blocked source target
  for _ in 1 2 3 4 5; do
    if reaches "$2" "$3"; then actual=open; else actual=blocked; fi
    if [ "$actual" = "$1" ]; then pass "$2 -> $3 is $1"; return; fi
    sleep 1
  done
  fail "$2 -> $3 is $actual, expected $1"
}

A=tenant-a/deploy/gateway
B=tenant-b/deploy/dashboard
A_to_B() { expect "$1" "$A" dashboard.tenant-b; }
B_to_A() { expect "$1" "$B" gateway.tenant-a; }
# agnhost also answers UDP on port 8081.
udp_A_to_B() {
  local ip reply
  ip=$(k -n tenant-b get pod -l app=dashboard -o jsonpath='{.items[0].status.podIP}')
  for _ in 1 2 3 4 5; do
    reply=$(k -n tenant-a exec deploy/gateway -- \
      curl -s -m 8 "http://localhost:8080/dial?request=hostname&protocol=udp&host=$ip&port=8081&tries=1" || true)
    case "$reply" in *dashboard-*) actual=open ;; *) actual=blocked ;; esac
    if [ "$actual" = "$1" ]; then pass "UDP from gateway to dashboard is $1"; return; fi
    sleep 1
  done
  fail "UDP from gateway to dashboard is $actual, expected $1"
}
bystanders() {
  expect open "$A" reports.tenant-b
  expect open "$A" billing.tenant-c
  expect open tenant-c/deploy/billing dashboard.tenant-b
}
isolation() { sed "s/name: contain-gateway/name: $1/" isolation.yaml; }

step "1. Before isolation, everything is connected"
A_to_B open; B_to_A open; udp_A_to_B open; bystanders

step "2. Isolation blocks both directions and nothing else"
isolation verify-isolation | k apply -f - >/dev/null
A_to_B blocked; B_to_A blocked; udp_A_to_B blocked; bystanders
metric "tyk_sre_isolations{state=\"Applied\"} 1"

step "3. Replacement pods are covered"
k -n tenant-b rollout restart deploy/dashboard >/dev/null
k -n tenant-b rollout status deploy/dashboard --timeout=60s >/dev/null
A_to_B blocked; B_to_A blocked

step "4. With two overlapping isolations, removing one keeps the block"
isolation verify-isolation-2 | k apply -f - >/dev/null
k wait --for=condition=PolicyApplied workloadisolation/verify-isolation-2 --timeout=20s >/dev/null
k delete workloadisolation verify-isolation >/dev/null
sleep 3
A_to_B blocked; B_to_A blocked

step "5. Isolation holds, and can be turned off, while the tool is down"
k -n tyk-sre-tool-system scale "$TOOL" --replicas=0 >/dev/null
k -n tyk-sre-tool-system wait --for=delete pod -l control-plane=controller-manager --timeout=30s >/dev/null
A_to_B blocked
k delete workloadisolation verify-isolation-2 >/dev/null
A_to_B open; B_to_A open; bystanders
k -n tyk-sre-tool-system scale "$TOOL" --replicas=1 >/dev/null
k -n tyk-sre-tool-system rollout status "$TOOL" --timeout=60s >/dev/null

step "6. Known gap: a pod on the node's network is not isolated, and the tool says so"
k -n tenant-a run gateway-host --labels=app=gateway --image=registry.k8s.io/e2e-test-images/agnhost:2.53 \
  --overrides='{"spec":{"hostNetwork":true}}' -- netexec --http-port=18080 >/dev/null
k -n tenant-a wait --for=condition=Ready pod/gateway-host --timeout=30s >/dev/null
isolation verify-isolation | k apply -f - >/dev/null
if k wait --for=condition=Warning workloadisolation/verify-isolation --timeout=20s >/dev/null; then
  pass "status warns: $(k get workloadisolation verify-isolation -o jsonpath='{.status.conditions[?(@.type=="Warning")].message}')"
else
  fail "no warning in status"
fi
metric "tyk_sre_isolations_with_warning 1"
A_to_B blocked
expect open tenant-a/pod/gateway-host "$(k -n tenant-b get svc dashboard -o jsonpath='{.spec.clusterIP}')"

step "7. Known gap: a NodePort gets around isolation, and the tool says so"
k -n tenant-b expose deploy/dashboard --name=verify-nodeport --type=NodePort --port=80 --target-port=8080 >/dev/null
k delete workloadisolation verify-isolation >/dev/null
isolation verify-isolation | k apply -f - >/dev/null
sleep 3
case "$(k get workloadisolation verify-isolation -o jsonpath='{.status.conditions[?(@.type=="Warning")].message}')" in
  *tenant-b/verify-nodeport*) pass "status names the exposed Service" ;;
  *) fail "status does not mention the NodePort" ;;
esac
A_to_B blocked
port=$(k -n tenant-b get svc verify-nodeport -o jsonpath='{.spec.ports[0].nodePort}')
control_plane=$(k get node -l node-role.kubernetes.io/control-plane -o jsonpath='{.items[0].status.addresses[0].address}')
expect open "$A" "$control_plane:$port"

step "8. Protected namespaces are refused"
if out=$(isolation bad | sed 's/namespace: tenant-b/namespace: kube-system/' | k apply -f - 2>&1); then
  fail "isolating kube-system was accepted"; k delete workloadisolation bad >/dev/null
else
  pass "refused: ${out##*: }"
fi

echo
if [ "$failures" -gt 0 ]; then echo "$failures check(s) failed"; exit 1; fi
echo "All checks passed"
