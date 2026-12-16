# Quickstart

Deploy a Valkey Cluster on Kubernetes in under 5 minutes.

## Prerequisites

- Kubernetes cluster v1.31+
- kubectl v1.31+
- Helm 3

## 1. Install the operator

```sh
helm repo add valkey https://valkey.io/valkey-helm
helm repo update
helm install valkey-operator valkey/valkey-operator -n valkey-operator-system --create-namespace
```

Verify the operator is running:

```sh
kubectl get pods -n valkey-operator-system
```

## 2. Deploy a Valkey Cluster

Create a 3-shard cluster with 1 replica per shard (6 pods total). This manifest uses `v1alpha1` because the published chart serves only that version, and `helm upgrade` does not refresh CRDs. A 1.0 CRD stores `v1beta1`.

```sh
kubectl apply -f - <<EOF
apiVersion: valkey.io/v1alpha1
kind: ValkeyCluster
metadata:
  name: my-cluster
spec:
  shards: 3
  replicasPerShard: 1
  acl:
    users:
      # Valkey's open default user: any client, no password, every command.
      # For trying the cluster out; restrict or remove it in production.
      - name: default
        password:
          type: Any
        permissions: "~* &* +@all"
EOF
```

The cluster declares Valkey's open `default` user so the CLI below works without credentials. A cluster that does not declare `default` has it disabled; see [The `default` user](valkeycluster.md#the-default-user).

## 3. Verify the cluster is healthy

Watch the cluster reach `Ready` state:

```sh
kubectl get valkeycluster -w
```

Expected output:

```
NAME         STATE   REASON           AGE
my-cluster   Ready   ClusterHealthy   30s
```

For more detail:

```sh
kubectl get valkeynodes
```

## 4. Connect to the cluster

Exec into a Valkey pod and use the CLI:

```sh
kubectl exec -it $(kubectl get pods -l app.kubernetes.io/name=valkey -o jsonpath='{.items[0].metadata.name}') -- valkey-cli -c
```

Try some commands:

```
127.0.0.1:6379> SET hello world
OK
127.0.0.1:6379> GET hello
"world"
127.0.0.1:6379> CLUSTER INFO
```

## 5. Clean up

Delete every `ValkeyCluster` first and wait until its `valkey-<cluster>-system-passwords` Secret is gone before uninstalling the operator. The operator holds a `valkey.io/system-passwords-protection` finalizer on that Secret to restore accidental deletes while the cluster exists, and removes the finalizer when the cluster is deleted:

```sh
kubectl delete valkeycluster my-cluster
kubectl wait --for=delete secret/valkey-my-cluster-system-passwords --timeout=60s
```

Once the Secret is gone (if it was already deleted before `kubectl wait`, `kubectl get secret valkey-my-cluster-system-passwords --ignore-not-found` prints nothing), uninstall the operator:

```sh
helm uninstall valkey-operator -n valkey-operator-system
```

If the operator is already uninstalled (or downgraded to a version without finalizer release) and a Secret remains stuck in `Terminating`, remove its finalizer manually:

```sh
kubectl patch secret valkey-<cluster>-system-passwords -n <namespace> \
  --type=merge -p '{"metadata":{"finalizers":null}}'
```

## Current limitations

- Requires Valkey 9.0+ for scale-out/in support
  - The operator uses [atomic slot migration](https://valkey.io/topics/atomic-slot-migration/) for scale-out/in.
  - [valkey-search](https://github.com/valkey-io/valkey-search) [cannot use atomic slot migration](https://github.com/valkey-io/valkey-search/issues/473) and triggers Valkey 9.0+ to fallback to legacy slot migration. As a consequence, valkey-search is currently incompatible with the operator.
  - Custom modules that are cluster aware [must declare atomic slot migration support](https://github.com/valkey-io/valkey/blob/9.0/src/valkeymodule.h#L340) or will trigger fallback to legacy slot migration and cannot be used with the operator.
  - All other Valkey bundled modules work with the operator.
- No cert-manager integration (manual TLS Secret only)
- No module support
- No backup/restore
- No default shard-aware anti-affinity (user-configurable via Kubernetes affinity rules)
- No operator-managed external access (LoadBalancer/Ingress)
- The published chart serves `v1alpha1`. 1.0 also serves `v1beta1` and stores that version. `v1alpha1` is removed in 2.0
- Cluster mode only (no standalone or sentinel)

## Next steps

- [ValkeyCluster](./valkeycluster.md) — CRD reference and configuration options
- [Status conditions](./status-conditions.md) — understanding cluster health
- [Using modules](./using-modules.md) - workaround to deploy a Valkey Cluster with modules