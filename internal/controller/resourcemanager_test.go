package controller

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controller/testutil"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

var _ = Describe("ReconcileResource with a label-filtered cache", func() {
	const namespace = "default"

	var (
		api      client.Client
		filtered ResourceManager
		log      controllerutil.Logger
		// conflicts is the number of upcoming Updates that fail with a conflict.
		conflicts int
	)

	desiredConfigMap := func(data string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			Kind:       "ConfigMap",
			APIVersion: "v1",
			Name:       "test-config",
			Namespace:  namespace,
			Labels: map[string]string{
				controllerutil.LabelAppKey:     "test-clickhouse",
				controllerutil.LabelClusterKey: "test",
			},
			Data: map[string]string{"config.yaml": data},
		}
	}

	// stripClusterLabel simulates an object created by an older operator version.
	stripClusterLabel := func(ctx context.Context) {
		var cm corev1.ConfigMap
		Expect(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "test-config"}, &cm)).To(Succeed())
		delete(cm.Labels, controllerutil.LabelClusterKey)
		Expect(api.Update(ctx, &cm)).To(Succeed())
	}

	get := func(ctx context.Context) corev1.ConfigMap {
		var cm corev1.ConfigMap
		Expect(api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: "test-config"}, &cm)).To(Succeed())

		return cm
	}

	BeforeEach(func() {
		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(v1.AddToScheme(scheme)).To(Succeed())

		conflicts = 0
		api = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				if conflicts > 0 {
					conflicts--
					return k8serrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), errors.New("stale"))
				}

				return c.Update(ctx, obj, opts...)
			},
		}).Build()
		log = controllerutil.NewLogger(zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

		cache := testutil.LabelFilteredClient{
			Client:   api,
			Selector: labels.SelectorFromSet(labels.Set{controllerutil.LabelClusterKey: "test"}),
		}
		owner := &v1.ClickHouseCluster{Namespace: namespace, Name: "test", UID: "test-uid"}
		filtered = NewResourceManager(&fakeController{
			client: cache, reader: api, scheme: scheme, recorder: events.NewFakeRecorder(32),
		}, owner)
	})

	It("creates the object when it doesn't exist", func(ctx context.Context) {
		changed, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())
		Expect(get(ctx).Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, "test"))
	})

	It("relabels an up-to-date object hidden from the cache without reporting a change", func(ctx context.Context) {
		_, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		stripClusterLabel(ctx)

		changed, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())

		cm := get(ctx)
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, "test"))
		Expect(cm.Data).To(HaveKeyWithValue("config.yaml", "a"))

		// Visible to the cache again: the next reconcile is a no-op.
		changed, err = filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeFalse())
	})

	It("retries a conflicting relabel of an object hidden from the cache", func(ctx context.Context) {
		_, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		stripClusterLabel(ctx)

		conflicts = 1
		_, err = filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		Expect(conflicts).To(BeZero())
		Expect(get(ctx).Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, "test"))
	})

	It("updates and relabels an outdated object hidden from the cache", func(ctx context.Context) {
		_, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("a"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		stripClusterLabel(ctx)

		changed, err := filtered.ReconcileConfigMap(ctx, log, desiredConfigMap("b"), v1.EventActionReconciling)
		Expect(err).NotTo(HaveOccurred())
		Expect(changed).To(BeTrue())

		cm := get(ctx)
		Expect(cm.Labels).To(HaveKeyWithValue(controllerutil.LabelClusterKey, "test"))
		Expect(cm.Data).To(HaveKeyWithValue("config.yaml", "b"))
	})
})
