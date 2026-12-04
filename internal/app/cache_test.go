package app

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.uber.org/zap"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

var _ = Describe("Label-filtered cache", func() {
	It("selects objects labeled with a cluster", func() {
		Expect(clusterSelector().Matches(labels.Set{controllerutil.LabelClusterKey: "any"})).To(BeTrue())
		Expect(clusterSelector().Matches(labels.Set{controllerutil.LabelAppKey: "unrelated"})).To(BeFalse())
	})

	It("selects objects by operator role", func() {
		selector := roleSelector(controllerutil.LabelClickHouseValue, controllerutil.LabelKeeperValue)
		Expect(selector.Matches(labels.Set{controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue})).To(BeTrue())
		Expect(selector.Matches(labels.Set{controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue})).To(BeTrue())
		Expect(selector.Matches(labels.Set{controllerutil.LabelRoleKey: controllerutil.LabelVersionProbe})).To(BeFalse())
		Expect(selector.Matches(labels.Set{controllerutil.LabelAppKey: "unrelated"})).To(BeFalse())
	})

	It("restricts every watched built-in kind", func() {
		for obj, cfg := range cacheByObject() {
			Expect(cfg.Label).NotTo(BeNil(), "%T", obj)
			Expect(cfg.Label.Empty()).To(BeFalse(), "%T", obj)
		}
	})
})

var _ = Describe("labelLegacyKeeperResources", func() {
	const namespace = "default"

	var (
		cli    client.Client
		keeper *v1.KeeperCluster
		logger controllerutil.Logger
	)

	controlledBy := func(owner client.Object) []metav1.OwnerReference {
		return []metav1.OwnerReference{{
			APIVersion: v1.GroupVersion.String(),
			Kind:       "KeeperCluster",
			Name:       owner.GetName(),
			UID:        owner.GetUID(),
			Controller: new(true),
		}}
	}

	BeforeEach(func() {
		logger = controllerutil.NewLogger(zap.NewNop())
		keeper = &v1.KeeperCluster{
			Name: "test", Namespace: namespace, UID: "keeper-uid",
		}

		appLabels := map[string]string{controllerutil.LabelAppKey: keeper.SpecificName()}

		cli = fake.NewClientBuilder().WithScheme(NewScheme()).WithObjects(
			keeper,
			// Created by an older operator version: must be labeled.
			&corev1.ConfigMap{
				Name: "quorum", Namespace: namespace, Labels: appLabels, OwnerReferences: controlledBy(keeper)},
			&policyv1.PodDisruptionBudget{
				Name: "pdb", Namespace: namespace, Labels: appLabels, OwnerReferences: controlledBy(keeper)},
			// Same app label but not controlled by the cluster: must be left alone.
			&corev1.Service{
				Name: "foreign", Namespace: namespace, Labels: appLabels},
		).Build()
	})

	It("labels objects controlled by a KeeperCluster and nothing else", func(ctx context.Context) {
		Expect(labelLegacyKeeperResources(ctx, cli, nil, logger)).To(Succeed())

		var cm corev1.ConfigMap
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "quorum"}, &cm)).To(Succeed())
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, keeper.Name))
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelAppKey, keeper.SpecificName()))
		Expect(clusterSelector().Matches(labels.Set(cm.Labels))).To(BeTrue())

		var pdb policyv1.PodDisruptionBudget
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "pdb"}, &pdb)).To(Succeed())
		Expect(pdb.Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, keeper.Name))

		var svc corev1.Service
		Expect(cli.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "foreign"}, &svc)).To(Succeed())
		Expect(svc.Labels).NotTo(HaveKey(controllerutil.LabelClusterKey))
	})

	It("is idempotent", func(ctx context.Context) {
		Expect(labelLegacyKeeperResources(ctx, cli, []string{namespace}, logger)).To(Succeed())
		Expect(labelLegacyKeeperResources(ctx, cli, []string{namespace}, logger)).To(Succeed())
	})
})
