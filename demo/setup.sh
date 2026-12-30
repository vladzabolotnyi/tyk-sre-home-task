#!/usr/bin/env bash
# Creates the demo cluster: kind + a ClusterNetworkPolicy enforcer + sample apps.
# Safe to run again. Always uses its own context and restores yours.
set -euo pipefail
cd "$(dirname "$0")"

CLUSTER="${CLUSTER:-tyk-sre}"
CTX="kind-${CLUSTER}"
# Pinned so the demo behaves the same every time.
POLICY_API_VERSION=v0.3.1
# The v1.2.0 tag's manifest still points at an older v1alpha2 image, so pin the
# later commit whose manifest uses the v1.2.0 / v1beta1 image.
ENFORCER_COMMIT=a666eff73bb31b6957c18595f00670d38694394e

if ! kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  previous="$(kubectl config current-context 2>/dev/null || true)"
  kind create cluster --name "$CLUSTER" --config kind.yaml --wait 120s
  if [ -n "$previous" ]; then kubectl config use-context "$previous"; fi
fi

k() { kubectl --context "$CTX" "$@"; }

k apply --server-side -f "https://raw.githubusercontent.com/kubernetes-sigs/network-policy-api/${POLICY_API_VERSION}/config/crd/standard/policy.networking.k8s.io_clusternetworkpolicies.yaml"
k wait --for=condition=Established --timeout=60s crd/clusternetworkpolicies.policy.networking.k8s.io
k apply -f "https://raw.githubusercontent.com/kubernetes-sigs/kube-network-policies/${ENFORCER_COMMIT}/install-cnp.yaml"
k -n kube-system rollout status ds/kube-network-policies --timeout=180s

k apply -f sample-apps.yaml
for d in tenant-a/gateway tenant-b/dashboard tenant-b/reports tenant-c/billing tenant-c/audit; do
  k -n "${d%/*}" rollout status "deploy/${d#*/}" --timeout=180s
done
echo "Ready. Use: kubectl --context ${CTX} ..."
