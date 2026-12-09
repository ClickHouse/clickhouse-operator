package clickhouse

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	ctrlutil "github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

var _ = Describe("UpdateStage", func() {
	var rev chctrl.RevisionState

	BeforeEach(func() {
		rev = chctrl.RevisionState{
			StatefulSetRevision:   "sts-rev",
			ConfigurationRevision: "cfg-rev",
			RestartConfigRevision: "restart-rev",
			ReloadConfigRevision:  "reload-rev",
		}
	})

	settledReplica := func() replicaState {
		sts := &appsv1.StatefulSet{
			Name:       "test-0-0",
			Generation: 1,
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{ctrlutil.AnnotationConfigHash: rev.RestartConfigRevision},
					},
				},
			},
			Status: appsv1.StatefulSetStatus{
				ObservedGeneration: 1,
				ReadyReplicas:      1,
				CurrentRevision:    "rev-1",
				UpdateRevision:     "rev-1",
			},
		}
		ctrlutil.AddSpecHashToObject(sts, rev.StatefulSetRevision)

		cfg := &corev1.ConfigMap{Name: "test-0-0-configmap"}
		ctrlutil.AddObjectConfigHash(cfg, rev.ConfigurationRevision)

		pod := &corev1.Pod{
			Name: "test-0-0-0",
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type:   corev1.PodReady,
				Status: corev1.ConditionTrue,
			}}},
		}

		return replicaState{
			Version:                   "26.5.1.1",
			ReloadConfigRevision:      rev.ReloadConfigRevision,
			UsersReloadConfigRevision: rev.ReloadConfigRevision,
			STS:                       sts, CFG: cfg,
			Pod: pod,
		}
	}

	It("should report UpToDate for a settled healthy replica", func() {
		Expect(settledReplica().UpdateStage(rev)).To(Equal(chctrl.StageUpToDate))
	})

	It("should treat a reload failure as NotReadyUpToDate, not Error", func() {
		replica := settledReplica()
		replica.ReloadConfigRevision = ""
		replica.UsersReloadConfigRevision = ""
		replica.ReloadError = errors.New("dial tcp: connect: connection refused")

		Expect(replica.UpdateStage(rev)).To(Equal(chctrl.StageNotReadyUpToDate))
	})

	It("should keep a pending template change at HasDiff when the probe fails", func() {
		replica := settledReplica()
		replica.replicaProbe = replicaProbe{}
		replica.ReloadError = errors.New("dial tcp: i/o timeout")
		ctrlutil.AddSpecHashToObject(replica.STS, "next-sts-rev")

		Expect(replica.UpdateStage(rev)).To(Equal(chctrl.StageHasDiff))
	})

	It("should report Updating while waiting for a reload result", func() {
		replica := settledReplica()
		replica.replicaProbe = replicaProbe{}

		Expect(replica.UpdateStage(rev)).To(Equal(chctrl.StageUpdating))
	})

	It("should wait for an existing StatefulSet update before a new diff", func() {
		replica := settledReplica()
		replica.STS.Status.ObservedGeneration = 0
		ctrlutil.AddSpecHashToObject(replica.STS, "next-sts-rev")

		Expect(replica.UpdateStage(rev)).To(Equal(chctrl.StageUpdating))
	})
})

var _ = Describe("loadCABundle", func() {
	newReconciler := func(caBundle *v1.CABundleSelector, objs ...runtime.Object) *clickhouseReconciler {
		scheme := runtime.NewScheme()
		Expect(corev1.AddToScheme(scheme)).To(Succeed())

		client := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objs...).Build()
		cluster := &v1.ClickHouseCluster{
			Name:      "test",
			Namespace: "default",
			Spec: v1.ClickHouseClusterSpec{
				Settings: v1.ClickHouseSettings{
					TLS: v1.ClusterTLSSpec{
						CABundle: caBundle,
					},
				},
			},
		}

		return &clickhouseReconciler{
			Controller: &ClusterController{
				Client: client,
				Scheme: scheme,
			},
			Cluster: cluster,
		}
	}

	It("loads the CA bundle from the default key when key is omitted", func(ctx context.Context) {
		secret := &corev1.Secret{
			Name: "custom-ca", Namespace: "default",
			Data: map[string][]byte{DefaultCABundleKey: []byte("ca-pem-data")},
		}
		r := newReconciler(&v1.CABundleSelector{Name: "custom-ca"}, secret)

		data, err := r.loadCABundle(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal([]byte("ca-pem-data")))
	})

	It("loads the CA bundle from a custom key", func(ctx context.Context) {
		secret := &corev1.Secret{
			Name: "custom-ca", Namespace: "default",
			Data: map[string][]byte{"root.pem": []byte("custom-pem-data")},
		}
		r := newReconciler(&v1.CABundleSelector{Name: "custom-ca", Key: "root.pem"}, secret)

		data, err := r.loadCABundle(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(data).To(Equal([]byte("custom-pem-data")))
	})

	It("returns an error when the secret or key is missing", func(ctx context.Context) {
		rMissingSecret := newReconciler(&v1.CABundleSelector{Name: "missing-ca"})
		_, err := rMissingSecret.loadCABundle(ctx)
		Expect(err).To(MatchError(ContainSubstring(`get CA bundle secret "missing-ca"`)))

		secret := &corev1.Secret{
			Name: "custom-ca", Namespace: "default",
			Data: map[string][]byte{"other.crt": []byte("data")},
		}
		rMissingKey := newReconciler(&v1.CABundleSelector{Name: "custom-ca", Key: "ca.crt"}, secret)
		_, err = rMissingKey.loadCABundle(ctx)
		Expect(err).To(MatchError(ContainSubstring(`missing key "ca.crt"`)))
	})
})
