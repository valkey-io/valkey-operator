# ValkeyNode Design

ValkeyNode is an internal CRD that abstracts the infrastructure used to create a Valkey pod. ValkeyNodes are not intended to be created by users — they are managed exclusively by parent controllers such as ValkeyCluster.

## Goals

- Separation of concerns: ValkeyNode handles infrastructure; parent controllers handle topology
- Configuration-driven behaviour: ValkeyNode behaviour is determined by spec fields, not coupled to any specific parent CRD
- Reusable across future Valkey deployment modes (standalone, replication, etc.)

## Non-Goals

- Primary election or promotion decisions
- Failover orchestration
- Cluster slot management
- Multi-pod workloads (ValkeyNode always manages a single pod)

## Workload Type

Users can define what workload type to use — either a StatefulSet or Deployment. The reason for this is that Valkey means different things to different users. It can be used as a cache or as a source-of-truth data store. If you're using Valkey as a cache and don't care about data durability, a Deployment is preferable. If you need stable storage and identity, a StatefulSet is more appropriate.

Supporting both workload types is why the distinction is abstracted behind a ValkeyNode CRD.

## Singletons

ValkeyNodes map 1:1 to pods. A ValkeyNode deploys its pod as either a StatefulSet or Deployment, but these workloads always have exactly one replica. This enables precise pod scheduling — for example, placing a primary pod in a specific availability zone while avoiding nodes that already host other primaries.

If an entire Valkey Cluster were deployed into a single StatefulSet, all pods in that StatefulSet would share the same spec, making advanced per-pod scheduling impossible.

See also: [ClickHouse singleton StatefulSet pattern](https://youtu.be/QLLKzOEMkUk?si=kLvKw8AMuvgGCwbT)

## Observability

Abstracting ValkeyNode into its own CRD exposes status fields on the resource, which makes diagnosing cluster state faster. For example, a ValkeyCluster with 3 shards produces the following views:

```
$ kubectl get valkeycluster -o wide
NAME             STATE   REASON           READYSHARDS   AGE
cluster-sample   Ready   ClusterHealthy   3             131m

$ kubectl get valkeynode
NAME                 READY   ROLE      POD                           AGE
cluster-sample-0-0   True    primary   valkey-cluster-sample-0-0-0   130m
cluster-sample-0-1   True    replica   valkey-cluster-sample-0-1-0   130m
cluster-sample-1-0   True    primary   valkey-cluster-sample-1-0-0   130m
cluster-sample-1-1   True    replica   valkey-cluster-sample-1-1-0   130m
cluster-sample-2-0   True    primary   valkey-cluster-sample-2-0-0   130m
cluster-sample-2-1   True    replica   valkey-cluster-sample-2-1-0   130m
```

`kubectl get valkeynode -o wide` also shows the pod IP.

This also makes it straightforward to build admin console tooling that queries the Kubernetes API for cluster state.

## Why Not Direct Pod Management?

The operator could manage pods directly rather than delegating to StatefulSets or Deployments. The reason not to is separation of concerns.

With direct pod management (DPM), if a pod were descheduled, it would be the operator's responsibility to reschedule it. If the operator were unavailable, the cluster would remain degraded. Using a StatefulSet or Deployment delegates pod reconciliation to a separate controller, decoupling cluster health from operator availability.

This design also means the cluster can become less dependent on the operator over time, without breaking changes.

That said, ValkeyNode's abstraction does not preclude direct pod management. A `Direct` WorkloadType could be added in the future to bypass StatefulSet and Deployment entirely — the design accommodates this without structural changes.

## Interaction Contract with Parent Controllers

ValkeyNode is deliberately "dumb" — it reconciles infrastructure without making topology decisions. All cluster-level awareness lives in the parent controller.

**Parents write to spec:**

- `workloadType` — Deployment or StatefulSet
- fields for pod definitions
  - `image`
  - `resources`
  - scheduling constraints
    - `tolerations`
    - `nodeSelector`
    - `affinity`
- `persistence` — storage mode and size
- `config` — all Valkey configuration values (e.g. `cluster-enabled`, `maxmemory`); ValkeyNode applies these as-is without interpretation
- `configRevision`: the pinned config revision the pod boots on. See [Config files](#config-files)
- `valkey.io/replace-stranded-pod` (internal annotation): one-shot UID-scoped replacement token (`pod=<uid>,node=<nodeName>[,pvc=<uid>],unreach=<secs|inf>,notready=<secs|inf>`) set by the parent when `--replace-stranded-members` confirms a stranded `StatefulSet` member holds no slots and is unreachable (for `Terminating` pods, every scraped shard peer flags it `fail`; for `Pending` pods, absence from all peer tables after `CLUSTER FORGET` also satisfies the check). ValkeyNode checks that `--replace-stranded-members` is enabled. With `pvc=` (persistent member), it scales the StatefulSet to 0, waits for `ObservedGeneration`, re-reads the Kubernetes Node uncached (preserving the original pod's toleration bounds if a `Pending` pod vanishes on scale-down) and re-scrapes Valkey state, force-deletes the pod first and then the PVC using `UID` + `ResourceVersion` preconditions (re-checking the Node and Valkey state between deletes, and holding replicas at 0 without forcing the pod if a re-check fails once the PVC is already deleting), recreates the PVC, restores replicas to 1, and clears the annotation. Every re-check reads the Node again after its Valkey scrape. Without `pvc=` (ephemeral member), it leaves StatefulSet replicas and any PVC untouched, re-checks the Node and Valkey state, force-deletes the pod by `UID` + `ResourceVersion`, and clears the annotation once the pod leaves the cache or the Node/Valkey process recovers.

**Parents read from status:**

- `Ready` condition: whether the pod is ready and its workload has rolled out. The deprecated `status.ready` holds the same value for a rolled-back 0.x operator
- `role` - current reported replication role from node
- `podIP` — used by the parent to connect and issue Valkey commands
- `podName` — name of the managed pod
- `appliedACLRevision` — the revision of the operator-managed aclfile the running server was last confirmed to hold, recorded as `ACLApplied` becomes `True`
- `appliedReplicationPasswordHash` and `replicationPasswordAppliedTime` — the sha256 of the replication password last given to the running server with `CONFIG SET primaryauth`, and when it was sent; during a system password rotation the parent keeps the previous password until every server has it
- `appliedLiveConfig`: the live-settable keys of `spec.config` that the server last accepted through CONFIG SET, recorded as `LiveConfigApplied` becomes `True`
- `clusterNodeID` and `dataVolumeUID` — the node's cluster node ID and the UID of the object holding `/data` (the PVC with persistence, the pod without). The ValkeyNode controller is their only writer. It keeps a recorded ID while the volume UID is unchanged and clears it when the volume is replaced or the PVC is missing. Without persistence, a missing pod leaves both fields unchanged. Scale-in and `CLUSTER FORGET` read the ID to find a node whose server is down

Parent controllers are responsible for issuing Valkey commands (`REPLICAOF`, `CLUSTER MEET`, `CLUSTER ADDSLOTS`, `FAILOVER`, etc.) directly against `status.podIP`. ValkeyNode only observes the resulting state and reports it.

## Config files

Each ValkeyNode owns a ConfigMap named `valkey-<name>` that holds its server config in two kinds of key:

- `valkey-<rev>.conf`: a pinned file with the restart-only config. `<rev>` is the first 12 hex characters of the SHA-256 of its content. A key is written once and never rewritten.
- `live.conf`: the live-settable keys, rendered from `status.appliedLiveConfig`. The pinned file ends with `include /config/live.conf`.

The pod mounts `valkey-<spec.configRevision>.conf` as `/config/valkey.conf` and `live.conf` as `/config/live.conf`, both from one ConfigMap volume, so a new `spec.configRevision` changes the pod template.

The parent decides the revision. It keeps the revision the observed workload references while only live-settable keys differ, so a live change rolls nothing. ValkeyNode writes the ConfigMap. It writes a missing `valkey-<rev>.conf` only when the file it renders from its own spec hashes to `spec.configRevision`, so a parent cannot make it mount config its spec does not describe. On a mismatch it reports `Ready=False` with reason `ConfigRevisionMismatch` and leaves the workload alone. A node stored before `spec.configRevision` existed keeps its workload as it is until the parent sets the field.

A revision key is deleted once it is not `spec.configRevision`, the workload template does not reference it, no pod of the node mounts it, and the workload has finished its roll. See [Config revisions](architecture.md#config-revisions) for the details.

## TLS Trust Bundle

`spec.tls.certificates.trustBundle` names a Secret whose `ca.crt` replaces the server secret's `ca.crt` as the root Valkey verifies clients and peers against (`tls-ca-cert-file`). It lets clients present certificates from CAs other than the one that issued the server certificate. The bundle must still include the server's own root, since peers present the server certificate to each other.

- **Mounting.** The `tls-certs` volume becomes a projection: `tls.crt` and `tls.key` from the server secret, `ca.crt` from the bundle, and the server secret's `ca.crt` at `server-ca.crt`. Every path in `valkey.conf` stays the same, so setting a bundle changes the pod template but not the pinned config or its revision. Probes and the metrics exporter verify the server against `server-ca.crt`.
- **Live reload.** Valkey reads `tls-ca-cert-file` only at startup or when its TLS config is set, and `tls-auto-reload-interval` was not observed to reload the CA. So on every reconcile the node controller sets `tls-ca-cert-file` to its unchanged path, which rebuilds the TLS context with the current file. A changed bundle therefore takes effect within the kubelet's volume refresh plus one requeue, without a pod restart, for new connections.
- **ACL first.** The reload runs only once the node's ACL is confirmed loaded, and the node records that ACL's revision in `status.appliedACLRevision`. The ACL and the bundle are separate mounts that the kubelet refreshes independently. A parent that widens the bundle can wait for every node to report the current revision, so a new root is never trusted under a stale ACL, even by a container that restarts mid-update.
- **Status.** The node reports the reload as the `TrustBundleApplied` condition. A failed reload, for example of a malformed `ca.crt`, leaves the server on the roots it last loaded; the node reports `False` and retries every 10 seconds rather than with error backoff, so a fixed bundle is picked up promptly.

## Naming Conventions

Child resources created by ValkeyNode have `valkey-` prepended to the ValkeyNode name. This makes their relationship clear in views like `kubectl get pods`.

| Resource               | Pattern                         | Example                      |
| ---------------------- | ------------------------------- | ---------------------------- |
| Deployment/StatefulSet | `valkey-<name>`                 | `valkey-cluster-sample-0-0`  |
| Config ConfigMap       | `valkey-<name>`                 | `valkey-cluster-sample-0-0`  |
| PVC                    | `valkey-<name>-data`            | `valkey-cluster-sample-0-0-data` |
| Pod                    | Managed by workload controller  | `valkey-cluster-sample-0-0-0` (StatefulSet) |

## Lifecycle and Deletion Behaviour

- **Workload**: Deleted via cascading owner references when the ValkeyNode is deleted.
- The config ConfigMap is deleted with the ValkeyNode the same way. Unused revision keys inside it are deleted earlier, as described in [Config files](#config-files).
- **PVC**: `persistence.reclaimPolicy` decides what happens to the managed PVC when the ValkeyNode is deleted. `Retain` (the default) keeps it, as StatefulSets do, so data survives the node. `Delete` removes it through the node's finalizer. When the parent marks a node with `valkey.io/replace-stranded-pod` (under `--replace-stranded-members`) and replacement passes ValkeyNode's final uncached Node and Valkey scrape checks, ValkeyNode deletes and recreates the stranded node-local PVC regardless of `reclaimPolicy` (if those final checks fail, ValkeyNode aborts and keeps the PVC).
- **Orphaned ValkeyNodes**: If a parent controller (e.g. ValkeyCluster) is deleted with background or foreground cascading deletion, its ValkeyNodes are garbage collected via owner references, and each managed PVC follows the node's reclaim policy. With `--cascade=orphan` the ValkeyNodes lose their ownerReference and stay. They report `Ready=False` with reason `NoParent`, their pods keep running, and the operator no longer reconciles them.

## ValkeyCluster Integration

Users define a ValkeyCluster CRD to describe their cluster topology. The ValkeyCluster controller creates ValkeyNodes one by one, configuring each to form the cluster. This frees the ValkeyCluster controller to focus solely on cluster mechanics — slot distribution, replication topology, failover — rather than individual pod lifecycle.

## Future Uses

While ValkeyCluster is the first top-level CRD, Valkey can also be deployed in standalone or replication modes (with or without Sentinel). The underlying pod configuration is similar across all modes, so the ValkeyNode abstraction is designed to be reused by future CRDs without modification.
