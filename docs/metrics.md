# Operator metrics

The operator serves Prometheus metrics about its own work: the state and shard counts of each ValkeyCluster, the failovers and slot migrations it runs, and controller-runtime's metrics on reconciles and work queues. Metrics about the Valkey servers come from the `metrics-exporter` sidecar in each pod; see [Metrics](valkeycluster.md#metrics) in the ValkeyCluster reference.

## The metrics endpoint

The operator's manager binary takes these flags:

| Flag | Default | Effect |
|---|---|---|
| `--metrics-bind-address` | `0`, off | The address to serve on, such as `:8443`. Both installs set it. |
| `--metrics-secure` | `true` | Serve HTTPS, and answer only requests whose bearer token may `get` the non-resource URL `/metrics`. `false` serves plain HTTP with no authentication. |
| `--metrics-cert-path` | unset | Directory with the serving certificate and key, named by `--metrics-cert-name` (default `tls.crt`) and `--metrics-cert-key` (default `tls.key`). The operator reloads them when they change. When unset, it generates a self-signed certificate each time it starts. |

With `--metrics-secure`, the operator checks a request's token with a `TokenReview`, then asks the API server with a `SubjectAccessReview` whether that identity may `get` `/metrics`. A request without a bearer token gets `401 Unauthorized`. A token the API server rejects gets `500 Internal Server Error` with the body `Authentication failed`, and the operator logs the reason. An identity without that permission gets `403 Forbidden`. The operator caches an accepted token for 1 minute, and each authorization answer, an approval for 5 minutes and a refusal for 30 seconds. So a revoked token can keep working for up to a minute, a new binding can take 30 seconds to work, and a removed one up to 5 minutes to stop working.

Both installs enable leader election, so only the replica holding the lease runs the controllers. With more than one replica, the cluster and controller series come from that pod, where `leader_election_master_status{name="73d40801.valkey.io"}` is `1`.

### Install with `make deploy`

`make deploy`, and the `dist/install.yaml` that `make build-installer` writes, serve the endpoint over HTTPS with authentication on port `8443`, behind the Service `valkey-operator-controller-manager-metrics-service` in `valkey-operator-system`. They also install two ClusterRoles: `valkey-operator-metrics-auth-role`, bound to the operator's ServiceAccount so it can create the reviews, and `valkey-operator-metrics-reader`, which grants `get` on `/metrics`. Bind the reader role to whatever scrapes the endpoint.

To check the endpoint by hand with a ServiceAccount of its own:

```sh
kubectl -n valkey-operator-system create serviceaccount metrics-check
kubectl create clusterrolebinding valkey-operator-metrics-check \
  --clusterrole=valkey-operator-metrics-reader \
  --serviceaccount=valkey-operator-system:metrics-check
kubectl -n valkey-operator-system port-forward svc/valkey-operator-controller-manager-metrics-service 8443:8443 &
sleep 2
TOKEN=$(kubectl -n valkey-operator-system create token metrics-check)
curl -sSk --fail -H "Authorization: Bearer $TOKEN" https://localhost:8443/metrics | grep '^valkey_operator_'
```

`-k` accepts the self-signed certificate, and `--fail` reports a 401, 403 or 500 instead of printing nothing. Afterwards stop the port-forward (`kill %1`) and delete the ClusterRoleBinding and the ServiceAccount.

To serve your own certificate, create a Secret named `metrics-server-cert` in `valkey-operator-system` with `tls.crt`, `tls.key` and `ca.crt`, for example with cert-manager, and uncomment the `cert_metrics_manager_patch.yaml` patch under `[METRICS-WITH-CERTS]` in `config/default/kustomization.yaml`. It mounts the Secret and sets `--metrics-cert-path`. The certificate must carry the DNS name `valkey-operator-controller-manager-metrics-service.valkey-operator-system.svc`, the name that the ServiceMonitor and scrape job below verify it against.

### Install with Helm

With the release name from the [quickstart](quickstart.md), `valkey-operator`, the chart serves the endpoint on port `8443` (`metrics.port`) behind the Service `valkey-operator-metrics`. By default it passes `--metrics-secure=false`, so the endpoint is plain HTTP and anything that can reach the pod can read it:

```sh
kubectl -n valkey-operator-system port-forward svc/valkey-operator-metrics 8443:8443 &
sleep 2
curl -sS --fail http://localhost:8443/metrics | grep '^valkey_operator_'
kill %1
```

Set `metrics.secure: true` to serve it the way `make deploy` does. The chart then renders the `valkey-operator-metrics-auth` and `valkey-operator-metrics-reader` ClusterRoles, names the Service port `https` instead of `http`, and can bind your scraper's ServiceAccount to the reader role through `metrics.reader.binding`. See [Metrics and RBAC](https://github.com/valkey-io/valkey-helm/blob/main/valkey-operator/README.md#metrics-and-rbac) in the chart's README.

If a NetworkPolicy restricts ingress to the operator pod, let your Prometheus reach port `8443`. `config/network-policy`, which `make deploy` leaves out by default, admits pods from namespaces labeled `metrics: enabled`, and the chart's `networkPolicy.extraIngress` has an example.

## Scraping with Prometheus

### With the Prometheus Operator

Each install can add a ServiceMonitor for the endpoint:

- `make deploy`: uncomment `../prometheus` under `[PROMETHEUS]` in `config/default/kustomization.yaml`. It adds the ServiceMonitor `valkey-operator-controller-manager-metrics-monitor` from `config/prometheus/monitor.yaml`, which scrapes the `https` port with the token of the Prometheus pod's ServiceAccount and skips verifying the self-signed certificate. Bind that ServiceAccount to `valkey-operator-metrics-reader`. If you serve your own certificate, keep `../prometheus` and also uncomment `monitor_tls_patch.yaml` under `[PROMETHEUS-WITH-CERTS]` in `config/prometheus/kustomization.yaml`, which patches that ServiceMonitor to verify your certificate. Set the patch's `serverName` placeholder, `SERVICE_NAME.SERVICE_NAMESPACE.svc`, to `valkey-operator-controller-manager-metrics-service.valkey-operator-system.svc` by hand: this repo has no `config/certmanager` to fill it. Also delete its `cert` and `keySecret` entries: they give Prometheus the operator's serving certificate and private key as a client certificate, which the endpoint never asks for.
- Helm: set `metrics.serviceMonitor.enabled: true`. The chart's ServiceMonitor scrapes the port named `http` and sends no token, so it works only with `metrics.secure: false`. With `metrics.secure: true`, put a copy of `config/prometheus/monitor.yaml` in the release namespace instead, with its `selector` matching the chart's Service labels, `app.kubernetes.io/name: valkey-operator` and `app.kubernetes.io/instance: <release>`, and bind the Prometheus ServiceAccount through `metrics.reader.binding`.

Prometheus picks up only the ServiceMonitors that its `serviceMonitorSelector` and `serviceMonitorNamespaceSelector` select. Add labels through `metrics.serviceMonitor.labels` in the chart, or to `monitor.yaml`, to match them.

### Without the Prometheus Operator

A scrape job like this one reads the endpoint that `make deploy` installs, with the token of the Prometheus pod's ServiceAccount. Bind that ServiceAccount to `valkey-operator-metrics-reader`, and let it `list` and `watch` Services, Pods and EndpointSlices in `valkey-operator-system`, which the `endpointslice` discovery reads before it finds any target:

```yaml
scrape_configs:
  - job_name: valkey-operator
    scheme: https
    authorization:
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls_config:
      insecure_skip_verify: true # the operator's self-signed certificate
    kubernetes_sd_configs:
      - role: endpointslice
        namespaces:
          names: [valkey-operator-system]
    relabel_configs:
      - action: keep
        source_labels: [__meta_kubernetes_service_name, __meta_kubernetes_endpointslice_port_name]
        regex: valkey-operator-controller-manager-metrics-service;https
```

`insecure_skip_verify` is there for the self-signed certificate, which changes each time the operator starts, and it means Prometheus sends its token without checking who answers. With your own certificate, replace it with `ca_file`, the path of that certificate's `ca.crt` in the Prometheus pod, and `server_name: valkey-operator-controller-manager-metrics-service.valkey-operator-system.svc`, since the targets are pod addresses.

For the chart, match the Service `valkey-operator-metrics` instead, whose port is `https` with `metrics.secure: true`. With the chart's default plain HTTP endpoint, match the port `http`, set `scheme: http`, and drop `authorization` and `tls_config`.

## `valkey_operator_*` metrics

Every series except `valkey_operator_build_info` carries `valkey_cluster` and `target_namespace`, the ValkeyCluster's name and namespace. A `namespace` label added by your scrape is the operator's own. The operator creates a cluster's series, at 0, when it first reconciles the cluster, and removes them once the cluster is deleted.

| Metric | Type | Other labels | Meaning |
|---|---|---|---|
| `valkey_operator_build_info` | gauge | `version`, `revision`, `branch`, `goversion`, `goos`, `goarch`, `tags` | Always 1. The labels describe the running build. |
| `valkey_operator_cluster_state_info` | gauge | `state` | 1 for the cluster's `status.state`, 0 for the other four states. See [Status fields](status-conditions.md#status-fields). |
| `valkey_operator_cluster_shards` | gauge | | `status.shards`, the shards found in the cluster's topology. |
| `valkey_operator_cluster_shards_ready` | gauge | | `status.readyShards`, the shards that serve slots and have every replica present, healthy and in sync. |
| `valkey_operator_cluster_condition` | gauge | `type`, `status` | The cluster's [status conditions](status-conditions.md), in the encoding of kube-state-metrics' `kube_pod_status_condition`. Each condition in `status.conditions` has three series, `status="true"`, `"false"` and `"unknown"`: the one for its current status reads 1 and the other two 0. A condition not in `status.conditions` has no series, for example on a new cluster or after the operator removes the condition. |
| `valkey_operator_failovers_total` | counter | `type` | Graceful failovers the operator saw complete: `proactive`, before it rolls a primary or deletes an excess ValkeyNode that is still its shard's primary, and `failback`, which returns a primary to its `node-index=0` member (see [Failback](valkeycluster.md#failback)) and stays 0 unless `failover.failback.mode` is `Enabled`. A handoff counts only when it completes within the operator's 10-second wait. Failovers Valkey makes on its own and `CLUSTER FAILOVER TAKEOVER` are not counted. |
| `valkey_operator_slot_migration_batches_total` | counter | | Slot migration batches the operator started with `CLUSTER MIGRATESLOTS`, to rebalance slots or to drain a shard on scale-in. A batch counts when the source node accepts it, whether or not it completes. |
| `valkey_operator_role_triggers_total` | counter | | Reconcile triggers the [RolePoller](architecture.md#rolepoller) sent because a node's observed role differed from its `status.role`, one per drifted node per pass. Triggers for a node that is already queued collapse into one reconcile. |
| `valkey_operator_role_triggers_dropped_total` | counter | | Triggers the RolePoller dropped because its buffer of 1024 was full. Any drop means the ValkeyNode controller is not reading its trigger channel; `workqueue_depth{controller="valkeynode"}` shows whether it keeps up, and its 30-second requeue still catches the change. |

## Reconcile and work queue metrics

controller-runtime reports these for each controller, with the `controller` label set to `valkeycluster` or `valkeynode`. The work queue metrics carry the same value in `name` too.

| Metric | Type | Meaning |
|---|---|---|
| `controller_runtime_reconcile_total` | counter | Reconciles by `result`: `success`, `error`, `requeue` or `requeue_after`. |
| `controller_runtime_reconcile_errors_total` | counter | Reconciles that returned an error. Each one is retried with exponential backoff. |
| `controller_runtime_reconcile_panics_total` | counter | Reconciles that panicked. The panic is recovered, and the reconcile also counts as an error. |
| `controller_runtime_reconcile_time_seconds` | histogram | How long each reconcile took, in buckets from 5 ms to 60 s. |
| `controller_runtime_active_workers` | gauge | Reconciles running now. |
| `controller_runtime_max_concurrent_reconciles` | gauge | Reconciles the controller may run at once: 1 for both. |
| `workqueue_depth` | gauge | Requests ready for a worker and waiting for one, by `priority`. A requeue still waiting out its delay is not counted. |
| `workqueue_adds_total` | counter | Requests queued for a worker. |
| `workqueue_queue_duration_seconds` | histogram | How long a ready request waited for a worker. Its buckets are a factor of 10 apart, so its quantiles are rough. |
| `workqueue_work_duration_seconds` | histogram | How long processing a request took, in the same coarse buckets. |
| `workqueue_unfinished_work_seconds` | gauge | Seconds of work in progress that has not finished. It keeps growing while a reconcile is stuck. |
| `workqueue_longest_running_processor_seconds` | gauge | How long the longest reconcile in progress has been running. |
| `workqueue_retries_total` | counter | Requests added back after a delay: after an error, and after every `requeue_after` result. |

`controller_runtime_terminal_reconcile_errors_total` and `controller_runtime_reconcile_timeouts_total` are served too, and stay at 0: the operator returns no terminal errors and sets no reconcile timeout.

### What a healthy operator looks like

Both controllers ask to be requeued after nearly every reconcile: about every 30 seconds once a ValkeyCluster or ValkeyNode is settled, as a backstop for missed events, and sooner while they wait on pods, a failover or a slot migration. So on a healthy operator:

- Almost every reconcile ends in `requeue_after`, and `workqueue_retries_total` rises at the same rate. Neither is a sign of trouble. `success` counts only reconciles that asked for no requeue, which here mostly means deleted objects, and `requeue` stays at 0.
- Retries after a failure are the `error` results. Each is retried with backoff, so alert on a sustained error rate rather than on a single error.
- Waiting is not an error. A cluster stuck waiting, for example on a pod that cannot be scheduled, can show no reconcile errors at all. `valkey_operator_cluster_state_info` and the cluster's [status conditions](status-conditions.md) show it.
- Each controller runs one reconcile at a time, so a slow reconcile delays every other cluster or node. The ValkeyCluster controller scrapes every node of the cluster in each reconcile, and waits up to 10 seconds for a graceful failover to finish, so its reconciles take longer for large clusters and during rolls. A growing `workqueue_depth` or `workqueue_queue_duration_seconds` means a controller is falling behind.

## Example queries

The `controller` matchers keep other controllers' series out.

Reconcile latency at the 99th percentile:

```promql
histogram_quantile(0.99, sum by (controller, le) (rate(controller_runtime_reconcile_time_seconds_bucket{controller=~"valkeycluster|valkeynode"}[5m])))
```

The share of reconciles that failed:

```promql
sum by (controller) (rate(controller_runtime_reconcile_errors_total{controller=~"valkeycluster|valkeynode"}[5m]))
/
sum by (controller) (rate(controller_runtime_reconcile_total{controller=~"valkeycluster|valkeynode"}[5m]))
```

Requeues after a delay, per second. On a healthy operator this equals the rate of `requeue_after` results; anything above it follows errors:

```promql
sum by (controller) (rate(workqueue_retries_total{controller=~"valkeycluster|valkeynode"}[5m]))
```

Requests waiting for a worker, and how long they wait at the 99th percentile:

```promql
sum by (controller) (workqueue_depth{controller=~"valkeycluster|valkeynode"})
```

```promql
histogram_quantile(0.99, sum by (controller, le) (rate(workqueue_queue_duration_seconds_bucket{controller=~"valkeycluster|valkeynode"}[5m])))
```

ValkeyClusters that are not `Ready`, with their state:

```promql
valkey_operator_cluster_state_info{state!="Ready"} == 1
```

Failovers the operator made in the last hour, by cluster and type:

```promql
sum by (target_namespace, valkey_cluster, type) (increase(valkey_operator_failovers_total[1h]))
```

Dropped role-change triggers:

```promql
increase(valkey_operator_role_triggers_dropped_total[15m]) > 0
```

## Alerting on a status condition

Match a condition's `status="false"` series, or `status="true"` for a condition such as `Degraded` whose `True` is the bad state. A condition with no series raises no alert. The operator reports the current state and applies no threshold, so set how long counts as stuck in the alert's `for:` clause. For example, for [`SchedulingSatisfied`](status-conditions.md#schedulingsatisfied):

```yaml
- alert: ValkeyClusterPodsUnschedulable
  expr: valkey_operator_cluster_condition{type="SchedulingSatisfied", status="false"} == 1
  for: 10m
  labels:
    severity: warning
  annotations:
    summary: "ValkeyCluster {{ $labels.valkey_cluster }} has pods that cannot be scheduled"
```

## Other metrics

The endpoint also serves the standard controller-runtime and client-go metrics, such as `rest_client_requests_total`, the operator's requests to the API server by `code`, `method` and `host` (a `code` of `429` means the API server is throttling it), and the Go runtime and process metrics. See the [kubebuilder metrics reference](https://book.kubebuilder.io/reference/metrics-reference) for the full list.
