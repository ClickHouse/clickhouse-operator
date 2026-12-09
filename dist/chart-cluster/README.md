# ClickHouse cluster Helm chart

This chart creates a [ClickHouse](https://clickhouse.com) cluster and a ClickHouse Keeper cluster managed by the [ClickHouse Operator](https://github.com/ClickHouse/clickhouse-operator), the official Kubernetes operator for ClickHouse.

The chart only renders the `ClickHouseCluster` and `KeeperCluster` custom resources.
The operator does the provisioning, so install the [`clickhouse-operator-helm`](https://artifacthub.io/packages/helm/clickhouse-operator/clickhouse-operator-helm) chart first.

## Prerequisites

- Kubernetes 1.28 or later
- Helm 3.8 or later, for OCI registry support
- The ClickHouse Operator installed in the cluster, preferably the same version as this chart

## Install

```sh
helm install ch oci://ghcr.io/clickhouse/clickhouse-cluster-helm \
  --namespace clickhouse --create-namespace
```

Add `--version <version>` to install a specific release of the chart, and use the same version for the operator chart.

By default the chart creates a Keeper cluster with three replicas and a ClickHouse cluster with one shard and three replicas, and points ClickHouse at that Keeper cluster.

Check the result:

```sh
kubectl --namespace clickhouse get clickhouseclusters,keeperclusters
```

## Configuration

`clickhouse.spec` and `keeper.spec` are passed into the `ClickHouseCluster` and `KeeperCluster` resources as they are, so every field of the [API reference](https://clickhouse.com/docs/clickhouse-operator/reference/api-reference) can be set there.
The most commonly used values are listed below.
See [`values.yaml`](https://github.com/ClickHouse/clickhouse-operator/blob/main/dist/chart-cluster/values.yaml) for the full list.

| Value | Default | Description |
|---|---|---|
| `imageTag` | `""` | Image tag of ClickHouse and ClickHouse Keeper. Defaults to the chart `appVersion`. |
| `global.imageRegistry` | `""` | Registry prefix prepended to every image rendered by the chart. |
| `clickhouse.enabled` | `true` | Create the `ClickHouseCluster` resource. |
| `clickhouse.image.repository` | `docker.io/clickhouse/clickhouse-server` | ClickHouse server image. |
| `clickhouse.meta.name` | `""` | Name of the `ClickHouseCluster`. Defaults to the release name. |
| `clickhouse.spec.shards` | `1` | Number of shards. |
| `clickhouse.spec.replicas` | `3` | Number of replicas in every shard. |
| `clickhouse.spec.dataVolumeClaimSpec` | unset | Persistent storage of the ClickHouse data. |
| `clickhouse.spec.settings` | `{}` | Configuration of the ClickHouse server. |
| `clickhouse.spec.externalKeeper` | unset | A Keeper ensemble that the operator doesn't manage. |
| `keeper.enabled` | `true` | Create the `KeeperCluster` resource. |
| `keeper.image.repository` | `docker.io/clickhouse/clickhouse-keeper` | ClickHouse Keeper image. |
| `keeper.meta.name` | `""` | Name of the `KeeperCluster`. Defaults to the release name. |
| `keeper.spec.replicas` | `3` | Number of Keeper replicas. |
| `keeper.spec.dataVolumeClaimSpec` | unset | Persistent storage of the Keeper data. |

For example, to pin the version and request storage:

```yaml
imageTag: "26.8"
clickhouse:
  spec:
    replicas: 2
    dataVolumeClaimSpec:
      resources:
        requests:
          storage: 100Gi
keeper:
  spec:
    dataVolumeClaimSpec:
      resources:
        requests:
          storage: 10Gi
```

```sh
helm install ch oci://ghcr.io/clickhouse/clickhouse-cluster-helm \
  --namespace clickhouse --create-namespace \
  --values values.yaml
```

## Uninstall

```sh
helm uninstall ch --namespace clickhouse
```

## Documentation and support

- [Overview](https://clickhouse.com/docs/clickhouse-operator/overview)
- [Introduction to the custom resources](https://clickhouse.com/docs/clickhouse-operator/guides/introduction)
- [Configuration guide](https://clickhouse.com/docs/clickhouse-operator/guides/configuration)
- [API reference](https://clickhouse.com/docs/clickhouse-operator/reference/api-reference)
- [Issues](https://github.com/ClickHouse/clickhouse-operator/issues)
