# Valkey Operator

A Kubernetes operator for deploying [Valkey](https://valkey.io/) Clusters and managing their lifecycle: scaling, rolling upgrades, failover, TLS, and access control.

This image is the operator's controller manager. Install it with the Helm chart rather than running the image directly.

> **Early development:** the operator is not ready for production use, and the `v1alpha1` API may change in future releases.

## Quick start

```sh
helm repo add valkey https://valkey.io/valkey-helm
helm repo update
helm install valkey-operator valkey/valkey-operator -n valkey-operator-system --create-namespace
```

Then follow the [Quickstart](https://github.com/valkey-io/valkey-operator/blob/main/docs/quickstart.md) to deploy your first Valkey Cluster.

## Tags

| Tag | Points to |
| --- | --- |
| `X.Y.Z`, `vX.Y.Z` | A release |
| `X.Y`, `vX.Y` | The latest patch release of that minor version |
| `main` | The latest build of the `main` branch (unreleased) |
| `<short-sha>` | A build of a specific commit |

Images are multi-arch (`linux/amd64`, `linux/arm64`). The same images, with identical digests, are published to `ghcr.io/valkey-io/valkey-operator`.

## Links

- Source: <https://github.com/valkey-io/valkey-operator>
- Documentation: <https://github.com/valkey-io/valkey-operator/tree/main/docs>
- Issues: <https://github.com/valkey-io/valkey-operator/issues>
- Community: [`#valkey-k8s-operator` on Slack](https://valkey.io/slack)
- License: [Apache 2.0](https://github.com/valkey-io/valkey-operator/blob/main/LICENSE)
