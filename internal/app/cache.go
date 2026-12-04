package app

import (
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

func mustRequirement(key string, op selection.Operator, values ...string) labels.Requirement {
	req, err := labels.NewRequirement(key, op, values)
	if err != nil {
		panic(fmt.Sprintf("make %q requirement: %s", key, err))
	}

	return *req
}

// clusterSelector matches objects labeled with the cluster they belong to. Every Service, ConfigMap,
// Secret, PodDisruptionBudget and NetworkPolicy the operator creates carries this label.
func clusterSelector() labels.Selector {
	return labels.NewSelector().Add(mustRequirement(controllerutil.LabelClusterKey, selection.Exists))
}

// roleSelector matches objects with one of the given operator roles.
func roleSelector(roles ...string) labels.Selector {
	return labels.NewSelector().Add(mustRequirement(controllerutil.LabelRoleKey, selection.In, roles...))
}

// cacheByObject restricts the informers for namespaced built-in kinds to objects the operator manages,
// using labels the operator already sets on them. Without it, the operator caches every Pod, Service,
// ConfigMap, Secret, etc. in the cluster, which can exhaust its memory limit on large clusters.
func cacheByObject() map[client.Object]cache.ByObject {
	byCluster := cache.ByObject{Label: clusterSelector()}
	replicas := roleSelector(controllerutil.LabelClickHouseValue, controllerutil.LabelKeeperValue)

	return map[client.Object]cache.ByObject{
		&corev1.Service{}:               byCluster,
		&corev1.ConfigMap{}:             byCluster,
		&corev1.Secret{}:                byCluster,
		&policyv1.PodDisruptionBudget{}: byCluster,
		&networkingv1.NetworkPolicy{}:   byCluster,
		&appsv1.StatefulSet{}:           {Label: replicas},
		&corev1.PersistentVolumeClaim{}: {Label: replicas},
		&batchv1.Job{}:                  {Label: roleSelector(controllerutil.LabelVersionProbe)},
		&corev1.Pod{}: {Label: roleSelector(
			controllerutil.LabelClickHouseValue,
			controllerutil.LabelKeeperValue,
			controllerutil.LabelVersionProbe,
		)},
	}
}

// uncachedObjects are read directly from the API server. Secrets may be supplied by the user
// (spec.externalSecret, or a pre-created cluster secret) and therefore lack the cluster label.
func uncachedObjects() []client.Object {
	return []client.Object{&corev1.Secret{}}
}

// legacyKeeperKinds are the KeeperCluster-owned kinds that older operator versions created
// without the cluster label.
var legacyKeeperKinds = []schema.GroupVersionKind{
	corev1.SchemeGroupVersion.WithKind("Service"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
	policyv1.SchemeGroupVersion.WithKind("PodDisruptionBudget"),
	networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"),
}

// labelLegacyKeeperResources adds the cluster label to KeeperCluster-owned objects created by older
// operator versions, so they remain visible through the label-filtered cache. It must complete before
// controllers start: an unlabeled object would look missing, and the operator would try to recreate it
// (or, for the quorum ConfigMap, read an empty quorum).
func labelLegacyKeeperResources(ctx context.Context, cli client.Client, namespaces []string, log controllerutil.Logger) error {
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}

	labeled := 0

	for _, ns := range namespaces {
		var keepers v1.KeeperClusterList
		if err := cli.List(ctx, &keepers, client.InNamespace(ns)); err != nil {
			return fmt.Errorf("list KeeperClusters: %w", err)
		}

		for i := range keepers.Items {
			count, err := labelKeeperResources(ctx, cli, &keepers.Items[i])
			if err != nil {
				return err
			}

			labeled += count
		}
	}

	if labeled > 0 {
		log.Info("labeled existing KeeperCluster resources", "count", labeled, "label", controllerutil.LabelClusterKey)
	}

	return nil
}

func labelKeeperResources(ctx context.Context, cli client.Client, keeper *v1.KeeperCluster) (int, error) {
	selector := labels.NewSelector().Add(
		mustRequirement(controllerutil.LabelAppKey, selection.Equals, keeper.SpecificName()),
		mustRequirement(controllerutil.LabelClusterKey, selection.DoesNotExist),
	)

	labeled := 0

	for _, gvk := range legacyKeeperKinds {
		var list unstructured.UnstructuredList
		list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))

		if err := cli.List(ctx, &list, client.InNamespace(keeper.Namespace),
			client.MatchingLabelsSelector{Selector: selector}); err != nil {
			return 0, fmt.Errorf("list %s in %s: %w", gvk.Kind, keeper.Namespace, err)
		}

		for i := range list.Items {
			obj := &list.Items[i]
			if !metav1.IsControlledBy(obj, keeper) {
				continue
			}

			obj.SetGroupVersionKind(gvk)

			err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
				if err := cli.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
					return err //nolint:wrapcheck // wrapped below
				}

				obj.SetLabels(controllerutil.MergeMaps(obj.GetLabels(), map[string]string{
					controllerutil.LabelClusterKey: keeper.Name,
				}))

				return cli.Update(ctx, obj)
			})
			if err != nil {
				return 0, fmt.Errorf("label %s %s/%s: %w", gvk.Kind, obj.GetNamespace(), obj.GetName(), err)
			}

			labeled++
		}
	}

	return labeled, nil
}
