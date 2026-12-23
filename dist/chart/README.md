# ClickHouse Operator Helm chart

The [ClickHouse Operator](https://github.com/ClickHouse/clickhouse-operator) is the official Kubernetes operator for [ClickHouse](https://clickhouse.com).
It automates the deployment, configuration, and management of ClickHouse clusters and ClickHouse Keeper clusters through the `ClickHouseCluster` and `KeeperCluster` custom resources.

This chart installs the operator itself: the controller manager, the custom resource definitions, RBAC, and the admission webhooks.
To create a cluster, use the [`clickhouse-cluster-helm`](https://artifacthub.io/packages/helm/clickhouse-cluster-helm/clickhouse-cluster-helm) chart or apply the custom resources directly.

## Prerequisites

- Kubernetes 1.28 or later
- Helm 3.8 or later, for OCI registry support
- [cert-manager](https://cert-manager.io), which issues the certificates for the admission webhooks and the metrics endpoint in the default configuration

## Install

Install cert-manager if the cluster doesn't have it yet:

```sh
helm install cert-manager oci://quay.io/jetstack/charts/cert-manager \
  --namespace cert-manager --create-namespace \
  --set crds.enabled=true
```

Install the operator:

```sh
helm install clickhouse-operator oci://ghcr.io/clickhouse/clickhouse-operator-helm \
  --namespace clickhouse-operator-system --create-namespace
```

Add `--version <version>` to install a specific release of the chart.

## Create a cluster

With the cluster chart:

```sh
helm install ch oci://ghcr.io/clickhouse/clickhouse-cluster-helm \
  --namespace clickhouse --create-namespace
```

Or with custom resources:

```yaml
apiVersion: clickhouse.com/v1alpha1
kind: KeeperCluster
metadata:
  name: sample
spec:
  replicas: 3
  dataVolumeClaimSpec:
    resources:
      requests:
        storage: 1Gi
---
apiVersion: clickhouse.com/v1alpha1
kind: ClickHouseCluster
metadata:
  name: sample
spec:
  replicas: 2
  dataVolumeClaimSpec:
    resources:
      requests:
        storage: 1Gi
  keeperClusterRef:
    name: sample
```

Check the result:

```sh
kubectl get clickhouseclusters,keeperclusters
```

More examples are in the [`examples`](https://github.com/ClickHouse/clickhouse-operator/tree/main/examples) directory.

## Configuration

The most commonly used values are listed below.
See [`values.yaml`](https://github.com/ClickHouse/clickhouse-operator/blob/main/dist/chart/values.yaml) for the full list.

| Value | Default | Description |
|---|---|---|
| `controller.watchNamespaces` | `[]` | Namespaces to watch. Empty watches all namespaces. |
| `controller.pdbManagement.enabled` | `true` | Create and manage PodDisruptionBudgets for the clusters. |
| `controller.networkPolicyManagement.enabled` | `true` | Create and manage NetworkPolicies for the clusters. |
| `manager.replicas` | `1` | Number of controller manager replicas. |
| `manager.image.repository` | `ghcr.io/clickhouse/clickhouse-operator` | Controller manager image. |
| `manager.image.tag` | `""` | Image tag. Defaults to the chart `appVersion`. |
| `manager.resources` | see `values.yaml` | Resource requests and limits of the controller manager. |
| `manager.livenessProbe` | see `values.yaml` | Manager liveness probe. Set to `null` to disable it. |
| `manager.readinessProbe` | see `values.yaml` | Manager readiness probe. Set to `null` to disable it. |
| `global.imageRegistry` | `""` | Registry prefix prepended to every image rendered by the chart. |
| `rbac.namespaced` | `false` | Use a Role and RoleBinding in the release namespace, not cluster-wide RBAC. |
| `crd.enabled` | `true` | Install the custom resource definitions with the chart. |
| `crd.keep` | `true` | Keep the custom resource definitions when the chart is uninstalled. |
| `webhook.enabled` | `true` | Enable the admission webhooks. |
| `certManager.enabled` | `true` | Use cert-manager for the webhook and metrics certificates. |
| `metrics.enabled` | `true` | Expose the controller `/metrics` endpoint. |
| `metrics.secure` | `true` | Serve metrics over HTTPS with authentication and authorization. |
| `prometheus.enabled` | `false` | Create a Prometheus `ServiceMonitor`. Requires the Prometheus Operator. |
| `networkPolicy.enabled` | `false` | Restrict ingress to the metrics and webhook ports with NetworkPolicies. |

To allow more time for health checks while keeping the default paths, ports and intervals:

```yaml
manager:
  livenessProbe:
    timeoutSeconds: 5
    failureThreshold: 5
  readinessProbe:
    timeoutSeconds: 3
```

To watch only the release namespace with namespace-scoped RBAC:

```yaml
controller:
  watchNamespaces:
    - "{{ .Release.Namespace }}"
rbac:
  namespaced: true
```

## Uninstall

```sh
helm uninstall clickhouse-operator --namespace clickhouse-operator-system
```

While `crd.keep` is `true`, the custom resource definitions and the existing `ClickHouseCluster` and `KeeperCluster` resources stay in the cluster after the uninstall.

## Documentation and support

- [Overview](https://clickhouse.com/docs/clickhouse-operator/overview)
- [Install with Helm](https://clickhouse.com/docs/clickhouse-operator/install/helm)
- [Introduction to the custom resources](https://clickhouse.com/docs/clickhouse-operator/guides/introduction)
- [Configuration guide](https://clickhouse.com/docs/clickhouse-operator/guides/configuration)
- [API reference](https://clickhouse.com/docs/clickhouse-operator/reference/api-reference)
- [Issues](https://github.com/ClickHouse/clickhouse-operator/issues)
