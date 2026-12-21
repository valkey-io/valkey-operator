# Valkey Operator

A Kubernetes operator for deploying [Valkey](https://valkey.io/) Clusters and managing their lifecycle: scaling, rolling upgrades, failover, TLS, and access control.

This image is the operator's controller manager. Install it with the Helm chart rather than running the image directly.

> **Early development:** the operator is not ready for production use. `valkey.io/v1beta1` is the storage version for ValkeyCluster; `v1alpha1` stays served and is removed in 2.0.

## Quick start

```sh
helm repo add valkey https://valkey.io/valkey-helm
helm repo update
helm install valkey-operator valkey/valkey-operator -n valkey-operator-system --create-namespace \
  --set image.registry=docker.io --set image.repository=valkey/valkey-operator
```

The two `--set` flags pull the operator from Docker Hub; without them the chart uses `ghcr.io/valkey-io/valkey-operator`.
Then follow the [Quickstart](https://github.com/valkey-io/valkey-operator/blob/main/docs/quickstart.md) to deploy your first Valkey Cluster.

## Tags

| Tag | Points to |
| --- | --- |
| `X.Y.Z`, `vX.Y.Z` | A release |
| `X.Y`, `vX.Y` | The latest patch release of that minor version |
| `latest` | The highest stable release |
| `main` | The latest build of the `main` branch (unreleased) |
| `release-X.Y` | The latest build of the `release-X.Y` branch (unreleased) |
| `<short-sha>` | A build of a specific commit |

A pre-release such as `v1.0.0-rc1` is tagged `1.0.0-rc1`, `v1.0.0-rc1` and its short SHA only; it does not move `X.Y`, `vX.Y` or `latest`.

Images are multi-arch (`linux/amd64`, `linux/arm64`). They are copied from `ghcr.io/valkey-io/valkey-operator` by digest, so both registries serve the same images.

## Links

- Source: <https://github.com/valkey-io/valkey-operator>
- Documentation: <https://github.com/valkey-io/valkey-operator/tree/main/docs>
- Issues: <https://github.com/valkey-io/valkey-operator/issues>
- Community: [`#valkey-k8s-operator` on Slack](https://valkey.io/slack)
- License: [Apache 2.0](https://github.com/valkey-io/valkey-operator/blob/main/LICENSE)
