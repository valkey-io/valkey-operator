# Valkey status conditions

The `ValkeyCluster` and `ValkeyNode` custom resources use their `status` fields to provide detailed feedback about the current state of the Valkey cluster and its managed nodes. This document explains the different fields and conditions you can use to monitor and understand cluster and node health.

## Status fields

These top-level fields in `.status` provide a high-level, human-readable summary of the cluster's state.

- **`state`**: A single word that summarizes the overall condition of the cluster. The possible values are:
  - `Initializing`: The cluster is being created for the first time.
  - `Reconciling`: The operator is actively working to bring the cluster to its desired state (e.g., scaling, updating, or recovering).
  - `Ready`: The cluster is healthy, fully functional, and serving traffic.
  - `Degraded`: The cluster is at least partially functional but is in an unhealthy state (e.g., a primary is down, not all replicas are available).
  - `Failed`: The operator has encountered a persistent error and cannot reach the desired state.

- **`reason`**: A machine-readable, `CamelCase` string that provides a brief explanation for the current `state`.

- **`message`**: A detailed, human-readable message explaining the current state.

- **`shards`**: The number of shards currently detected in the Valkey cluster.

- **`readyShards`**: The number of shards that are fully healthy: the shard's primary owns slots, the shard has at least `replicasPerShard` replicas, no node in it is failed by a majority, and every replica is in sync.

- **`failback`**: The shards whose primary is away from `node-index=0`. Each entry contains the shard index, `cause` (`Roll` or `Unplanned`), `replicaSyncedTime` (when the member last became a Ready, synced replica), and `lastAttemptTime` (when the most recent failed failback attempt ended, if any). See [Failback](valkeycluster.md#failback).

---

## Conditions array (`status.conditions[]`)

`conditions[]` follows the standard Kubernetes `metav1.Condition` format:

- **type**: condition name (e.g., `Ready`, `Progressing`)
- **status**: `True`, `False`, or `Unknown`
- **reason**: short machine-readable code (stable)
- **message**: human-readable explanation
- **lastTransitionTime**: time when the condition last changed
- **observedGeneration**: the resource generation the controller observed when setting the condition

---

## Condition types

### Standard conditions

#### `Ready`
Indicates whether the cluster is fully functional and serving traffic.

| Status | Meaning |
|---|---|
| `True` | All shards exist with correct number of nodes, **cluster is healthy**, and topology is complete. |
| `False` | Initial creation, topology changes needed, missing shards/replicas, or infrastructure errors. |

Common reasons when `Ready=False`:
- `ServiceError` – failed to create/update headless service
- `ConfigMapError` – failed to create or update the shared ConfigMap `valkey-<cluster>`, or a ConfigMap of that name exists that the cluster does not own, such as the node ConfigMap of node `cache-0-0` of cluster `cache` when this cluster is named `cache-0-0`
- `UsersACLError` – the aclfile could not be built due to an error not tied to a single user's Secret, such as a failed Secret read or a failed create/update of the internal ACL Secret. It is also reported when `valkey-<cluster>-acl` or `valkey-<cluster>-system-passwords` exists without the cluster controlling it while the cluster still controls the Secret under its old `internal-` name. The message names both: delete or rename the first so the operator can copy the old Secret to it. It is also reported when another object controls one of these Secrets, for example an `ExternalSecret`: the message names that object, and the operator leaves the Secret as it is. It is also set alongside [`Degraded`](#degraded) `SystemPasswordSecretMissing`, while the operator refuses to write the system passwords. The reconcile stops until the next pass. A missing user Secret or key is handled per user and reported on [`Degraded`](#degraded) as `UsersACLUnresolved` instead, so the reconcile carries on
- `OperatorAuthenticationFailed` – one or more nodes reject the operator's `_operator` password. See [`Degraded`](#degraded)
- `SystemUsersACLError` – failed to reconcile system/internal ACL users
- `ValkeyNodeError` – failed to create/update ValkeyNode CRs
- `ValkeyNodeListError` – failed to list ValkeyNodes
- `PodDisruptionBudgetError` – failed to create/update/delete the PodDisruptionBudget
- `TrustBundleError` – a transient failure reading a `clientAuth.ca` source or writing the `valkey-<cluster>-tls-trust` Secret
- `Reconciling` with message `Waiting for cluster pods to become Ready` – the cluster is waiting for a member pod's initial sync readiness gate or for the kubelet to report `PodReady=True`. Topology reconciliation can continue during this wait.
- `InitialSyncGateFailed` – a write of the `valkey.io/initial-sync-complete` readiness gate was refused (403, for example without `patch` on `pods/status`) or conflicted (409). The node walk is held for that pass, so no ValkeyNode is created or rolled and a pod the walk would replace is not left waiting on a gate that cannot be written. The steps after the walk still run. `Progressing` is `True` with the same reason. Any other failed write is reported only by the `InitialSyncGateFailed` event
- `Reconciling` – controller is making changes
- `UpdatingNodes` – rolling update of ValkeyNode CRs in progress
  - while the roll of a shard's primary is on hold, because the shard has no synced replica to fail over to, has only 1 synced replica with `replicasPerShard >= 2` while another replica is still syncing, or the proactive failover to one did not complete, the message names the shard, the node and which of those it is, for example `Updating ValkeyNodes: the roll of shard 2 primary valkey-c-2-0 is waiting, the shard has no synced replica to fail over to` or `Updating ValkeyNodes: the roll of shard 0 primary valkey-c-0-0 is waiting, the shard has only 1 synced replica; waiting for another replica to sync before failing over`. With `replicasPerShard >= 2`, the roll of a shard's last synced replica likewise waits until another replica of the shard has finished its sync, so the primary does not hold the only copy of the shard's data (`Updating ValkeyNodes: the roll of shard 0 replica valkey-c-0-2 is waiting, the shard has no other synced replica`) — except when another replica is unschedulable and the roll drops the required pod anti-affinity term blocking it (see `PodUnschedulable` below and under [`Degraded`](#degraded)). A healthy roll passes through this too, while the replica it rolled first does its initial sync, so the message says where a roll is, not that it is stuck. To catch a roll that runs too long, alert on `valkey_operator_cluster_state_info{state="Reconciling"} == 1` with a `for` clause of your choosing, and read the message for which shard to look at. A failed or timed-out failover also leaves a `FailoverFailed` or `FailoverTimeout` event. The roll also waits at a member whose server container is ready but that the operator cannot connect to, unless the operator reaches another member of its shard that owns slots as primary. Its role is unknown, so the message says so, for example `Updating ValkeyNodes: the roll of shard 0 node valkey-c-0-1 (role unknown) is waiting, the operator cannot reach its pod, whose server container is ready`.
  - without dataset persistence, while the takeover of a dead primary waits for its replica to finish its sync, the message names the shard, the primary and the replica, for example `Updating ValkeyNodes: the takeover of shard 0 primary <id> is waiting for replica <id> to finish its sync, or until the primary has been unreachable for 1m30s`. That limit is six `cluster-node-timeout`s, at most 300 seconds. See [Failure handling](valkeycluster.md#failure-handling)
- `MissingShards` – waiting for all shards to be created
- `MissingReplicas` – waiting for all replicas to be created
- `PodUnschedulable` – Kubernetes cannot schedule one or more Valkey pods. See [`Degraded`](#degraded) for how the roll carries on meanwhile
- `ScaleInBlocked` – scale-in cannot finish: an excess shard owns slots and there is no in-spec primary to drain into, or an excess shard still holds slots, or may, and its nodes are kept
- `SplitClusterBlocked` – disjoint cluster partitions cannot be merged automatically because they have overlapping slot ownership or active peers outside this cluster; manual intervention is required. See [Recovering from `SplitClusterBlocked`](#recovering-from-splitclusterblocked)
- `SlotOwnershipConflict` – nodes claim a shard's slots with the same config epoch, so the roll and scale-in of that shard wait. See [`Degraded`](#degraded)

Common reasons when `Ready=True`:
- `ClusterHealthy` – the cluster is healthy, every node the operator queried lists each member at its current address, and its member pods that carry the initial sync readiness gate report `PodReady=True`

#### `Progressing`
Indicates whether the cluster is being created, updated, or scaled.

| Status | Meaning |
|---|---|
| `True` | Reconciliation in progress (creating resources, adding nodes, etc.). |
| `False` | Cluster matches desired state and is stable. |

Common reasons:
- `Initializing` – initial cluster creation
- `Reconciling` – general reconciliation in progress
- `AddingNodes` – adding nodes to the cluster
- `UpdatingNodes` – rolling update of ValkeyNode CRs in progress
- `RebalancingSlots` – rebalancing hash slots across primaries (scale-out and scale-in)
- `ScaleInBlocked` – scale-in is waiting; see [`Ready`](#ready)
- `SplitClusterBlocked` – auto-merge of split partitions is refused and needs manual intervention (`status=False`)
- `SlotOwnershipConflict` – the roll and scale-in of a shard wait while nodes claim its slots with the same config epoch; see [`Degraded`](#degraded)
- `OperatorAuthenticationFailed` – one or more nodes reject the operator's password, so the controller makes no topology changes (`status=False`)
- `ReconcileComplete` – reconciliation finished (typically with `status=False`)

#### `Degraded`
Indicates whether the cluster is impaired but may still be partially functional.

| Status | Meaning |
|---|---|
| `True` | Cluster has issues but may still serve traffic. |
| `False` (or absent) | Cluster is not degraded. |

Common reasons:
- `NodeAddFailed` – failed to add a node to the cluster
- `RebalanceFailed` – slot rebalancing failed (scale-out or scale-in), including a slot migration that failed asynchronously after `CLUSTER MIGRATESLOTS` accepted it. The message then reads `slot migration from <src> to <dst> failed: <message>`, where `<message>` is the failed job's description from `CLUSTER GETSLOTMIGRATIONS`
- `PodUnschedulable` – Kubernetes scheduler cannot place one or more Valkey pods, for example because strict topology spread constraints cannot be satisfied. While a member's pod is unschedulable, the node walk does not wait at it: it rolls the members of that shard that hold no data, and one replica that holds data at a time, when its roll drops a required pod anti-affinity term that selects that pod and no pod outside the shard and its new pod carries none that selects that pod, while the shard's primary is healthy and no other member of the shard is down. It never rolls the primary past that member, holds any other member that holds data, and does not start the next shard. Each pass held this way still promotes orphaned replicas, re-introduces peers whose address changed, forgets failed nodes, joins new nodes and attaches replicas, so `Ready` can read `Reconciling` for a pass before it returns to `PodUnschedulable`. It does not scale in, rebalance slots, or assign free slots, as on a new cluster. See [Scheduling](valkeycluster.md#scheduling) for which members roll
- `ACLApplyFailed` – one or more nodes report `ACLApplied=False/ApplyFailed`, so the users declared in `spec.acl.users` (or the deprecated `spec.users`) are not in effect on those nodes. See [`ACLApplied`](#aclapplied)
- `UsersACLUnresolved` – one or more users reference a password Secret that is missing, lacks a key listed in `password.secret.keys`, or names no Secret. Only a cluster stored before `password.secret.name` was required can have a user that names no Secret; see the upgrade note under [Users](valkeycluster.md#users). The message names each affected user, its Secret (and the key when the Secret exists but lacks it, or the unset field), and how the user was handled (`previous passwords kept`, `previous ACL line kept`, `disabled`, or `left out`); any node that cannot apply the aclfile is appended to it. Each broken user is handled on its own: a user with previously resolved Secret passwords reuses those password hashes while still applying permission edits from the spec (when upgrading from an older operator whose ACL Secret has no recorded hash counts yet, an already-unresolved user's existing ACL line is kept verbatim until its Secret resolves once or the user is disabled or removed); a user with no prior Secret passwords (including a new user or a brand-new cluster) is omitted until its Secret resolves, except a declared `default` user which stays disabled (`user default off ~* &* +@all`) so Valkey never falls back to its built-in open `default`. Every other user change (additions, edits, removals), system user changes (including enabling the exporter), and topology work carry on. Nodes load the updated aclfile (reporting `ACLApplied=True`), and the operator emits a `UsersACLUnresolved` warning event when the failure appears or changes and a `UsersACLResolved` event once every user resolves. Deleting a user's Secret does not revoke that user; remove the user from `spec.acl.users` or set `state: Disabled` instead (for a cluster still using the deprecated `spec.users`, migrate every user name to `spec.acl.users`, set the target user to `state: Disabled`, and clear `spec.users` in the same update)
- `SystemPasswordSecretMissing` – while a server of the cluster runs, `valkey-<cluster>-system-passwords` does not exist, lacks the current `_operator` or `_replication` password or holds an empty one, or holds one the cluster's aclfile does not accept, as in a backup taken before the last rotation. The operator does not write the passwords, because the running servers would reject them, and it emits a `SystemPasswordSecretMissing` warning event when the refusal appears or its message changes. `Ready` is `False` with `UsersACLError`, and the reconcile stops there and is tried again every 10 seconds. Every ValkeyNode meanwhile reports `ACLApplied=False` with `ApplyFailed`, because the operator cannot read its password. The condition clears on the first pass after the Secret is restored. See [Losing the system passwords Secret](valkeycluster.md#losing-the-system-passwords-secret)
- `OperatorAuthenticationFailed` – one or more nodes report `ACLApplied=False/AuthenticationFailed`: they reject the `_operator` password in the `valkey-<cluster>-system-passwords` Secret. The message names the nodes and the Secret. Those nodes are missing from the operator's view of the cluster, so the controller sets this reason ahead of the shard, replica and slot checks and makes no topology changes until every node accepts the password. Only Ready nodes count: a node that is not Ready is not re-checked, and the readiness checks already cover it. See [Recovering from `AuthenticationFailed`](#recovering-from-authenticationfailed)
- `AwaitingManualTakeover` – a primary with dataset persistence is orphaned without failover quorum. The message names the shard, primary, eligible replica, and the `valkey.io/force-takeover` command that authorizes possible data loss.
- `SplitClusterBlocked` – disjoint cluster membership partitions cannot be merged automatically because one or more partitions have overlapping slot ownership or an active peer outside this cluster. Topology mutations (including slot assignment, rebalancing, and scale-in) pause until the split is resolved. Emits a `SplitClusterBlocked` warning event when the condition first appears or changes; clears automatically once the conflicting or external-peer partition is resolved. See [Recovering from `SplitClusterBlocked`](#recovering-from-splitclusterblocked)
- `StalePrimaryClaimsSlots` – a node still claims a shard's slots with a lower config epoch than the shard's primary, as a primary cut off from the cluster bus does while it keeps its client port and the majority promotes its replica. The message names each such node, its address and both epochs, for example `<id> at 10.0.0.1 claims the slots of shard 0 with config epoch 2, below the epoch 7 of its primary <id> at 10.0.0.2`. Valkey gives slots to the higher config epoch, so the node gives them up and becomes a replica once it hears from the primary again, and the writes it accepted meanwhile are lost. The operator takes the higher-epoch node as the shard's primary, so rolls, failovers and scale-in carry on and `Ready` can be `True`. While `Degraded` reports `UsersACLUnresolved` or `SplitClusterBlocked`, it keeps that reason, and the event alone reports the claim. Emits a `StalePrimaryClaimsSlots` warning event when a claim first appears or the message changes; clears once only the primary claims the shard's slots
- `SlotOwnershipConflict` – nodes claim a shard's slots with the same config epoch, so the operator cannot tell which claim is stale. Once they hear each other, Valkey settles it: the node with the lower node ID takes a new epoch and keeps the slots. The operator treats that node as the shard's primary, but holds the shard until then: no ValkeyNode of the shard is updated, the shard is neither drained nor a drain destination, and its excess ValkeyNodes are kept. `Ready` is `False` and `Progressing` is `True` with the same reason. While another shard's roll is under way, or a later step of the reconcile reports something else, they show that instead, and `Degraded` still names the conflict. Any stale claims are added to the message. While `Degraded` reports `UsersACLUnresolved` or `SplitClusterBlocked`, it keeps that reason, and `Ready`, `Progressing` and the event report the conflict. Emits a `SlotOwnershipConflict` warning event when the conflict first appears or the message changes; clears once the epochs differ

##### Recovering from `SplitClusterBlocked`

Inspect the `Degraded` condition message, pod layout, and each pod's observed cluster table (`CLUSTER NODES`; see [`valkey-cli` in a node's pod](valkeycluster.md#valkey-cli-in-a-nodes-pod)) before making changes:

```sh
kubectl get valkeycluster <name> -n <namespace> -o yaml
kubectl get valkeynodes -n <namespace> -o wide
kubectl exec -n <namespace> <pod> -c server -- valkey-cli --user _operator CLUSTER NODES
```

Which fix applies depends on the reason reported in the condition message:

- **Overlapping slot ownership:** two or more partitions each claim at least one of the same hash slots (split-brain), so merging them automatically would discard writes on the lower-epoch side. Stop client writes to the partition you want to discard, back up any data you need from it, then clear its cluster state:
  - Without `persistence`, delete the pods in the discarded partition; their replacement pods start with an empty `/data` volume and the operator rejoins them via `CLUSTER MEET` and `CLUSTER REPLICATE`.
  - With `persistence`, delete the discarded partition's `ValkeyNode` objects (and their PVCs if `reclaimPolicy` is `Retain`), so the operator recreates them with fresh storage.
  - Alternatively, if you have a user in `spec.acl.users` with `+cluster|reset`, you can run `CLUSTER RESET HARD` on each pod in the discarded partition instead of recreating it. The built-in `_operator` user deliberately omits `+cluster|reset`.
- **Active peer(s) outside this cluster:** a pod lists a confirmed, non-failing peer whose address is not one of this cluster's pods (for example after a manual `CLUSTER MEET` to another cluster). Isolate or stop the external peer (and `CLUSTER FORGET <id>` once marked `fail`, which `_operator` is allowed to run), or recreate the stray pod/`ValkeyNode` (or run `CLUSTER RESET HARD` with an admin user) if it holds no data that belongs in this cluster.

Once no partition has overlapping slots or an active external peer, `SplitClusterBlocked` clears on the next reconcile and normal topology management resumes.

---

### Valkey-specific conditions

#### `ClusterFormed`
Indicates whether all nodes have joined the cluster and meet the desired shard/replica layout.

| Status | Meaning |
|---|---|
| `True` | All shards and replicas are present and joined. |
| `False` | Pending nodes, missing shards, or missing replicas. |

Typical reasons:
- `ClusterFormed` – Cluster is formed
- `MissingShards` – waiting for shards
- `MissingReplicas` – waiting for replicas
- `SplitClusterBlocked` – disjoint cluster partitions cannot be merged automatically; manual intervention is required. See [Recovering from `SplitClusterBlocked`](#recovering-from-splitclusterblocked)

#### `SlotsAssigned`
Indicates whether all **16384** hash slots are assigned to primaries.

| Status | Meaning |
|---|---|
| `True` | All slots are assigned. |
| `False` (or absent) | Some slots remain unassigned. |

Common reasons:
- `AllSlotsAssigned` – all 16384 slots are assigned
- `SlotsUnassigned` – waiting for slots to be assigned

> **Note:** During initial formation of a multi-node cluster, slot assignment waits until every new primary has at least one confirmed peer (a completed `CLUSTER MEET` handshake) so free slots are split evenly in a single pass. If a primary's cluster bus cannot reach any peer, `SlotsAssigned` remains `False` until connectivity recovers.

#### `ConfigurationWarning`
Indicates the operator accepted a spec value it considers risky or deprecated, rather than rejecting or overriding it.

| Status | Meaning |
|---|---|
| `True` | A risky value is in effect; see the reason and message. |
| `False` (or absent) | No configuration warning. |

Common reasons:
- `GracePeriodTooShort` – `spec.terminationGracePeriodSeconds` is below the recommended minimum for the graceful failover on shutdown (`cluster-manual-failover-timeout` plus a buffer). The value is still applied.
- `StartupProbeTooShort` – on a cluster without dataset persistence that has replicas, `spec.probes.startup` gives up in less than 400 seconds (`initialDelaySeconds` + (`failureThreshold` − 1) × `periodSeconds`). A restarted primary can wait up to six `cluster-node-timeout`s, at most 300 seconds, for a replica hand-off before the server starts, and a shorter startup probe restarts the container into the same wait. The message names the `failureThreshold` that covers 400 seconds. The value is still applied. See [Startup window](valkeycluster.md#startup-window).
- `UnsupportedConfigDirective` – one or more user-set `spec.config` directives were dropped from the rendered `valkey.conf` because the operator could not determine the image version, or the detected Valkey version does not support them. The condition message names each directive, the minimum version, and the detected version or detection failure.
- `ServiceAccountNotFound` – `spec.serviceAccountName` names a ServiceAccount that does not exist in the cluster namespace. Pod admission rejects each ValkeyNode pod until the ServiceAccount is created.
- `ServiceAccountLookupFailed` – the operator could not verify that `spec.serviceAccountName` exists, for example because of a transient API error. This lookup is advisory; pod admission still enforces the ServiceAccount requirement.
- `DeprecatedField` – the spec still stores `spec.users` or a non-zero `spec.replicas`. The cluster keeps reconciling. A new or changed value is rejected. See [Migrating from `spec.users`](valkeycluster.md#migrating-from-specusers) and [Migrating from `spec.replicas`](valkeycluster.md#migrating-from-specreplicas).
- `MultipleConfigurationWarnings` – more than one configuration warning is active at the same time. The controller combines them into a single `ConfigurationWarning` condition with this reason, and the message lists all active warnings. A `Warning` event is emitted for each warning, and the condition clears on the next reconcile once the offending input is no longer present.

#### `TLSEndpointWarning`
Non-blocking warning when TLS is enabled and discovery still uses IP announce (default or explicit `preferredEndpointType: IP`). `Ready` may stay `True`.

| Status | Meaning |
|---|---|
| `True` | TLS is set and announce is IP; clients re-dialing pod IPs after `CLUSTER SLOTS` often fail certificate name checks. Prefer `networking.discovery.preferredEndpointType: Hostname` and DNS SANs for pod FQDNs. |
| `False` (or absent) | No TLS, or Hostname announce is selected. |

Common reasons:
- `TLSWithIPAnnounce` – TLS with IP preferred endpoint type.

#### `TLSConfigured`
Reports whether the operator-managed trust bundle `valkey-<cluster>-tls-trust` is in place. Set only while `networking.tls.clientAuth.ca` is non-empty; absent otherwise. See [Trusting a separate client CA](mtls.md#trusting-a-separate-client-ca).

| Status | Meaning |
|---|---|
| `True` | The trust bundle holds the server root and every `clientAuth.ca` root. |
| `False` | The trust bundle does not hold every `clientAuth.ca` root, for the reason given below. If a source could not be read, the bundle keeps that source's last good roots; if no node uses the bundle yet, nodes verify clients against the server secret's `ca.crt` alone. |

Common reasons:
- `TrustBundleReady` – the trust bundle is up to date.
- `TrustSourceNotFound` – a referenced Secret or ConfigMap, or its key, does not exist.
- `TrustSourceInvalid` – a source's key holds neither PEM certificates nor a SPIFFE bundle with an X.509 authority.
- `TrustBundleConflict` – a Secret named `valkey-<cluster>-tls-trust` exists but the cluster does not control it. The operator never adopts or writes it, and nodes stay on the server root.
- `TrustBundlePending` – while anything mounts the bundle, new `clientAuth.ca` roots are held back until every node confirms it runs the current ACL (`status.appliedACLRevision`); only those roots wait. A bundle nothing mounts is written whole and reports `TrustBundleReady`. Removed roots are dropped and the server secret's current root is added at once.
- `TrustBundleRejected` – the API server refused to store `valkey-<cluster>-tls-trust`, for example because it is over the 1 MiB Secret limit or an admission policy denies it. The Secret keeps its current contents, and the rest of the reconcile carries on.

#### `ReconciliationPaused`
Set while the cluster carries the `valkey.io/pause-reconciliation: "true"` annotation. The operator changes nothing in the cluster until the annotation is removed, so the other conditions keep the values they had when the pause began. See [Pausing reconciliation](valkeycluster.md#pausing-reconciliation).

| Status | Meaning |
|---|---|
| `True` | Reconciliation is paused. |
| (absent) | Reconciliation runs. The condition is removed on resume, with a `ReconciliationResumed` event. |

Common reasons:
- `PauseAnnotationSet` – the pause annotation is set to `"true"`.

#### `NodesUnreachable`
Non-blocking. Set when the operator could not query a pod, or when it keeps a primary's slots assigned because it could not reach that primary. `Ready` is not affected. The message names each address and node id, and whether the connection or which command failed, for example `slots stay assigned to primary <id> at <address> (CLUSTER INFO failed); a replica still follows it` or `could not query <address> (id <id>, CLUSTER NODES failed)`.

| Status | Meaning |
|---|---|
| `True` | A pod could not be queried, or the slots of a primary the operator could not reach are not given to a new primary. |
| (absent) | Every pod answered and no slots are held. |

Common reasons:
- `NodeQueryFailed` – the operator could not query a pod: the connection failed, or a cluster command returned an error or an empty reply. A primary that answered `CLUSTER MYID` before a later command failed is still treated as up: it is not taken over, it counts toward failover quorum when its own `CLUSTER NODES` lists slots, unless the cluster has marked it failed or a counted primary owns any of them, and its slots are not given to a new primary.
- `SlotsHeldForUnreachablePrimary` – a replica still follows a primary the operator could not reach, so that primary's slots stay assigned to it, even after its pod is gone. A primary that only failed a command keeps serving them; one that is down leaves them unserved until a replica takes over, through Valkey's own failover or a manual one.

The condition lists every pod the pass could not query. A Warning, with the action `QueryNodes`, is emitted only for a pod whose ValkeyNode is Ready and that failed a command rather than the connection, or for a held primary whose ValkeyNode is Ready or gone, when such an entry appears or the reason these entries give changes. Pods the operator is rolling or that are still starting are not Ready, so they stay in the condition without a Warning, and so do connection failures.

While no pod of a shard could be queried, the operator cannot tell which one is its primary. If one of them replied, even with an error, still has slots by its own `CLUSTER NODES` or a peer's, and is not marked failed by the cluster, that shard's roll waits rather than restart the primary first, and `Ready` is `False` with reason `UpdatingNodes`. A pod that refused `CLUSTER MYID` is taken for the node ID its ValkeyNode recorded in `status.clusterNodeID`, or, until it records one, for the primary a peer lists at its pod IP. A pod that cannot be dialled, or that the cluster has marked failed, does not hold the roll, so a spec change can still reach a primary that keeps crashing.

#### `ExporterPasswordHeld`
Non-blocking. Set when the metrics exporter's previous password is still accepted more than five minutes after a [system password rotation](valkeycluster.md#system-password-rotation) switched to the new one, whether or not rotation is still turned on. `Ready` is not affected, and the other system passwords keep rotating.

| Status | Meaning |
|---|---|
| `True` | The metrics exporter in the pods named in the message started before the switch, or within five minutes after it, so it may still send the previous password. That password stays accepted until those pods restart; restart them one at a time to finish the exporter's rotation. |
| (absent) | No previous exporter password is held, or the switch was less than five minutes ago. |

Common reasons:
- `ExporterNotRestarted` – the exporter container has not started again since the switch.

#### `PrimaryDisplaced`
Set while at least one shard's primary is away from `node-index=0` and the cluster either enables failback or configures primary spread or zone pinning. It does not affect `Ready`. See [Failback](valkeycluster.md#failback).

| Status | Meaning |
|---|---|
| `True` | A shard's primary is away from `node-index=0`. The message names the lowest such shard and what failback is waiting for. |
| absent | The primaries are in place, or the cluster has neither failback nor primary placement configured. |

Common reasons:
- `FailbackWaitingForReplica` – the `node-index=0` member is not yet a Ready replica in sync with the primary.
- `FailbackWaitingForQuietPeriod` – the member is in sync; failback waits until the quiet period ends at the time given in the message.
- `FailbackWaitingForCluster` – failback is due and waits for the rest of the cluster to be healthy.
- `FailbackDisabled` – failback is disabled and a primary is away from its configured placement.

---

### ValkeyNode conditions

`ValkeyNode` resources are internal resources created by the operator for each Valkey cluster member. Their conditions are useful when debugging why a cluster is still reconciling, especially when persistence is enabled.

#### `Ready`
Indicates whether the ValkeyNode pod is ready and the backing workload has completed rollout. Controllers and `kubectl get valkeynodes` read this condition. The deprecated `status.ready` still holds the same value, so a rolled-back 0.x operator can read it.

| Status | Meaning |
|---|---|
| `True` | The pod is running, ready, the workload is rolled out to the current spec, and `DatasetPersisted` is set. |
| `False` | The pod is missing, not ready, rolling out, waiting for `DatasetPersisted`, or blocked by an infrastructure dependency such as a PVC. |

Common reasons when `Ready=False`:
- `PodNotReady` – pod is missing, not ready, or the workload has not finished rolling out. Also used while the pod is ready and rolled out but `DatasetPersisted` has not been measured yet, for example while the server refuses connections; the message then says so.
- `PersistentVolumeClaimPending` – persistence is enabled and the managed PVC is missing or not yet bound.
- `ServiceError` – `spec.service` is set and a Service the node does not own already has the per-node Service name. Used only when the pod is Ready and the workload has rolled out; before that the pod or PVC reason stays.
- `NoParent` – the node has no controller ownerReference to a `valkey.io` `ValkeyCluster`. The operator creates or updates no workload, Service or ConfigMap for the node and leaves the existing ones and the pod as they are. It still manages the persistence finalizer, and deleting the node still runs its finalizers. A ValkeyNode created by hand, or left behind by `kubectl delete valkeycluster <name> --cascade=orphan`, gets this reason. If the cluster was paused when it was deleted, its nodes keep the `valkey.io/pause-reconciliation` annotation and stay paused. They report `NoParent` after someone removes the annotation.
- `ConfigRevisionMismatch` – the node's ConfigMap has no `valkey-<rev>.conf` key for `spec.configRevision`, and the pinned file the node renders from its own spec hashes to a different revision. The node writes no revision key and leaves the workload alone. Its status still follows the pod. When the pod is up, the node still applies live config, ACL and the trust bundle, and writes the applied values to `live.conf`. Once the parent finds the expected key gone, it names the revision the spec renders, which clears the reason, and the node rolls through the usual one-at-a-time gate. See [Config revisions](architecture.md#config-revisions).
- `ConfigMapError` – the node could not write its ConfigMap `valkey-<node>`, or a ConfigMap of that name exists that the node does not own, such as another cluster's shared ConfigMap. The node leaves the ConfigMap and the workload alone. Its status still follows the pod, and when the pod is up the node still applies live config, ACL and the trust bundle.
- `InvalidPodTemplate` – a container probe in the node's pod template, after the `spec.containers` patches, has no handler or more than one, which Kubernetes rejects. The message names each container and probe, for example `container "server" livenessProbe has no handler`. The node does not create or update its StatefulSet or Deployment, so its pod keeps running on its current template, and a new node gets no pod. Its status still follows the pod, and when the pod is up the node still applies live config, ACL and the trust bundle. It clears once the patch is fixed. See [Changing probes](valkeycluster.md#changing-probes).

Common reasons when `Ready=True`:
- `PodRunning` – pod is running, ready, and the workload is rolled out.

#### `PersistentVolumeClaimReady`
Indicates whether the managed PVC for a persistent ValkeyNode exists and is bound.

| Status | Meaning |
|---|---|
| `True` | The managed PVC is `Bound` and can be mounted by the pod. |
| `False` | The managed PVC does not exist yet or is not bound. |

Common reasons:
- `PersistentVolumeClaimPending` – PVC is missing or still pending.
- `PersistentVolumeClaimBound` – PVC is bound.

#### `PersistentVolumeClaimSizeReady`
Indicates whether the managed PVC has satisfied the requested storage size.

| Status | Meaning |
|---|---|
| `True` | The PVC capacity is at least the requested `spec.persistence.size`. |
| `False` | The PVC is not bound, expansion is still running, expansion is pending, or expansion cannot be satisfied. |

Common reasons:
- `PersistentVolumeClaimSizeSatisfied` – PVC capacity satisfies the requested size.
- `PersistentVolumeClaimResizePending` – PVC is waiting for binding, controller expansion, or node-side filesystem resize.
- `PersistentVolumeClaimResizeInProgress` – PVC expansion is actively in progress.
- `PersistentVolumeClaimResizeInfeasible` – PVC expansion failed or cannot be completed without operator action.

#### `LiveConfigApplied`
Indicates whether the running Valkey process accepted the live settings or their reset defaults through `CONFIG SET`.

The condition is absent when no allowlisted keys remain in `spec.config` and any required resets have succeeded. The cluster controller treats an absent condition as `True`.

| Status | Meaning |
|---|---|
| `True` | The server accepted the requested live settings and any resets. |
| `False` | `CONFIG SET` failed. The running config may differ from `spec.config`, or the server may have refused the default for a removed key. The cluster controller waits for the node to recover. |

Common reasons when `LiveConfigApplied=False`:
- `ApplyFailed` – `CONFIG SET` returned an error (e.g. a permissions error or an invalid value). The message field contains the current error, although the connection's local address (IP and port) may be from an earlier attempt.
- `AuthenticationFailed` – the node rejected the operator's `_operator` password (`WRONGPASS`), so no `CONFIG SET` was sent. The node controller also sets `ACLApplied` to this reason. See [Recovering from `AuthenticationFailed`](#recovering-from-authenticationfailed)

Common reasons when `LiveConfigApplied=True`:
- `Applied` – Live config applied successfully.

> **Note:** The node controller retries failed applications with exponential backoff and emits a `LiveConfigApplyFailed` warning on each failure. Removing the offending key sends its Valkey default. If the server also refuses that default, set the key to a value it accepts. For example, a server with a low file descriptor limit can reject the default `maxclients` of 10000.

#### `ACLApplied`
Indicates whether the ACL the cluster controller wrote, covering `spec.acl.users` (or the deprecated `spec.users`) and the operator's system users, is loaded on the running Valkey process. The ACL is applied with `ACL LOAD` on the mounted aclfile, so an ACL change takes effect without a pod roll and does not enter `spec.workloadRevision`.

This condition is set once the node is ready and mounts an ACL Secret. An edit reads `False` until the mounted aclfile refreshes (the projected Secret volume is updated lazily by kubelet) and the server loads it.

| Status | Meaning |
|---|---|
| `True` | The desired user set, their password hashes, and the current ACL revision are loaded on the server. |
| `False` | The reload ran but the running ACL does not yet match the desired revision (for example the mounted aclfile has not refreshed yet), or the reload failed. |

Common reasons when `ACLApplied=False`:
- `PendingPropagation` – the reload read a stale mounted aclfile; the node retries until the projected volume catches up.
- `ApplyFailed` – `ACL LOAD` or the follow-up read returned an error. The message field contains the current error, although the connection's local address (IP and port) may be from an earlier attempt.
- `AuthenticationFailed` – the node rejected the operator's `_operator` password (`WRONGPASS`), so the operator can neither apply nor check the ACL. The message names the system passwords Secret. The operator connects as `_operator` only and does not change the password itself; the condition clears on the next node reconcile after the node accepts the password again. See [Recovering from `AuthenticationFailed`](#recovering-from-authenticationfailed)

Common reasons when `ACLApplied=True`:
- `Applied` – the desired ACL revision is loaded.

> **Note:** The operator appends a disabled bookkeeping user, `_operator_acl_revision`, to the aclfile. Its only password is a hash of the whole managed ACL, so a node reports `ACLApplied=True` only once the running server has loaded that exact revision. This keeps the condition honest for permission-only edits, which leave every user and password unchanged but still change the revision hash. The user is disabled (`off`) and cannot authenticate; it is expected to appear in `ACL LIST`. The condition does not block the cluster controller's one-at-a-time progress, but a failure it cannot resolve is carried up: while any node reports `ApplyFailed`, the cluster sets [`Degraded`](#degraded) with reason `ACLApplyFailed` and a message naming the nodes, and `status.state` reports `Degraded` because it takes that condition ahead of `Ready`. `PendingPropagation` is deliberately not carried up, since it is the normal state after every ACL edit and clears itself once the mounted aclfile catches up. On a failed apply the node controller emits a `LiveACLApplyFailed` warning event and retries with backoff. Once the condition is `True`, the node records the revision it confirmed in `status.appliedACLRevision`. `AuthenticationFailed` is carried up as `Degraded` with reason `OperatorAuthenticationFailed` instead.

##### Recovering from `AuthenticationFailed`

The node's running ACL no longer accepts the `_operator` password in `valkey-<cluster>-system-passwords`. Which fix applies depends on which side changed:

- The Secret changed, for example it was deleted and the operator generated new passwords. Write the previous `_operator` and `_replication` values back into the Secret. Running pods still hold them in the server container's `VALKEYCLI_AUTH` and `PRIMARY_AUTH` environment variables. Leave `_exporter` at its new value, since the exporter image has no shell to read its old one from. The operator then rewrites the internal ACL Secret and every node reloads it. With the exporter enabled, each pod's exporter reports `redis_up 0` until it restarts and reads the new `_exporter`. To restart it without restarting the server container, run `kubectl debug <pod> --image=busybox --target=metrics-exporter --profile=baseline -- kill 1` in each pod.
- The server's password changed while the Secret did not, for example an `ACL SETUSER _operator` run by hand. Run `ACL LOAD` on the node as a user allowed to run it, or restart the pod. Either reloads the mounted aclfile. The liveness probe treats `NOAUTH` as alive so the kubelet does not restart the server container over a password mismatch, while the readiness probe still fails until `ACL LOAD` or a restart fixes it (it passes when `acl.users` declares an open `default` user).

The node controller retries a node that rejects the password every 10 seconds, so the node condition clears within about 10 seconds of the fix. The cluster's `Degraded` condition clears on the cluster reconcile after that.

#### `TrustBundleApplied`
Indicates whether the running Valkey process has loaded the trust bundle named by `spec.tls.certificates.trustBundle` as its `tls-ca-cert-file`. The bundle is reloaded live, with `CONFIG SET tls-ca-cert-file` on its unchanged path, so a changed bundle takes effect for new connections without a pod roll.

This condition is set once the node is ready, its ACL is applied, and it has a trust bundle. It is absent on a node without one.

| Status | Meaning |
|---|---|
| `True` | The mounted trust bundle was reloaded in the last reconcile. |
| `False` | The reload failed. The server keeps the roots it last loaded. |

Common reasons when `TrustBundleApplied=False`:
- `ApplyFailed` – `CONFIG SET tls-ca-cert-file` returned an error, for example because the mounted `ca.crt` is malformed. The message field contains the current error.

Common reasons when `TrustBundleApplied=True`:
- `Applied` – the mounted trust bundle is loaded.

> **Note:** On a failed reload the node controller emits a `TrustBundleReloadFailed` warning event and retries every 10 seconds, not with exponential backoff, so a fixed bundle is picked up within one retry of the mounted file refreshing.

#### `DefaultUserSessionsOpen`
Indicates whether connections may be logged in as Valkey's `default` user. When an `ACL LOAD` turns `default` off, Valkey copies the new rules into the existing user, and a connection that authenticated while `default` was on stays logged in with the disabled `default`'s permissions. The node controller closes those connections with `CLIENT KILL USER default` and uses this condition to remember that a close is owed until it succeeds.

The condition depends only on what the server reports, not on the aclfile Secret, the mounted file or `status.appliedACLRevision`. It is absent on a node that has never been seen with `default` on. It is not part of `Ready`, but a failed close also fails the node's ACL apply: `ACLApplied` goes `False` with reason `ApplyFailed`, and the cluster reports `Degraded` until the retry succeeds.

| Status | Meaning |
|---|---|
| `True` | `default` is on, or it was turned off and its connections have not been closed yet. |
| `False` | `default` was turned off and the connections logged in as it were closed. |
| absent | The node has never been seen with `default` on. |

Common reasons when `DefaultUserSessionsOpen=True`:
- `DefaultUserEnabled` – `default` is on, for example because the cluster declares an open `default` in `acl.users`. Nothing is closed while it stays on.
- `CloseFailed` – `default` is off, but `CLIENT KILL USER default` failed. The message field contains the error. The node controller emits a `DefaultUserSessionsCloseFailed` warning event and retries on the next reconcile.

Common reasons when `DefaultUserSessionsOpen=False`:
- `SessionsClosed` – the connections were closed when `default` was turned off.

> **Note:** Valkey reports clients that have connected but not yet sent `AUTH` as `default` too, so the kill also drops those, and they reconnect. It runs once for each time `default` goes from on to off, before the operator checks that the mounted aclfile has caught up with the Secret, so a lagging mount does not delay it. It runs once more if the node's server restarts while a close is pending, or if recording a successful close fails. ACL changes made while `default` is already off do not run it.

#### `DatasetPersisted`
Indicates whether the server the node's pod runs on the current pod template persists its dataset to the PVC. The ValkeyCluster controller reads it to decide whether a dead primary's replica is taken over without approval (see [Failure handling](valkeycluster.md#failure-handling)).

The node controller measures it with `CONFIG GET save appendonly` once the pod is ready and the workload has rolled out, so the values are the ones in effect, whatever set them: the generated config, `spec.config`, `spec.containers` command or args, an include, or a `CONFIG SET`. Before it writes a new pod template to the StatefulSet or Deployment, it removes the condition, so a condition that is present was measured on a pod of the current template. A pod replaced on the same template keeps it.

| Status | Meaning |
|---|---|
| `True` | `save` is not empty or `appendonly` is `yes`. |
| `False` | The node has no `persistence`, or RDB snapshots and AOF are both off. |
| `Unknown` | The server refused `CONFIG GET`, for example with an unknown command, `NOPERM`, an authentication or TLS error. Written only when the condition is absent; a measured value stays. |
| absent | Not measured on the current template yet. A refused, timed out or closed connection leaves the condition as it is and retries. |

Common reasons:
- `PersistenceEnabled` – `True`. The message shows `save` and `appendonly`.
- `PersistenceDisabled` – `False`: RDB snapshots and AOF are both off. The message shows the values.
- `NoPersistentVolume` – `False`: the node has no `persistence`. The server is not asked.
- `MeasurementFailed` – `Unknown`. The message field contains the error.

> **Note:** A `CONFIG SET save` or `CONFIG SET appendonly` sent to a node directly, bypassing the operator, is seen at the node's next reconcile, which measures again. The operator does not guarantee a takeover decision follows such a change made between two measurements.

#### `WorkloadRollPending`
Indicates that a rolling pod-template update is intentionally deferred: the ValkeyNode controller has built a pod template that differs from the observed StatefulSet or Deployment, but `spec.workloadRevision` has not yet authorized that template. This is expected staging while the cluster advances rolls one node at a time, not an error.

The ValkeyCluster controller owns `spec.workloadRevision` (a hash of the fully built pod template). It advances the field one node at a time (replicas first, with proactive failover before primaries when the update implies a real pod roll). A node only applies a rolling template update when the hash it computes matches `spec.workloadRevision`. A node without a ValkeyCluster parent is not reconciled at all, see `NoParent` under [`Ready`](#ready).

| Status | Meaning |
|---|---|
| `True` | Desired template hash does not match `spec.workloadRevision`; rolling update is waiting for authorization. |
| `False` or absent | No pending workload template roll. |

Common reasons when `WorkloadRollPending=True`:
- `AwaitingWorkloadRevision` – waiting for the ValkeyCluster controller to set `spec.workloadRevision` to the desired template hash.

> **Note:** First-time backfill of an empty `spec.workloadRevision` (operator upgrade onto this feature) is bookkeeping only and does not fail over primaries. A non-empty revision change (for example an image-driven template change) is staged like any other Spec roll. ACL edits do not change the template and are applied live instead (see [`ACLApplied`](#aclapplied)).

Example commands:

```bash
# View internal nodes and their readiness
kubectl get valkeynodes

# Inspect PVC-related conditions for a node
kubectl get valkeynode my-cluster-0-0 -o jsonpath='{.status.conditions[?(@.type=="PersistentVolumeClaimReady")]}'
kubectl get valkeynode my-cluster-0-0 -o jsonpath='{.status.conditions[?(@.type=="PersistentVolumeClaimSizeReady")]}'
```

---

## State transitions

The high-level `state` is derived from conditions (priority order):

1. `Degraded=True` → `state=Degraded`
2. `Ready=True` → `state=Ready`
3. `Progressing=True` → `state=Reconciling`
4. `Ready=False` with no other stronger signal → `state=Failed`

> **Note:** `Initializing` is the kubebuilder default for `status.state` and is visible briefly on a brand-new cluster before the controller first updates the status to `Reconciling`.

### Visual flow

```mermaid
stateDiagram-v2
  [*] --> Initializing: CRD default (before first reconcile)
  Initializing --> Reconciling: Controller first runs / Progressing=True
  Reconciling --> Ready: Ready=True
  Ready --> Reconciling: Spec changed / Progressing=True
  Ready --> Degraded: Issues detected / Degraded=True
  Degraded --> Ready: Issues cleared / Degraded=False and Ready=True
  Reconciling --> Failed: Unrecoverable
  Degraded --> Failed: Unrecoverable
```

---

## Kubernetes Events

Events complement the status conditions described above. While `conditions` represent the current state of the cluster (e.g., `Ready=True`), events provide a historical timeline of actions and changes (e.g., "Created deployment 1 of 6"). Use conditions for monitoring the current state and events for understanding what happened and troubleshooting issues.

### Event types

Events are categorized as:
- **Normal**: Successful operations and informational messages
- **Warning**: Failures, errors, or degraded conditions

### Infrastructure events

These events are emitted during the creation and management of Kubernetes resources.

| Event Type | Type | Description |
|---|---|---|
| `ServiceCreated` | Normal | Headless Service is created |
| `ServiceUpdateFailed` | Warning | Service update fails |
| `ConfigMapCreated` | Normal | ConfigMap with Valkey configuration is created |
| `ConfigMapUpdateFailed` | Warning | ConfigMap creation/update fails |
| `ValkeyNodeCreated` | Normal | ValkeyNode CR is created for a shard/replica position |
| `ValkeyNodeUpdated` | Normal | ValkeyNode CR spec is updated (rolling update) |
| `ValkeyNodeFailed` | Warning | Failed to create or update a ValkeyNode CR |
| `NoParent` | Warning | A ValkeyNode has no `ValkeyCluster` controller ownerReference, so the operator stops reconciling it. Emitted when the node's `Ready` reason changes to `NoParent` |
| `InvalidPodTemplate` | Warning | A container probe in a ValkeyNode's pod template has no handler or more than one, so the node keeps its current workload. Emitted when the node's `Ready` condition does not already report that problem |
| `PodDisruptionBudgetCreated` | Normal | PodDisruptionBudget is created |
| `PodDisruptionBudgetUpdated` | Normal | PodDisruptionBudget is updated |
| `PodDisruptionBudgetDeleted` | Normal | PodDisruptionBudget is deleted (policy set to Disabled) |
| `InitialSyncGateFailed` | Warning | The `valkey.io/initial-sync-complete` readiness gate could not be updated on a pod. |

### Cluster topology events

These events track the formation and changes to the Valkey cluster topology.

| Event Type | Type | Description |
|---|---|---|
| `ClusterMeetBatch` | Normal | Isolated nodes introduced to the cluster in batch |
| `SplitPartitionsMerged` | Normal | Disjoint cluster membership partitions re-introduced via `CLUSTER MEET` |
| `SplitClusterBlocked` | Warning | Disjoint cluster partitions cannot be auto-merged due to overlapping slot ownership or active external peers |
| `StalePrimaryClaimsSlots` | Warning | A node claims a shard's slots with a lower config epoch than the shard's primary; emitted when a claim first appears or the message changes |
| `SlotOwnershipConflict` | Warning | Nodes claim a shard's slots with the same config epoch, so the shard's roll and scale-in wait; emitted when the conflict first appears or the message changes |
| `ClusterMeetFailed` | Warning | CLUSTER MEET command fails |
| `StaleAddressesHealed` | Normal | A node listed a member at an old address, as after every pod of a persistent cluster restarts at once, and the operator re-introduced the member to that node with CLUSTER MEET. `Ready` stays `False` while any node lists a member at an old address, including on a pass where every CLUSTER MEET fails |
| `PrimariesCreated` | Normal | Slot assignment completed for new primary nodes (batch) |
| `PrimaryCreated` | Normal | Primary node created with slot assignment |
| `SlotAssignmentFailed` | Warning | Slot assignment to primary fails |
| `SlotAssignmentDeferred` | Warning | Slot assignment was deferred because `CLUSTER BUMPEPOCH` did not advance the primary's configEpoch past the cluster or prior slot owner's epoch |
| `ReplicasAttached` | Normal | Replica nodes attached to their primaries (batch) |
| `ReplicaCreated` | Normal | Replica created for a primary |
| `ReplicaCreationFailed` | Warning | Replica creation fails |

### Slot rebalancing events

These events are emitted during scale-out slot rebalancing.

| Event Type | Type | Description |
|---|---|---|
| `SlotsRebalancing` | Normal | Slot migration is in progress between shards |
| `SlotsRebalancePending` | Normal | Waiting for the migration source and target to learn each other through gossip before moving slots |
| `SlotRebalanceFailed` | Warning | Slot rebalancing failed, including an asynchronous `CLUSTER MIGRATESLOTS` job failure read back from `CLUSTER GETSLOTMIGRATIONS`; a scale-in drain whose migration failed asynchronously emits this event too |

### Scale-in events

These events are emitted during scale-in operations.

| Event Type | Type | Description |
|---|---|---|
| `SlotsDraining` | Normal | Slots are being migrated away from a draining shard |
| `ValkeyNodeDeleted` | Normal | ValkeyNode for a drained shard is deleted |
| `DrainFailed` | Warning | Failed to drain excess shards for a reason other than an asynchronously failed slot migration |
| `SlotRebalanceFailed` | Warning | A drain migration failed asynchronously after `CLUSTER MIGRATESLOTS` accepted it; same failure class as the rebalance event above |
| `ScaleInBlocked` | Warning | An excess shard owns slots with no in-spec primary to drain into, or an excess shard still holds slots, with or without a reachable primary, or has a recorded node ID the scrape does not show, or has an unreachable node listed without slots while some slots have no owner in any scraped table, or has an unreachable node with no recorded node ID while some slots have no owner that answered, or no node answered the scrape |

### Proactive failover events

These events are emitted during proactive primary failovers (e.g., when a primary pod is being replaced due to a rolling update).

| Event Type | Type | Description |
|---|---|---|
| `FailoverInitiated` | Normal | A `CLUSTER FAILOVER` command was sent to a replica to take over as primary |
| `FailoverFailed` | Warning | The operator could not confirm that the failover completed (e.g., the command failed or the replica restarted) |
| `FailoverTimeout` | Warning | The failover did not complete within the allowed timeout |
| `FailoverCompleted` | Normal | The replica has successfully become the new primary |

### Failback events

These events are emitted when the operator moves a shard's primary back to its `node-index=0` member. See [Failback](valkeycluster.md#failback).

| Event Type | Type | Description |
|---|---|---|
| `FailbackInitiated` | Normal | A `CLUSTER FAILOVER` command was sent to the `node-index=0` member |
| `FailbackFailed` | Warning | The operator could not confirm that the failback completed (e.g., the command failed or the `node-index=0` member restarted) |
| `FailbackTimeout` | Warning | The failback did not complete within the allowed timeout |
| `FailbackCompleted` | Normal | The `node-index=0` member is the shard's primary again |

### Recovery events

These events are emitted when the operator intervenes to recover the cluster.

| Event Type | Type | Description |
|---|---|---|
| `ReplicasTakenOver` | Normal | Orphaned replicas promoted via `CLUSTER FAILOVER TAKEOVER`, for shards Valkey's own election cannot recover |
| `TakeoverFailed` | Warning | Without dataset persistence, a `CLUSTER FAILOVER TAKEOVER` failed. The operator retries it on each reconcile while the primary stays unreachable. Rolls in other shards carry on meanwhile |
| `TakeoverWaitingForSync` | Warning | Without dataset persistence, a `CLUSTER FAILOVER TAKEOVER` waits for the replica to finish its sync, since the primary's pod can still restart with its data, for up to six `cluster-node-timeout`s, capped at 300 seconds. Emitted when the set of waiting takeovers changes |
| `AwaitingManualTakeover` | Warning | A primary with dataset persistence is orphaned without quorum; identifies the failed primary, eligible replica, and annotation command to authorize takeover |
| `ForceTakeoverFailed` | Warning | An approved attempt failed or its reply was lost. Check the topology before approving another attempt |
| `ReplicaReattached` | Normal | A stranded replica still following a demoted or gone slotless primary was reattached to the shard's current slot-owning primary via `CLUSTER REPLICATE` |
| `ReplicaReattachFailed` | Warning | `CLUSTER REPLICATE` failed while trying to reattach a stranded replica to the shard's current slot-owning primary |
| `PrimaryEpochBumped` | Normal | A shard primary's configEpoch was bumped via `CLUSTER BUMPEPOCH` above a stale slotless ghost-master epoch peers still held for one of its replicas |
| `PrimaryEpochBumpFailed` | Warning | `CLUSTER BUMPEPOCH` failed on a shard primary while trying to clear a stale slotless ghost-master epoch peers still held for one of its replicas |

### Maintenance events

These events are emitted during cluster maintenance operations.

| Event Type | Type | Description |
|---|---|---|
| `StaleNodeForgotten` | Normal | Stale node is forgotten from the cluster |
| `NodeForgetFailed` | Warning | Forgetting a node fails |
| `StaleNodeForgetHeld` | Warning | A failed node is not forgotten while a ValkeyNode that records its ID, or a replica of it that did not answer, may bring it back. Repeats on each reconcile until the ValkeyNode returns or its data volume is gone |
| `SupersededPodDeleted` | Normal | A pod that was not ready and left on a revision its StatefulSet had already superseded was deleted, so the corrected pod template could take effect |

### Status events

These events provide high-level status information about the cluster.

| Event Type | Type | Description |
|---|---|---|
| `WaitingForShards` | Normal | Waiting for shards to be created |
| `WaitingForReplicas` | Normal | Waiting for replicas in a shard |
| `ClusterReady` | Normal | Cluster is fully ready and healthy |
| `OperatorAuthenticationFailed` | Warning | One or more nodes reject the operator's `_operator` password; emitted when the lockout starts |
| `NodeQueryFailed` | Warning | A pod whose ValkeyNode is Ready failed a cluster command, or a held primary that no replica follows has a Ready ValkeyNode or none; emitted when such an entry appears in `NodesUnreachable` |
| `SlotsHeldForUnreachablePrimary` | Warning | A replica still follows a held primary that has a Ready ValkeyNode or none; emitted when such a primary appears in `NodesUnreachable` or the reason changes to this one |

### Live config events

These events are emitted during live configuration application on ValkeyNode resources.

| Event Type | Type | Description |
|---|---|---|
| `LiveConfigApplyFailed` | Warning | `CONFIG SET` failed on a node; the `LiveConfigApplied` condition is set to `False` and the cluster controller will not advance past this node until it recovers |
| `TrustBundleReloadFailed` | Warning | Reloading a node's trust bundle failed; the `TrustBundleApplied` condition is set to `False` and the reload is retried every 10 seconds |
| `TrustBundleRetireFailed` | Warning | Rewriting or deleting `valkey-<cluster>-tls-trust` failed after `clientAuth.ca` was emptied; it is tried again on the next reconcile, and the nodes still roll off it. |

### Users/ACL events

These events are emitted during ACL user management.

| Event Type | Type | Description |
|---|---|---|
| `InternalSecretsCreated` | Normal | Internal ACL secret created |
| `InternalSecretsUpdated` | Normal | Internal ACL secret synchronized |
| `InternalSecretsCreationFailed` | Warning | Failed to create or take ownership of internal ACL secret |
| `InternalSecretsUpdateFailed` | Warning | Failed to update internal ACL secret |
| `LiveACLApplyFailed` | Warning | `ACL LOAD` (or the follow-up verification) failed on a node; the `ACLApplied` condition is set to `False` |
| `UsersACLUnresolved` | Warning | One or more users' password Secrets are missing or lack a listed key; existing broken users keep their previous password hashes, new broken users are omitted, and all other ACL changes apply. Emitted when the failure appears or changes |
| `UsersACLResolved` | Normal | All previously unresolved user password Secrets resolved |
| `SystemPasswordRotationStarted` | Normal | The next system passwords were generated; the ones in use stay valid |
| `SystemPasswordRotationCutover` | Normal | Every node accepts both passwords; clients are moving to the new ones |
| `SystemPasswordRotationHolding` | Normal | A client still uses a previous system password, which stays accepted |
| `SystemPasswordRotationFinished` | Normal | Every client uses the new passwords and the old ones were removed |
| `SystemPasswordSecretMissing` | Warning | The system passwords Secret is missing, or lacks or mismatches a password a running server holds; nothing is written until the Secret is restored |
| `ExporterPasswordRegenerated` | Warning | The system passwords Secret lacked `_exporter` while an exporter ran, so a new password was generated; the running exporters report `redis_up 0` until their pods restart |
| `SystemPasswordRotationHeld` | Warning | A rotation step failed; the rotation stays where it was and is tried again on the next reconcile, while users and ACLs keep reconciling |

### Viewing events

Events can be viewed using standard `kubectl` commands.

```bash
# View all events in namespace
kubectl get events -n default

# Watch events in real-time
kubectl get events -n default --watch

# View events for a specific cluster
kubectl get events --field-selector involvedObject.name=valkeycluster-sample

# View events sorted by time
kubectl get events -n default --sort-by='.lastTimestamp'

# View events in describe output
kubectl describe valkeycluster valkeycluster-sample
```

---

## Monitoring status

### Quick status check

```bash
kubectl get valkeycluster
# or
kubectl get vkc
```

### Detailed status

```bash
# Describe including conditions
kubectl describe valkeycluster my-cluster

# Full YAML
kubectl get valkeycluster my-cluster -o yaml

# Query a specific condition
kubectl get valkeycluster my-cluster -o jsonpath='{.status.conditions[?(@.type=="Ready")]}'
```

---

## Example status outputs

### Healthy cluster

```yaml
status:
  state: Ready
  reason: ClusterHealthy
  message: Cluster is healthy
  shards: 3
  readyShards: 3
  conditions:
  - type: Ready
    status: "True"
    reason: ClusterHealthy
    message: Cluster is healthy
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: Progressing
    status: "False"
    reason: ReconcileComplete
    message: No changes needed
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: ClusterFormed
    status: "True"
    reason: TopologyComplete
    message: All nodes joined cluster
    lastTransitionTime: "2025-12-19T09:59:45Z"
    observedGeneration: 1
  - type: SlotsAssigned
    status: "True"
    reason: AllSlotsAssigned
    message: All slots assigned
    lastTransitionTime: "2025-12-19T09:59:45Z"
    observedGeneration: 1
```

### Initializing cluster

```yaml
status:
  state: Initializing
  reason: Reconciling
  message: Creating shards
  shards: 0
  readyShards: 0
  conditions:
  - type: Ready
    status: "False"
    reason: MissingShards
    message: Waiting for all shards to be created
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: Reconciling
    message: Creating shards
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: ClusterFormed
    status: "False"
    reason: MissingShards
    message: Waiting for shards
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
```

**Recent events** (from `kubectl describe`):
```text
Events:
  Type    Reason             Age   From                      Message
  ----    ------             ----  ----                      -------
  Normal  ServiceCreated     30s   valkeycluster-controller  Created headless Service
  Normal  ConfigMapCreated   30s   valkeycluster-controller  Created ConfigMap with configuration
  Normal  ValkeyNodeCreated  25s   valkeycluster-controller  Created ValkeyNode for shard 0 node 0
  Normal  WaitingForShards   20s   valkeycluster-controller  0 of 3 shards exist
```

### Degraded cluster

```yaml
status:
  state: Degraded
  reason: NodeAddFailed
  message: "Failed to add node: connection timeout"
  shards: 2
  readyShards: 2
  conditions:
  - type: Ready
    status: "False"
    reason: Reconciling
    message: Cluster is Reconciling
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: Progressing
    status: "True"
    reason: AddingNodes
    message: Adding nodes to cluster
    lastTransitionTime: "2025-12-19T10:00:00Z"
    observedGeneration: 1
  - type: Degraded
    status: "True"
    reason: NodeAddFailed
    message: "Failed to add node: connection timeout"
    lastTransitionTime: "2025-12-19T10:00:05Z"
    observedGeneration: 1
 - type: SlotsAssigned
   status: "False"
   reason: SlotsUnassigned
   message: Assigning slots to nodes
   lastTransitionTime: "2025-12-19T10:00:05Z"
   observedGeneration: 1
```
**Recent events** (from `kubectl describe`):
```text
Events:
  Type     Reason               Age   From                      Message
  ----     ------               ----  ----                      -------
  Normal   ServiceCreated       30s   valkeycluster-controller  Created headless Service
  Normal   ConfigMapCreated     30s   valkeycluster-controller  Created ConfigMap with configuration
  Normal   ValkeyNodeCreated    25s   valkeycluster-controller  Created ValkeyNode for shard 0 node 0
  Normal   ClusterMeetBatch     15m   valkeycluster-controller  Introduced 6 isolated node(s) to the cluster
  Warning  ClusterMeetFailed    14m   valkeycluster-controller  CLUSTER MEET 10.244.0.10 -> 10.244.0.11 failed: connection timeout
  Warning  ReplicaCreationFailed 14m  valkeycluster-controller  Failed to create replica: connection timeout
```

---

## Sample: `kubectl describe valkeycluster valkeycluster-sample`

Below is an example of `kubectl describe` output for a healthy 3-shard cluster with 1 replica per shard. (`k` is a common `kubectl` alias.)

```text
k describe valkeycluster valkeycluster-sample
Name:         valkeycluster-sample
Namespace:    default
Labels:       <none>
Annotations:  <none>
API Version:  valkey.io/v1beta1
Kind:         ValkeyCluster
Metadata:
  Creation Timestamp:  2025-12-19T06:07:10Z
  Generation:          1
  Resource Version:    108933
  UID:                 7b60e0f4-2842-4929-bc94-3fa3cfb1dfa5
Spec:
  Replicas Per Shard:  1
  Shards:              3
Status:
  Conditions:
    Last Transition Time:  2025-12-19T06:07:21Z
    Message:               Cluster is healthy
    Observed Generation:   1
    Reason:                ClusterHealthy
    Status:                True
    Type:                  Ready
    Last Transition Time:  2025-12-19T06:07:21Z
    Message:               No changes needed
    Observed Generation:   1
    Reason:                ReconcileComplete
    Status:                False
    Type:                  Progressing
    Last Transition Time:  2025-12-19T06:07:21Z
    Message:               All nodes joined cluster
	Observed Generation:   1
    Reason:                TopologyComplete
    Status:                True
    Type:                  ClusterFormed
    Last Transition Time:  2025-12-19T06:07:21Z
    Message:               All slots assigned
    Observed Generation:   1
    Reason:                AllSlotsAssigned
    Status:                True
    Type:                  SlotsAssigned
  Message:                 Cluster is healthy
  Ready Shards:            3
  Reason:                  ClusterHealthy
  Shards:                  3
  State:                   Ready
Events:
  Type    Reason             Age   From                      Message
  ----    ------             ----  ----                      -------
  Normal  ServiceCreated     15m   valkeycluster-controller  Created headless Service
  Normal  ConfigMapCreated   15m   valkeycluster-controller  Created ConfigMap with configuration
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 0 node 0
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 0 node 1
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 1 node 0
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 1 node 1
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 2 node 0
  Normal  ValkeyNodeCreated  15m   valkeycluster-controller  Created ValkeyNode for shard 2 node 1
  Normal  ClusterMeetBatch   14m   valkeycluster-controller  Introduced 6 isolated node(s) to the cluster
  Normal  PrimaryCreated     14m   valkeycluster-controller  Created primary 10.244.0.10 with slots 0-5460
  Normal  PrimaryCreated     14m   valkeycluster-controller  Created primary 10.244.0.11 with slots 5461-10922
  Normal  PrimaryCreated     14m   valkeycluster-controller  Created primary 10.244.0.12 with slots 10923-16383
  Normal  PrimariesCreated   14m   valkeycluster-controller  Assigned slots to 3 new primary node(s)
  Normal  ReplicaCreated     14m   valkeycluster-controller  Created replica for primary abc123 (shard 0)
  Normal  ReplicaCreated     14m   valkeycluster-controller  Created replica for primary def456 (shard 1)
  Normal  ReplicaCreated     14m   valkeycluster-controller  Created replica for primary ghi789 (shard 2)
  Normal  ReplicasAttached   14m   valkeycluster-controller  Attached 3 replica node(s)
  Normal  ClusterReady       14m   valkeycluster-controller  Cluster ready: shards 3, replicasPerShard 1
```

### How to read it

- **Summary**
  - `State: Ready` + `Reason: ClusterHealthy` + `Message: Cluster is healthy` → cluster is serving normally.
  - `Shards: 3` and `Ready Shards: 3` → all shards are formed and healthy.

- **Conditions**
  - `Progressing=False (ReconcileComplete)` → controller is not actively changing anything.
  - `Ready=True (ClusterHealthy)` → cluster is fully functional.
  - `ClusterFormed=True (TopologyComplete)` → nodes have joined and match the requested topology (`spec.shards=3`, `spec.replicasPerShard=1`).
  - `SlotsAssigned=True (AllSlotsAssigned)` → all 16384 hash slots are assigned.

- **Observed Generation**
  - `Observed Generation: 1` on all conditions means status reflects **Generation 1** of the spec (i.e., the latest desired configuration at the time).

- **Events**
  - Events show the historical timeline of what the operator did to reach the current state.
  - All events are `Normal` type, indicating successful operations.
  - Events are retained for ~1 hour by default (configurable in Kubernetes).
  - Events are rate-limited by Kubernetes to prevent flooding (e.g., identical events are aggregated).

---

## Sample: `kubectl get valkeycluster -A -o wide -w` (watch)

The watch output below shows how `state` and `reason` evolve during creation:

```text
k get valkeycluster -A -o wide -w
NAMESPACE   NAME                   STATE          REASON           READYSHARDS   AGE
default     valkeycluster-sample   Initializing   Reconciling      0             0s
default     valkeycluster-sample   Reconciling    Reconciling      0             0s
default     valkeycluster-sample   Reconciling    AddingNodes      0             2s
default     valkeycluster-sample   Reconciling    AddingNodes      0             2s
default     valkeycluster-sample   Reconciling    AddingNodes      0             4s
default     valkeycluster-sample   Reconciling    AddingNodes      0             6s
default     valkeycluster-sample   Reconciling    AddingNodes      1             11s
default     valkeycluster-sample   Reconciling    AddingNodes      2             11s
default     valkeycluster-sample   Ready          ClusterHealthy   3             11s
```

After a spec update (e.g. image upgrade), the rolling update path produces:

```text
k get valkeycluster -A -o wide -w
NAMESPACE   NAME                   STATE          REASON           READYSHARDS   AGE
default     valkeycluster-sample   Reconciling    UpdatingNodes    3             5m
default     valkeycluster-sample   Reconciling    UpdatingNodes    3             5m
default     valkeycluster-sample   Ready          ClusterHealthy   3             6m
```

### What this indicates

- **Initializing → Reconciling**
  - `Initializing` is the **initial state** for a new cluster before reconciliation begins.
  - Transition to `Reconciling` means reconciliation has begun.

- **Reconciling (AddingNodes)**
  - `Reason=AddingNodes` indicates the controller is actively joining pods to the Valkey cluster.
  - `READYSHARDS` increases (0 → 1 → 2 → 3) as shards become fully healthy.

- **Reconciling (UpdatingNodes)**
  - `Reason=UpdatingNodes` indicates a rolling update of ValkeyNode CRs is in progress (one node at a time, replicas before primaries).

- **Ready (ClusterHealthy)**
  - Once `READYSHARDS` reaches the desired shard count and the cluster is healthy, the summary switches to `Ready / ClusterHealthy`.
