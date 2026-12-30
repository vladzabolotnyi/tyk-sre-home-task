# tyk-sre-tool

This tool helps SREs with two jobs in a Kubernetes cluster. It is a controller: a program that runs in the
cluster and acts on the requests you create with `kubectl`.

| Create a | To |
|---|---|
| `WorkloadIsolation` | Stop two workloads from talking to each other. Delete it to reconnect them. |
| `WorkloadHardening` | Find workloads without resource limits or safe security settings (`securityContext`). You can preview the fix, apply it, and undo it. |

A workload is an app running in the cluster, such as a Deployment or a StatefulSet.

## Demo

This video (92 seconds) shows both features on a real cluster. The long waits are sped up, and the voice is
computer-generated. The sound is off at first, so turn it on in the player.

https://github.com/user-attachments/assets/07fe444a-c510-4d28-a101-a8d694e0335a

## Try it

You need Docker, [kind](https://kind.sigs.k8s.io/), kubectl, [Helm](https://helm.sh/) and Go 1.27. Helm is needed for
`make deploy-helm` and for one of the tests, which is skipped without it.

```sh
make cluster   # create a kind cluster with sample apps
make deploy    # build the image and deploy the tool
make verify    # test the tool on that cluster with real traffic (about 2 minutes)
make test      # run all other tests; they need no cluster
```

All commands use the `kind-tyk-sre` context. Your current `kubectl` context does not change.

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

Before you install it on another cluster:

- The cluster needs the `ClusterNetworkPolicy` CRD, and a network plugin that enforces these policies.
- Helm never updates or deletes CRDs. When you upgrade, apply the files in `charts/tyk-sre-tool/crds` yourself.
- Uninstalling the chart does not remove active isolations. You can still delete them afterwards.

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

Both apply and undo restart the pods of the workloads they change.

To see what happens when hardening breaks an app, use the two apps in `demo/failing-app.yaml`:

```sh
k apply -f demo/failing-app.yaml
k -n tenant-d rollout status deploy/a-breaks
k -n tenant-d rollout status deploy/b-next
k apply -f demo/hardening-failing-app.yaml           # a-breaks fails, so b-next is not changed
k get workloadhardening harden-tenant-d -w

k patch workloadhardening harden-tenant-d --type merge -p '{"spec":{"mode":"Undo"}}'    # repairs a-breaks
```

### Watch it

The tool has Prometheus metrics on port 8080 at `/metrics`. To print them, run `./demo/metrics.sh`.

| Metric | Use it to |
|---|---|
| `tyk_sre_isolations{state}` | See isolations that failed, or that someone forgot to turn off |
| `tyk_sre_isolations_with_warning` | See isolations that may not block everything |
| `tyk_sre_hardening_requests{mode,state}` | Alert on `RolloutFailed` or `NeedsAttention` |

The same page also shows general controller metrics, such as errors and how long the work takes.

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

### Isolation

For each request, the controller creates one `ClusterNetworkPolicy`. This policy blocks traffic between the two
workloads in both directions.

- The policy finds pods by their labels, so it also covers new pods.
- When you delete the request, Kubernetes deletes the policy. This works even if the tool is down.
- If someone edits or deletes the policy, the controller restores it.

### Hardening

Preview and apply use the same function, `hardening.Harden`, so both follow the same rules.

Apply changes one workload at a time. It waits until the workload is healthy and stays healthy for 20 seconds,
then moves to the next one. If a workload fails, it stops.

If a workload was already unhealthy before the change, the tool skips it and goes on with the next one.

The tool saves its progress in `status` before each change. If the tool restarts, it continues from there.

### Undo

`status` lists every setting the tool added. Undo removes only those settings and keeps anything a person has
changed since.

Undo also works on one workload at a time. It starts with the one that failed. You can use it while apply is
still running.

## How isolation was verified

`make verify` runs the tests in the `integration/` folder against the tool on the kind cluster.

`isolation_test.go` opens real TCP and UDP connections between the pods of two apps. It tests pods on the same node
and pods on different nodes. It checks that:

1. everything is connected before isolation;
2. isolation blocks both directions, and other traffic still works;
3. new pods are blocked too;
4. deleting the request reconnects the two apps;
5. if two isolations cover the same apps, removing one keeps them blocked;
6. isolation still works, and can be turned off, while the tool is down;
7. a pod on the node's network is not blocked, and `status` warns about it;
8. traffic through a NodePort is not blocked, and `status` warns about it;
9. requests for protected namespaces are refused.

A connection counts as blocked only if it times out. Any other error fails the test. This way, a broken test cannot
look like a working block.

`hardening_test.go` hardens two healthy apps. In a second test, it breaks an app on purpose and checks that the old
pods still run and the next app is not changed. Both tests then undo the changes and check that the apps are exactly
as they were before.

Each test creates its own namespaces, so it does not touch your apps or requests. One test stops the tool for a few
seconds. To run a single test:

```sh
go test -tags integration -v ./integration -run TestIsolationBlocksOnlyTheTwoWorkloads
```

## Decisions

### Why `ClusterNetworkPolicy` and not `NetworkPolicy`

`NetworkPolicy` can only allow traffic. It has no "deny" rule, so if another policy already allows A to talk to B, we
cannot block it. We could write "allow everything except B", but that might open traffic that another policy blocks.

`ClusterNetworkPolicy` can deny traffic, and it is checked first. All other traffic still follows the existing
policies.

There are two downsides. It is a beta API, and kind's default network does not support it. That is why the demo
installs [kube-network-policies](https://github.com/kubernetes-sigs/kube-network-policies).

### Why custom resources and not an HTTP API

- Kubernetes permissions (RBAC) already control who can create a request.
- Requests are stored in the cluster, so they survive a restart of the tool.
- `status` shows the result.
- SREs need fewer permissions. Someone who can create a `ClusterNetworkPolicy` directly can block or allow any
  traffic in the cluster.

### Why controller-runtime

It already has the code to watch resources, retry after errors and make sure only one copy of the tool is active. The
project started from the Kubebuilder scaffold. We removed the webhooks and certificates, because we do not use them.

### When we refuse and when we warn

We **refuse** a request that is wrong by itself: an empty selector, an unknown operator, two identical sides or a
protected namespace.

We **warn** in `status` about problems that depend on what is running right now, such as a selector that matches no
pods. This can change a minute later, and it should not stop an SRE during an incident.

Kubernetes cannot check every label when you create a request. If a label is invalid, the request is accepted but
shows `POLICY APPLIED: False`. For hardening, `APPLIED` shows `InvalidSelector` and nothing is changed.

### Namespaces we never touch

These are `kube-system`, `kube-public`, `kube-node-lease` and the tool's own namespace. Kubernetes refuses new requests
for them. It also refuses to switch an old preview to apply.

To protect more namespaces, add them to `config/admission/protected_namespaces.yaml`, or to `protectedNamespaces` in
the chart.

### What hardening changes

The tool only adds settings that are missing. It never changes a setting that someone has already chosen.

| Setting | What the tool does |
|---|---|
| `allowPrivilegeEscalation: false`, `seccompProfile: RuntimeDefault` | Adds it. |
| `runAsNonRoot: true`, drop all capabilities | Adds it only if the app already has a non-root user. Otherwise the app may run as root, and the change could break it. The tool reports it instead. |
| `readOnlyRootFilesystem`, privileged containers, added capabilities, access to the node, other risky choices | Only reports it, so a person can decide. |

### Default resources

| | Request | Limit |
|---|---|---|
| CPU | `100m` | `500m` |
| Memory | `128Mi` | `512Mi` |

You can change all four under `defaults` in your `WorkloadHardening`. We did not measure these values for your apps, so
check the preview first.

If a container has a memory limit but no memory request, we do not add one. Kubernetes already uses the limit as the
request. The same is true for CPU.

### Which workloads we change

We change Deployments, StatefulSets and DaemonSets, because they replace their pods after a change.

We only report CronJobs, Jobs, single ReplicaSets and single Pods. We also only report workloads that are managed by
another controller or have no running pods. The report gives the reason.

### How undo works

We do not use `kubectl rollout undo`. It restores the whole previous version of the app, so it would also remove other
changes made since.

We do not save a copy of the original either. The tool only adds missing settings, so to undo we remove what we added.

There is one exception. If someone has since set their own CPU or memory limit, we keep the CPU or memory request we
added. Without it, Kubernetes would reserve the whole limit for the app.

### Why the undo list is in `status` and not in an annotation

We already use `status` to track progress, so everything about a request is in one place. It is also harder to change
by mistake. Anyone who can edit an app can edit its annotations, but changing `status` needs a separate permission.

The downside is that if you delete the request, the list is gone and you can no longer undo. The same happens if you
restore the request from a backup that does not include `status`. If this became a problem, we would also save the list
in an annotation on the app.

### Why apply stops after a failure but undo waits

If apply breaks one app, it must not break the next one, so it stops.

If undo stopped, the other apps would stay changed. So undo waits and shows `NeedsAttention`. When the app is healthy
again, undo continues.

### One request at a time for each workload

If two requests changed the same app, both would list the same settings. Undoing one would then remove the settings of
the other. So the second request waits. When its turn comes, there is nothing left to change.

### How metrics are counted

Each time Prometheus asks for metrics, the tool counts the requests in the cluster. So the numbers are always current,
even after a restart.

If the tool cannot read the requests, it returns an error. Showing zero isolations would be misleading.

The metrics need no login, because they only show counts.

### Why both manifests and a Helm chart

The manifests only need `kubectl`, which keeps the demo simple. The chart is for real clusters. A test checks that both
install the same thing.

## Tests

There are two kinds of tests:

- `make test` checks the hardening rules and runs the controllers against a real Kubernetes API server
  ([envtest](https://book.kubebuilder.io/reference/envtest.html)). It needs no cluster, but it also has no running
  pods.
- `make verify` runs on kind, with real pods, traffic and rollouts. It uses
  [e2e-framework](https://github.com/kubernetes-sigs/e2e-framework).

GitHub Actions runs the linters and all tests for every pull request and every push to `main`. It runs `make verify`
twice on new clusters: once with the manifests and once with the Helm chart.

### The tricky case we chose

`TestReconcileDoesNotRestorePolicyDuringDeletion`

The controller restores a policy when it is missing. But when someone deletes an isolation, the policy can disappear
before the request does. A simple controller would then create the policy again. It would block the traffic just when
someone is trying to turn the block off.

Another tricky test is `TestApplyDoesNotTrustAppThatCrashesAfterStarting`. An app without a readiness probe looks
healthy until the moment it crashes.

## Known limitations

These are the most important ones:

1. **Open connections are not cut.** Isolation blocks new connections. In our test, a connection that was already open
   still worked 76 seconds later. The documentation of the enforcer says it should be blocked, and we did not find out
   why it is not. `status` warns about this. Restarting the pods closes the connections, but it can also destroy
   evidence, so the SRE has to decide.
2. **Traffic through a node or a proxy is not blocked.** This means NodePort and LoadBalancer Services, pods with a
   `hostPort`, and proxies that both workloads can reach, such as an ingress. `status` names the Services and pods, but
   it does not detect proxies.
3. **Isolation needs a running enforcer.** The enforcer is the program on each node that blocks the traffic. If it is
   not installed, or if it stops on a node, traffic on that node is allowed again. `status` only tells you that the
   policy exists, so monitor the enforcer too.
4. **A bad change can still take an app down.** Preview lists the reasons under `risks`:
   - The app uses the `Recreate` strategy, which stops all old pods first.
   - The app has no readiness probe and crashes after its old pods are gone.
   - The new pod works for a short time and then crashes. With too little memory, this happened in 2 of our 30 test
     rollouts, and one of two pods was lost. Setting `minReadySeconds` on the app makes this less likely.
5. **The tool has powerful permissions.** It can change any Deployment in the cluster, because Kubernetes cannot limit
   this to certain fields. Protect its namespace as carefully as `kube-system`.

<details>
<summary>More about isolation</summary>

- Anyone who can change the labels of a pod can take it out of the isolation. `status` warns if one side has no pods,
  but not if it only loses some.
- Pods on the node's network cannot be isolated. `status` shows how many there are.
- Each side of an isolation is one namespace. To isolate more, create one request for each pair.
- The policy covers all protocols, but we only tested TCP and UDP.
- If another `Admin` policy also has priority 0, Kubernetes does not say which one wins.
- Right after the first install, turning isolation off can take up to about 30 seconds. Kubernetes needs this time to
  notice the new resource type. After that, it takes less than one second.
- Delete all isolations before you remove the CRDs. `make clean` does this for you. Otherwise the policies stay and keep
  blocking traffic. To fix it, install the CRDs again, and Kubernetes will finish the cleanup.
- `kubectl delete --cascade=orphan` keeps the policy. You then have to delete the `ClusterNetworkPolicy` yourself.

</details>

<details>
<summary>More about hardening</summary>

- If an app crashes more than 20 seconds after the change, the tool still counts it as healthy.
- If a StatefulSet fails, one of its pods stays down. To fix it, undo the change *and* delete the broken pod. If the
  StatefulSet has only one pod, the app is down until then.
- Undo needs the `WorkloadHardening` request. If you delete the request, you can no longer undo.
- If someone sets the same value that the tool added, undo cannot see the difference and removes it.
- Helm or GitOps may remove our changes later. Make the same change in their files too.
- The tool does not check the `LimitRange` or `ResourceQuota` of a namespace first. If one of them blocks the new pods,
  the rollout fails and the tool stops. If a `LimitRange` already sets a default limit, our limit replaces it and may be
  lower.
- One request can cover up to 500 workloads, or fewer if they have many containers.

</details>

<details>
<summary>More about security</summary>

- A hardening request lists the names and weak points of workloads in any namespace that is not protected. Kubernetes
  permissions also cannot allow preview but not apply. Only give this permission to people you trust with the whole
  cluster.
- Any pod can read the metrics, so an attacker could see that an isolation is active. Allow only your monitoring system
  to read them.

</details>

## With more time

- Find out why open connections still work after isolation.
- Test with Calico and Cilium, including NodePorts.
- Add alerting rules.
- Choose default resources based on what apps really use.

## Time and feedback on the brief

About 4 hours for the core.

- The brief says "any network traffic". It does not say if connections that are already open must be cut too. This is
  important when an app has been hacked, and it depends on the network plugin of the cluster.
- The brief asks for kind, but does not mention that its default network only supports `NetworkPolicy`, which has no
  "deny" rule.
