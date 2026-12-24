# Infra Provider Unikraft

This operator watches for Instance CRDs and creates corresponding Kubernetes Pods scheduled to a Kraftlet node.

Namespace creation is opt-in through `config/components/namespace`; deployment
bundles leave it to infra. The compute dependency installs CRDs only and uses
the existing `flux-system` namespace.

The optional [node telemetry component](config/components/node-telemetry/README.md)
adds Unikraft application logs and runtime metrics to the shared compute node
collector. Infra composes it with the platform base and other runtime
components. The existing standalone telemetry deployment remains available
during migration; do not enable both on the same nodes.

## Kraftlet

Unikraft Cloud integrates seamlessly with any Kubernetes cluster through a virtual kubelet known as Kraftlet. More information in [Unikraft docs](https://unikraft.com/docs/integrations/kubernetes).

### Host maintenance restarts instances

Kraftlet does not support live migration, so an instance cannot move to another node while it runs. Rebooting, upgrading or replacing a Kraftlet node restarts every instance on it: each comes back as a fresh instance, without its running state or standby snapshot. Plan host maintenance as a restart of everything on the host. Live migration is tracked in [#252](https://github.com/datum-cloud/unikraft-provider/issues/252).

### Releases restart the runtime only when it changes

The runtime runs in the `ukp-runtime` DaemonSet, and every microVM on a node is a child of its `ukpd` container. Replacing that pod kills the guests that are awake on the node, and the new `ukpd` boots them again cold, without their memory. Guests that scale-to-zero had already parked have survived the replacements seen so far ([#292](https://github.com/datum-cloud/unikraft-provider/issues/292)).

A release replaces the pod only when it changes the pod template, which happens when one of these changes:

- a file under `build/ukp-runtime/`, which gives the runtime image a new source tag (`src-` and the git tree id of that directory)
- `daemonset.yaml`, `kustomization.yaml`, `ukp.conf` or `log-sinks.json` in `config/dependencies/ukp-runtime/`
- the patches or scripts in `config/overlays/ukp-runtime/`
- a patch that infra applies to the DaemonSet

Everything else in this repository leaves the pod alone, including the state-projector, which runs in its own `ukp-state-projector` DaemonSet. When a release does change one of the files above, its release notes say that it restarts the unikernel instances that are awake. To check before you release:

```bash
git diff --stat <previous release tag> HEAD -- build/ukp-runtime \
  config/dependencies/ukp-runtime/daemonset.yaml config/dependencies/ukp-runtime/kustomization.yaml \
  config/dependencies/ukp-runtime/ukp.conf config/dependencies/ukp-runtime/log-sinks.json \
  config/overlays/ukp-runtime
```

The runtime image is built once per source and then reused, so a fix in its base image or Debian packages reaches the nodes only with a change under `build/ukp-runtime/`. Images tagged `src-` must never be deleted from the registry: a bundle pins that digest, and nodes pull it again after a reboot.

### Prerequisites

1. **Kubernetes cluster** - A running Kubernetes cluster for Kraftlet to join as node
2. **Helm** - For installing Kraftlet
3. **Go** - For running locally during development
4. **kubectl** - For managing Kubernetes resources

### 1. Install Kraftlet via Helm

```bash
helm install kraftlet \
  --namespace kraftlet \
  --create-namespace \
  --set ukc.metro=$UKC_METRO \
  --set ukc.token=$UKC_TOKEN \
  --set kraftlet.podSyncWorkers=64 \
  --set kraftlet.podStatusUpdateInterval="5s" \
  --set kraftlet.enableInstanceFqdnAnnotations=true \
  oci://ghcr.io/unikraft-cloud/helm-charts/kraftlet
```

#### 2. Install Datum CRDs

```bash
make install
```

This will install the Workload and Instance CRDs into your cluster.

#### 3. Run the Operator Locally

```bash
go run ./cmd/main.go --server-config=config/dev/example-same-cluster.yaml
```

The operator is now running and will watch for CRD changes in your cluster.

### 4. Apply Kubernetes resources

You can apply a Kubernetes Service and a Deployment to a cluster. Check the `examples/kraftlet` for resource configuration.

```bash
kubectl apply -f examples/instance.yaml
```

Pods are scheduled to Kraftlet via nodeSelector. Kraftlet then deploys each container defined by a pod as an instance, and creates a UKC service based on the Kubernetes service configuration.


### 5. Check live Datum Instance

You can apply a Kubernetes Service and a Deployment to a cluster. Check the `examples/kraftlet` for resource configuration.

```bash
kubectl get instances.compute.datumapis.com
```

Should return:

```
NAME                       AGE     READY   REASON     NETWORK IP   EXTERNAL IP
example-sandbox-instance   4m57s   True    PodReady   10.0.0.9     my-subdomain.ash-sore-hamster.unikraft.app
```

## Testing

End-to-end tests run against a hermetic kind cluster provisioned by
[`datum-cloud/test-infra`](https://github.com/datum-cloud/test-infra) and
driven by [Task](https://taskfile.dev) + [Chainsaw](https://kyverno.github.io/chainsaw/).

### Prerequisites

- `docker`, `kind`
- `task` (>= 3.x), with `TASK_X_REMOTE_TASKFILES=1` exported
- `chainsaw`
- Downstream CRDs for `github.com/unikraft-cloud/k8s-operator` dropped into
  `config/dependencies/unikraft-k8s-operator-crds/` (the upstream repo is
  private so the CRDs cannot be fetched automatically)

### Local flow

```bash
export TASK_X_REMOTE_TASKFILES=1
task test:setup    # kind up, install CRDs, build + load image, deploy provider
task e2e           # run chainsaw tests
task test:teardown # delete kind cluster
```


### Check the usage pipeline on a node

```bash
# 1. Find the ukp-runtime and ukp-state-projector pods on the node
kubectl -n unikraft-system get pods -l 'app in (ukp-runtime,ukp-state-projector)' -o wide

# 2. state-projector's boot line — confirms it picked up -events-path correctly,
# and its early "conn tailing path=..." line — confirms the tailer actually started
kubectl -n unikraft-system logs ukp-state-projector-x2k8p --since=30m \
  | grep -E 'boot node=|conn tailing|conn open_error|conn rotated'

# 3. Does the events file actually exist on disk yet, and is it non-empty?
# (ukpd may not create it until the first vm.state_change fires — with no
# workloads running, an absent/empty file here is expected, not broken)
kubectl -n unikraft-system exec ukp-runtime-7gmc9 -c ukpd -- \
  sh -c 'ls -la /run/ukp/vm-state.events 2>&1; wc -l /run/ukp/vm-state.events 2>&1'

# 4. ukpd's own boot logs — confirm it loaded log-sinks.json without error and
# registered the new file sink (compare against how it used to log the old
# socket sink: "Connected to socket '...' for log sink 'vm-state-sink'")
kubectl -n unikraft-system logs ukp-runtime-7gmc9 -c ukpd --since=30m \
  | grep -iE 'log.sink|log-sinks|vm-state|sink'

# 5. state-projector's stats heartbeat — sanity-check indexing/attribution
# machinery is alive even with events_received=0 expected right now
kubectl -n unikraft-system logs ukp-state-projector-x2k8p --since=30m \
  | grep -E 'podwatch synced|^.*stats '
```
