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
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// managedKinds are the kinds the operator creates directly and labels with controllerutil.ManagedByLabels.
var managedKinds = []schema.GroupVersionKind{
	corev1.SchemeGroupVersion.WithKind("Service"),
	corev1.SchemeGroupVersion.WithKind("ConfigMap"),
	corev1.SchemeGroupVersion.WithKind("Secret"),
	appsv1.SchemeGroupVersion.WithKind("StatefulSet"),
	batchv1.SchemeGroupVersion.WithKind("Job"),
	policyv1.SchemeGroupVersion.WithKind("PodDisruptionBudget"),
	networkingv1.SchemeGroupVersion.WithKind("NetworkPolicy"),
}

// managedSelector matches objects the operator created directly.
func managedSelector() labels.Selector {
	return labels.SelectorFromSet(controllerutil.ManagedByLabels())
}

// workloadSelector matches Pods and PVCs created on the operator's behalf by StatefulSets and Jobs.
// They are selected by role rather than the managed-by label, so that existing replicas don't need
// a pod template change (and therefore a rolling restart) to stay visible to the operator.
func workloadSelector() labels.Selector {
	req, err := labels.NewRequirement(controllerutil.LabelRoleKey, selection.In, []string{
		controllerutil.LabelClickHouseValue,
		controllerutil.LabelKeeperValue,
		controllerutil.LabelVersionProbe,
	})
	if err != nil {
		panic(fmt.Sprintf("make %q requirement: %s", controllerutil.LabelRoleKey, err))
	}

	return labels.NewSelector().Add(*req)
}

// cacheByObject restricts the informers for namespaced built-in kinds to objects owned by the operator.
// Without it, the operator caches every Pod, Service, ConfigMap, Secret, etc. in the cluster, which can
// exhaust its memory limit on large clusters.
func cacheByObject() map[client.Object]cache.ByObject {
	managed := cache.ByObject{Label: managedSelector()}
	workload := cache.ByObject{Label: workloadSelector()}

	return map[client.Object]cache.ByObject{
		&corev1.Service{}:               managed,
		&corev1.ConfigMap{}:             managed,
		&corev1.Secret{}:                managed,
		&appsv1.StatefulSet{}:           managed,
		&batchv1.Job{}:                  managed,
		&policyv1.PodDisruptionBudget{}: managed,
		&networkingv1.NetworkPolicy{}:   managed,
		&corev1.Pod{}:                   workload,
		&corev1.PersistentVolumeClaim{}: workload,
	}
}

// uncachedObjects are read directly from the API server. Secrets may be supplied by the user
// (spec.externalSecret, or a pre-created cluster secret) and therefore lack the managed-by label.
func uncachedObjects() []client.Object {
	return []client.Object{&corev1.Secret{}}
}

type clusterOwner interface {
	client.Object
	SpecificName() string
}

// The startup migration patches labels onto existing operator-managed objects.
// +kubebuilder:rbac:groups="",resources=configmaps;services;secrets,verbs=patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=patch
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=patch

// labelManagedResources adds the managed-by label to objects created by older operator versions,
// so they remain visible through the label-filtered cache. It must complete before controllers start:
// an unlabeled object would look missing, and the operator would try to recreate it.
func labelManagedResources(ctx context.Context, cli client.Client, namespaces []string, log controllerutil.Logger) error {
	if len(namespaces) == 0 {
		namespaces = []string{metav1.NamespaceAll}
	}

	var owners []clusterOwner

	for _, ns := range namespaces {
		var chList v1.ClickHouseClusterList
		if err := cli.List(ctx, &chList, client.InNamespace(ns)); err != nil {
			return fmt.Errorf("list ClickHouseClusters: %w", err)
		}

		for i := range chList.Items {
			owners = append(owners, &chList.Items[i])
		}

		var keeperList v1.KeeperClusterList
		if err := cli.List(ctx, &keeperList, client.InNamespace(ns)); err != nil {
			return fmt.Errorf("list KeeperClusters: %w", err)
		}

		for i := range keeperList.Items {
			owners = append(owners, &keeperList.Items[i])
		}
	}

	// NotEquals also matches objects without the label, and objects that inherited another
	// managed-by value (e.g. "Helm") from the cluster's spec.labels.
	notManaged, err := labels.NewRequirement(controllerutil.LabelManagedByKey, selection.NotEquals,
		[]string{controllerutil.LabelManagedByValue})
	if err != nil {
		return fmt.Errorf("make %q requirement: %w", controllerutil.LabelManagedByKey, err)
	}

	labeled := 0

	for _, owner := range owners {
		appReq, err := labels.NewRequirement(controllerutil.LabelAppKey, selection.Equals, []string{owner.SpecificName()})
		if err != nil {
			return fmt.Errorf("make %q requirement: %w", controllerutil.LabelAppKey, err)
		}

		selector := labels.NewSelector().Add(*appReq, *notManaged)

		for _, gvk := range managedKinds {
			// Metadata-only list: no need to pull Secret data or full StatefulSet specs into memory.
			var list metav1.PartialObjectMetadataList
			list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))

			if err := cli.List(ctx, &list, client.InNamespace(owner.GetNamespace()),
				client.MatchingLabelsSelector{Selector: selector}); err != nil {
				return fmt.Errorf("list %s in %s: %w", gvk.Kind, owner.GetNamespace(), err)
			}

			for i := range list.Items {
				obj := &list.Items[i]
				if !metav1.IsControlledBy(obj, owner) {
					continue
				}

				obj.SetGroupVersionKind(gvk)

				patch := client.MergeFrom(obj.DeepCopy())
				obj.SetLabels(controllerutil.MergeMaps(obj.GetLabels(), controllerutil.ManagedByLabels()))

				if err := cli.Patch(ctx, obj, patch); err != nil {
					return fmt.Errorf("label %s %s/%s: %w", gvk.Kind, obj.Namespace, obj.Name, err)
				}

				labeled++
			}
		}
	}

	if labeled > 0 {
		log.Info("labeled existing operator-managed resources", "count", labeled, "label", controllerutil.LabelManagedByKey)
	}

	return nil
}
