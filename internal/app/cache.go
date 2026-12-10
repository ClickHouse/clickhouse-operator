package app

import (
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

func cacheByObject() map[client.Object]cache.ByObject {
	clusterReq, err := labels.NewRequirement(controllerutil.LabelClusterKey, selection.Exists, nil)
	if err != nil {
		panic(fmt.Sprintf("make %q requirement: %s", controllerutil.LabelClusterKey, err))
	}

	managed := cache.ByObject{Label: labels.NewSelector().Add(*clusterReq)}

	// Secret and Job reads bypass the cache, but their Owns watches still need the filter.
	return map[client.Object]cache.ByObject{
		&corev1.Service{}:               managed,
		&corev1.ConfigMap{}:             managed,
		&corev1.Secret{}:                managed,
		&corev1.Pod{}:                   managed,
		&appsv1.StatefulSet{}:           managed,
		&batchv1.Job{}:                  managed,
		&policyv1.PodDisruptionBudget{}: managed,
		&networkingv1.NetworkPolicy{}:   managed,
	}
}

// uncachedObjects are read from the API server: Secrets may be provided by the user without the cluster label,
// and PVCs and version probe Jobs keep the labels they were created with.
func uncachedObjects() []client.Object {
	return []client.Object{&corev1.Secret{}, &corev1.PersistentVolumeClaim{}, &batchv1.Job{}}
}
