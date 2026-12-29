#!/usr/bin/env bash
# Prints the tool's own metrics, read through the API server.
set -euo pipefail
k() { kubectl --context "kind-${CLUSTER:-tyk-sre}" -n tyk-sre-tool-system "$@"; }
pod=$(k get pod -l control-plane=controller-manager --field-selector=status.phase=Running \
  --sort-by=.metadata.creationTimestamp -o name | tail -1)
k get --raw "/api/v1/namespaces/tyk-sre-tool-system/pods/${pod#pod/}:8080/proxy/metrics" | grep '^tyk_sre_'
