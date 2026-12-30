# tyk-sre-tool

A Kubernetes controller that gives SREs two on-demand actions:

| Create a | To |
|---|---|
| `WorkloadIsolation` | Stop two workloads exchanging traffic. Delete it to reconnect them. |
| `WorkloadHardening` | Find workloads without resource limits or a hardened `securityContext`, preview the fix, apply it, and undo it. |

## Try it

You need Docker, [kind](https://kind.sigs.k8s.io/), kubectl and Go 1.27.

```sh
make cluster   # kind cluster, network policy enforcer, sample apps
make deploy    # build the image and deploy the tool
make verify    # integration tests on that cluster, with real traffic (about 2 minutes)
make test      # all other tests; downloads a local API server, needs no cluster
```

Everything uses the `kind-tyk-sre` context and leaves your current one alone.

To clean up:

```sh
make clean     # remove the tool, its requests and the sample apps, but keep the cluster
make destroy   # delete the whole cluster
```

After `make clean`, start again with `make cluster deploy`.

### Install with Helm

On the demo cluster, use `make deploy-helm` instead of `make deploy`. On another cluster, push the image to a
registry it can reach, then:

```sh
helm install tyk-sre-tool charts/tyk-sre-tool --namespace tyk-sre-tool-system --create-namespace \
  --set image.repository=<registry>/tyk-sre-tool --set image.tag=<tag>
```

That cluster needs the `ClusterNetworkPolicy` CRD and a network plugin that enforces it. Helm never updates or
deletes CRDs, so apply `charts/tyk-sre-tool/crds` yourself when upgrading. Uninstalling therefore leaves active
isolations in place, and deleting them still works.

### Isolate two workloads

```sh
alias k='kubectl --context kind-tyk-sre'

k apply -f demo/isolation.yaml     # on
k get workloadisolation
k delete -f demo/isolation.yaml    # off
```

```
NAME              POLICY APPLIED   PODS A   PODS B   WARNING   AGE
contain-gateway   True             2        2        False     3s
```

### Harden workloads

```sh
k apply -f demo/hardening.yaml                      # preview only, changes nothing
k get workloadhardening harden-tenants -o yaml      # what would change, and what needs a person

k patch workloadhardening harden-tenants --type merge -p '{"spec":{"mode":"Apply"}}'
k get workloadhardening -w

k patch workloadhardening harden-tenants --type merge -p '{"spec":{"mode":"Undo"}}'     # after Apply
```

Applying and undoing both restart the workloads they change.

### Watch it

`./demo/metrics.sh` prints the tool's Prometheus metrics, served on port 8080 at `/metrics`:

| Metric | Use it to |
|---|---|
| `tyk_sre_isolations{state}` | Notice an isolation that `Failed`, or one left on after an incident |
| `tyk_sre_isolations_with_warning` | Notice an isolation that does not cover every pod |
| `tyk_sre_hardening_requests{mode,state}` | Alert on `RolloutFailed` or `NeedsAttention` |

The endpoint also has controller-runtime's own metrics, such as reconcile errors and duration.

## How it works

```
SRE ── kubectl ──> API server ──> refuses unsafe requests (validation, admission policy)
                      │
                      ▼
                 this controller
                  │           │
   ClusterNetworkPolicy     patched pod template
                  │           │
   enforcer on each node    Kubernetes replaces the pods
   blocks the traffic
```

- **Isolation.** The controller creates one `ClusterNetworkPolicy` per request, denying traffic to and
  from workload B on workload A's pods. The policy selects labels, so new pods are covered without us.
  It has an owner reference, so Kubernetes removes it with the request, even if this tool is down. If
  someone edits or deletes the policy, the controller restores it.
- **Hardening.** One function, `hardening.Harden`, decides every change, and both preview and apply use
  it. Apply patches one workload, waits until it is healthy and stays so for 20 seconds, then moves on.
  It stops at the first failure. Progress is saved in `status` before each patch, so a restart resumes the
  run.
- **Undo.** `status` lists every setting the tool added. Undo removes those settings through the same health
  checks, starting with an app that failed, and keeps anything edited since. It can also interrupt a running
  apply.

## How isolation was verified

`make verify` runs the tests in `integration/` against the tool on the kind cluster. `isolation_test.go` opens real
TCP and UDP connections from every pod of one app to every pod of the other, within a node and between nodes. It
checks that:

1. everything is connected before isolation;
2. isolation blocks both directions, and other traffic keeps working;
3. replacement pods are blocked too;
4. deleting the request reconnects the two apps;
5. with two overlapping isolations, removing one keeps the block;
6. the block holds, and can be removed, while the tool is down;
7. a pod on the node's network is not isolated, and `status` says so;
8. a NodePort gets around isolation, and `status` names it;
9. protected namespaces are refused.

Only a timeout counts as blocked. Any other error fails the test, so a broken check cannot pass as a working block.

`hardening_test.go` hardens healthy apps, then breaks one on purpose and checks that its old pods keep serving and
the next app is not touched. It undoes both runs and checks that every changed pod template is exactly as it was.

Each test creates its own namespaces, so your own apps and requests are left alone. One test stops the tool for a
few seconds. To run a single test:

```sh
go test -tags integration -v ./integration -run TestIsolationBlocksOnlyTheTwoWorkloads
```

## Decisions

**`ClusterNetworkPolicy`, not `NetworkPolicy`.** `NetworkPolicy` can only allow. It cannot override a
policy that already allows A to B, and "allow everything except B" could open traffic that another policy
restricts. `ClusterNetworkPolicy` can deny, is evaluated first, and leaves other traffic to the existing
policies. The costs: it is a beta API, and kind's default network does not enforce it, so the demo installs
[kube-network-policies](https://github.com/kubernetes-sigs/kube-network-policies).

**Custom resources and a controller, not an HTTP API.** Kubernetes RBAC controls who can use it, requests
survive restarts, and `status` shows the outcome. It also limits what an SRE needs: creating a
`ClusterNetworkPolicy` directly means being able to block or allow anything in the cluster.

**controller-runtime.** It provides the watch, retry and leader election code. The project started from
Kubebuilder's scaffold, without the webhooks and certificates it does not use.

**Refuse or warn.** A request that is wrong by itself is refused: empty selectors, unknown operators, identical
sides, protected namespaces. A label the API server cannot check is reported as `POLICY APPLIED: False`. Anything that depends on the cluster right now is a warning in `status`, because it
can change a minute later and should not stop an SRE containing an incident.

**Never touched.** `kube-system`, `kube-public`, `kube-node-lease` and the tool's own namespace. An admission
policy refuses requests for them, both new ones and a preview that is switched to apply. Add more in `config/admission/protected_namespaces.yaml`, or `protectedNamespaces` in the chart.

**What counts as hardened.** Only missing settings are added; explicit ones are never overridden.

| Setting | What the tool does |
|---|---|
| `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault` | Adds it |
| `runAsNonRoot: true`, drop all capabilities | Adds it only if a non-root user is already declared. Otherwise the app may run as root and fail to start, so it is reported. |
| `readOnlyRootFilesystem`, privileged containers, added capabilities, access to the node, other explicit choices | Reports it |

**Default resources.** Requests of `100m` CPU and `128Mi`, limits of `500m` and `512Mi`, all overridable in
the request. These are starting points, not measurements, which is why preview comes first. If a container
has a limit but no request it is left alone, because Kubernetes already uses the limit as the request.

**Undo from `status`, not `kubectl rollout undo` or saved copies.** `rollout undo` goes back to the previous
version of the whole pod template, including unrelated changes made since. Saving the original pod spec is not
needed: the tool only adds missing settings, so undoing means removing them. If someone has since set their own
limit, our request stays, because without one Kubernetes would use the whole limit as the request.

**Apply stops at a failure, undo waits.** A failed apply should not spread. A failed undo should not leave the
remaining apps changed forever, so it waits, reports `NeedsAttention`, and goes on once the app is healthy.

**Metrics are counted on every scrape,** from the requests in the cluster, not kept as running totals. They
survive a restart and cannot drift. If the requests cannot be read, the scrape fails, because reporting zero
isolations would be worse. The endpoint is plain HTTP without a login, as it only shows counts.

**Manifests and a Helm chart.** The manifests need only kubectl, which keeps the demo simple. The chart is for
real clusters. `make generate` copies the CRDs and permissions into the chart, and a test fails if the two would
install anything different.

**One request at a time per workload.** Two requests changing the same app would both list the same settings, and
undoing one would remove the other's. The second waits, then finds nothing left to do.

**Workload types.** Deployments, StatefulSets and DaemonSets are patched, because they replace their pods
after a change. CronJobs, Jobs, standalone ReplicaSets and Pods, anything managed by another controller
and anything without running pods are only reported, with the reason.

## Tests

`make test` runs unit tests for the hardening rules, and runs the controllers against a real API server
([envtest](https://book.kubebuilder.io/reference/envtest.html)). `envtest` runs no pods and does not clean up
owned objects, so `make verify` covers traffic, rollouts and policy removal. Those tests use
[e2e-framework](https://github.com/kubernetes-sigs/e2e-framework) and a build tag, so `make test` never needs a
cluster.

GitHub Actions runs the linters, `make test`, and `make verify` on new kind clusters, once per install
method, for every pull request and push to `main`.

**The tricky case we chose:** `TestReconcileDoesNotRestorePolicyDuringDeletion`. While an isolation is being
deleted, its policy can disappear first. A controller that simply repairs missing policies would recreate it
and block the traffic again, just as someone is trying to turn isolation off.

A close second is `TestApplyDoesNotTrustAppThatCrashesAfterStarting`: an app without a readiness probe counts
as healthy until the moment it crashes.

## Known limitations

**Isolation**

- **Connections that are already open are not cut.** With this enforcer they were still exchanging data 76
  seconds after isolation, although its documentation says it covers them. We did not find the cause.
  `status` warns about it. Restarting the affected pods closes the connections, but can destroy evidence, so
  the tool leaves that to the SRE.
- **NodePort, LoadBalancer and `hostPort` get around it.** Traffic sent to a node's address arrives with a
  node's address as its source, so the policy cannot match it to the other workload. Denying node addresses would
  also block unrelated traffic. `status` names each Service and pod that is exposed this way; remove the exposure
  to finish the containment. A proxy that both sides can reach, such as an ingress, has the same effect and is not
  detected.
- **Isolation follows labels.** Anyone who can edit a workload's pod labels can move it out of isolation. `status`
  warns when a side matches no pods, but not when it only loses some.
- Pods that use the node's network cannot be isolated. `status` counts them.
- If another `Admin` policy also has priority 0, Kubernetes does not define which one wins.
- The policy covers all protocols, but only TCP and UDP were tested.
- Right after the first install, turning isolation off can take up to about 30 seconds, because Kubernetes needs
  that long to start cleaning up after a new resource type. We measured 20 seconds once; later it takes less than one.
- Each side is one namespace. Isolating more takes one request per pair.
- Delete isolations before uninstalling the tool, as `make clean` does. If the CRDs are deleted while an
  isolation is active, its policy stays and keeps blocking traffic, because Kubernetes cannot clean up after an
  owner whose type is gone. Reinstalling the CRDs lets it finish.
- `kubectl delete --cascade=orphan` leaves the policy behind. Delete the `ClusterNetworkPolicy` by hand.
- `status` says the policy exists, not that traffic is blocked. Without an enforcer nothing is blocked.

**Hardening**

- A failed change can take an app fully down before the run stops: one that uses the `Recreate` strategy, or one
  without a readiness probe that crashes after its old pods are gone.
- Even with a readiness probe, a broken pod that is ready for a while can replace an old one before it crashes.
  This cost one of two pods in 2 of our 30 test rollouts with too little memory. `minReadySeconds` makes this less
  likely, but one of those pods ran for 19 seconds before it crashed. Preview lists all of these under `risks`.
- An app that crashes later than 20 seconds after the change is still counted as healthy.
- A failed StatefulSet rollout leaves one pod down until the change is undone *and* someone deletes the broken
  pod. With a single replica, the app is down.
- Undo works only while the `WorkloadHardening` exists, because deleting it deletes the list of changes.
- If someone deliberately sets the same value the tool added, undo cannot tell the difference and removes it.
- Helm or GitOps may revert the change later. The fix belongs in their source too.
- A namespace's `LimitRange` or `ResourceQuota` is not checked beforehand. If it blocks new pods, the rollout
  fails and the run stops. If a `LimitRange` already gives containers a default limit, ours replaces it and may be
  lower.
- One request covers at most 500 workloads, or fewer if they have very many containers.

**Security**

- **The tool's service account is powerful.** Kubernetes cannot limit patching to certain fields, so whoever gets
  its token can change any Deployment in the cluster. Protect its namespace like `kube-system`.
- Creating a `WorkloadHardening` shows workload names and weaknesses in any unprotected namespace, and Kubernetes
  permissions cannot separate preview from apply. Give it only to people trusted with the whole cluster.
- Any pod can read `/metrics`, so an attacker could notice that an isolation is active. Restrict it to your
  monitoring system.

## With more time

Find out why open connections survive and compare with Calico and Cilium, including for
NodePorts; add alerting
rules and default resources based on measured usage.

## Time and feedback on the brief

About 4 hours for the core.

- "Any network traffic" does not say whether connections that are already open must be cut. For containing a
  compromise that matters, and it depends on the cluster's network plugin.
- The brief asks for kind without mentioning that its default network supports only `NetworkPolicy`, which
  cannot express a deny.
