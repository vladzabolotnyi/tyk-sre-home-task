#!/usr/bin/env bash
# Proves that hardening keeps healthy apps running, stops before a bad change spreads, and can be undone.
# Works in its own namespaces. Needs `make cluster deploy` first. Takes about two minutes.
if [ "${BASH_SOURCE[0]:-}" != "$0" ]; then
  echo "Run this script directly, not with 'source': it could not clean up after itself."
  return 1
fi

set -euo pipefail
cd "$(dirname "$0")"

k() { kubectl --context "kind-${CLUSTER:-tyk-sre}" "$@"; }
failures=0
cleanup() { # true to wait until everything is gone
  k delete workloadhardening verify-good verify-bad --ignore-not-found >/dev/null
  k delete ns verify-good verify-bad --ignore-not-found --wait="$1" >/dev/null
}
trap 'cleanup false' EXIT
# An interrupted earlier run may have left its broken app behind.
cleanup true

step() { printf '\n%s\n' "$1"; }
check() { # description command...
  local what=$1; shift
  if "$@"; then echo "  PASS  $what"; else echo "  FAIL  $what"; failures=$((failures + 1)); fi
}

serve='["/agnhost", "netexec", "--http-port=8080"]'
# Like an app that needs extra privileges: it exits as soon as hardening takes them away.
serve_unless_hardened='["sh", "-c", "! grep -q NoNewPrivs:.1 /proc/self/status && exec /agnhost netexec --http-port=8080"]'

app() { # kind name namespace securityContext [command]
  cat <<YAML
apiVersion: apps/v1
kind: $1
metadata: {name: $2, namespace: $3}
spec:
  replicas: 2
  selector: {matchLabels: {app: $2}}
  $([ "$1" = StatefulSet ] && echo "serviceName: $2")
  template:
    metadata: {labels: {app: $2}}
    spec:
      securityContext: $4
      containers:
        - name: app
          image: registry.k8s.io/e2e-test-images/agnhost:2.53
          command: ${5:-$serve}
          readinessProbe: {httpGet: {path: /healthz, port: 8080}, periodSeconds: 1}
---
YAML
}
request() { # name extra-spec
  cat <<YAML
apiVersion: sre.tyk.io/v1alpha1
kind: WorkloadHardening
metadata: {name: $1}
spec: {mode: Apply, namespaces: [$1], $2}
YAML
}
field() { k -n "$1" get "$2" -o jsonpath="$3"; }
result() { k get workloadhardening "$1" -o jsonpath="{.status.workloads[?(@.name==\"$2\")].result}"; }
outcome() { k get workloadhardening "$1" -o jsonpath='{.status.conditions[?(@.type=="Applied")].reason}'; }
finished() { for _ in $(seq 60); do case "$(outcome "$1")" in Completed | RolloutFailed) return 0 ;; esac; sleep 2; done; return 1; }
templates() { k -n "$1" get deploy,sts -o jsonpath='{range .items[*]}{.metadata.name}: {.spec.template}{"\n"}{end}'; }
undo() { k patch workloadhardening "$1" --type merge -p '{"spec":{"mode":"Undo"}}' >/dev/null; }
undone() { k wait --for=condition=Undone "workloadhardening/$1" --timeout=150s >/dev/null; }

for ns in verify-good verify-bad; do k create ns "$ns" --dry-run=client -o yaml | k apply -f - >/dev/null; done
{
  app Deployment runs-as-root verify-good '{}'
  app StatefulSet runs-as-user verify-good '{runAsUser: 1000}'
  app Deployment a-breaks verify-bad '{}' "$serve_unless_hardened"
  app Deployment b-next verify-bad '{}'
} | k apply -f - >/dev/null
for w in good/deploy/runs-as-root good/sts/runs-as-user bad/deploy/a-breaks bad/deploy/b-next; do
  k -n "verify-${w%%/*}" rollout status "${w#*/}" --timeout=90s >/dev/null
done
good_before=$(templates verify-good)
bad_before=$(templates verify-bad)
before=$(field verify-bad deploy/b-next '{.metadata.generation}')

# Both runs work side by side.
request verify-good "" | k apply -f - >/dev/null
request verify-bad 'rolloutTimeoutSeconds: 30' | k apply -f - >/dev/null
finished verify-bad || true
finished verify-good || true

step "1. Healthy apps are hardened and keep running"
check "run completed" [ "$(outcome verify-good)" = Completed ]
for name in runs-as-root runs-as-user; do check "$name is $(result verify-good "$name")" [ "$(result verify-good "$name")" = Healthy ]; done
user='{.spec.template.spec.containers[0].securityContext.runAsNonRoot}'
check "the app with a non-root user got runAsNonRoot" [ "$(field verify-good sts/runs-as-user "$user")" = true ]
check "the app that may need root did not" [ -z "$(field verify-good deploy/runs-as-root "$user")" ]

step "2. A change that breaks an app stops the run"
check "run stopped" [ "$(outcome verify-bad)" = RolloutFailed ]
check "a-breaks is $(result verify-bad a-breaks)" [ "$(result verify-bad a-breaks)" = Failed ]
check "the next app was left alone" [ "$(field verify-bad deploy/b-next '{.metadata.generation}')" = "$before" ]
check "both old pods of the broken app still serve" [ "$(field verify-bad deploy/a-breaks '{.status.availableReplicas}')" = 2 ]
echo "  status says: $(k get workloadhardening verify-bad -o jsonpath='{.status.conditions[?(@.type=="Applied")].message}')"

check "the failure shows up in the metrics" grep -qE 'state="RolloutFailed"} [1-9]' <<<"$(./metrics.sh)"

step "3. Undo restores both runs, starting with the broken app"
undo verify-bad
undo verify-good
check "the broken app is healthy again" undone verify-bad
check "the healthy apps were undone too" undone verify-good
check "the broken app is exactly as before" [ "$(templates verify-bad)" = "$bad_before" ]
check "the healthy apps are exactly as before" [ "$(templates verify-good)" = "$good_before" ]
check "the app that was never changed was skipped" [ "$(result verify-bad b-next)" = Skipped ]

echo
if [ "$failures" -gt 0 ]; then echo "$failures check(s) failed"; exit 1; fi
echo "All checks passed"
