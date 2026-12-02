package app

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

var _ = Describe("Label-filtered cache", func() {
	It("selects only operator-managed objects", func() {
		Expect(managedSelector().Matches(labels.Set(controllerutil.ManagedByLabels()))).To(BeTrue())
		Expect(managedSelector().Matches(labels.Set{"app": "unrelated"})).To(BeFalse())
	})

	It("selects ClickHouse, Keeper and version probe pods", func() {
		for _, role := range []string{
			controllerutil.LabelClickHouseValue,
			controllerutil.LabelKeeperValue,
			controllerutil.LabelVersionProbe,
		} {
			Expect(workloadSelector().Matches(labels.Set{controllerutil.LabelRoleKey: role})).To(BeTrue(), role)
		}

		Expect(workloadSelector().Matches(labels.Set{"app": "unrelated"})).To(BeFalse())
	})

	It("restricts every watched built-in kind", func() {
		byObject := cacheByObject()
		for obj, cfg := range byObject {
			Expect(cfg.Label).NotTo(BeNil(), "%T", obj)
			Expect(cfg.Label.Empty()).To(BeFalse(), "%T", obj)
		}

		Expect(byObject).To(HaveLen(len(managedKinds) + 2))
	})
})

var _ = Describe("labelManagedResources", func() {
	const namespace = "default"

	var (
		cli     client.Client
		cluster *v1.ClickHouseCluster
	)

	controlledBy := func(owner client.Object) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: v1.GroupVersion.String(),
			Kind:       "ClickHouseCluster",
			Name:       owner.GetName(),
			UID:        owner.GetUID(),
			Controller: new(true),
		}}
	}

	BeforeEach(func() {
		cluster = &v1.ClickHouseCluster{
			Name: "test", Namespace: namespace, UID: "cluster-uid",
		}

		appLabels := map[string]string{controllerutil.LabelAppKey: cluster.SpecificName()}

		cli = fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(
			cluster,
			// Created by an older operator version: must be labeled.
			&corev1.ConfigMap{
				Name: "owned-cm", Namespace: namespace, Labels: appLabels, OwnerReferences: controlledBy(cluster)},
			// Inherited another managed-by value from the cluster's spec.labels: must be relabeled.
			&appsv1.StatefulSet{
				Name: "owned-sts", Namespace: namespace, OwnerReferences: controlledBy(cluster),
				Labels: controllerutil.MergeMaps(appLabels, map[string]string{controllerutil.LabelManagedByKey: "Helm"})},
			// Same app label but not controlled by the cluster: must be left alone.
			&corev1.Secret{
				Name: "foreign-secret", Namespace: namespace, Labels: appLabels},
		).Build()
	})

	It("labels objects controlled by a cluster and nothing else", func(ctx context.Context) {
		Expect(labelManagedResources(ctx, cli, nil, controllerutil.NewLogger(zap.NewNop()))).To(Succeed())

		var cm corev1.ConfigMap
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "owned-cm"}, &cm)).To(Succeed())
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelManagedByKey, controllerutil.LabelManagedByValue))
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelAppKey, cluster.SpecificName()))

		var sts appsv1.StatefulSet
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "owned-sts"}, &sts)).To(Succeed())
		Expect(sts.Labels).To(HaveKeyWithValue(controllerutil.LabelManagedByKey, controllerutil.LabelManagedByValue))

		var secret corev1.Secret
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "foreign-secret"}, &secret)).To(Succeed())
		Expect(secret.Labels).NotTo(HaveKey(controllerutil.LabelManagedByKey))
	})

	It("is idempotent", func(ctx context.Context) {
		Expect(labelManagedResources(ctx, cli, []string{namespace}, controllerutil.NewLogger(zap.NewNop()))).To(Succeed())
		Expect(labelManagedResources(ctx, cli, []string{namespace}, controllerutil.NewLogger(zap.NewNop()))).To(Succeed())
	})
})
