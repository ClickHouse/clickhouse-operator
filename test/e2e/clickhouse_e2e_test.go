package e2e

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"net"
	"path"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	certv1 "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"
	mcertv1 "github.com/cert-manager/cert-manager/pkg/apis/meta/v1"
	"github.com/go-sql-driver/mysql"
	gcmp "github.com/google/go-cmp/cmp"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	storagev1 "k8s.io/api/storage/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal"
	ctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller/clickhouse"
	keeperctrl "github.com/ClickHouse/clickhouse-operator/internal/controller/keeper"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/test/testutil"
)

var _ = Describe("ClickHouse controller", Label("clickhouse"), func() {
	When("manage clickhouse with single keeper", func() {
		var (
			ns     string
			keeper v1.KeeperCluster
		)

		BeforeEach(func(ctx context.Context) {
			ns = testutil.EnsureTestNamespace(ctx, env)

			name := fmt.Sprintf("clickhouse-test-%d", rand.Uint32()) //nolint:gosec
			// Use standalone keeper for ClickHouse tests to save resources in CI
			keeper = testutil.NewKeeperCluster(ns, name).WithStorage(defaultStorage).Cluster()
			Expect(k8sClient.Create(ctx, &keeper)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &keeper)).To(Succeed())
			})

			env.WaitKeeperUpdatedAndReady(ctx, &keeper, 2*time.Minute)
		})

		DescribeTable("standalone ClickHouse updates", func(ctx context.Context, specUpdate v1.ClickHouseClusterSpec) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("test-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
				},
			}
			checks := 0

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)

			By("updating cluster CR")
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
			Expect(controllerutil.ApplyDefault(&specUpdate, cr.Spec)).To(Succeed())
			cr.Spec = specUpdate
			Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
			Expect(cr.Status.Version).To(HavePrefix(cr.Spec.ContainerTemplate.Image.Tag))
			env.ClickHouseRWChecks(ctx, &cr, &checks)
		},
			Entry("update log level", v1.ClickHouseClusterSpec{Settings: v1.ClickHouseSettings{
				Logger: v1.LoggerConfig{Level: "warning"},
			}}),
			Entry("update server settings", v1.ClickHouseClusterSpec{Settings: v1.ClickHouseSettings{
				ExtraConfig: runtime.RawExtension{Raw: []byte(`{"background_pool_size": 20}`)},
			}}),
			Entry("upgrade version", v1.ClickHouseClusterSpec{ContainerTemplate: v1.ContainerTemplateSpec{
				Image: v1.ContainerImage{Tag: UpdateVersion},
			}}),
			Entry("scale up to 2 replicas", v1.ClickHouseClusterSpec{Replicas: new(int32(2))}),
		)

		DescribeTable("ClickHouse cluster updates", func(
			ctx context.Context,
			baseReplicas int,
			specUpdate v1.ClickHouseClusterSpec,
		) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("test-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(baseReplicas)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
				},
			}
			checks := 0

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)

			By("updating cluster CR")
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
			Expect(controllerutil.ApplyDefault(&specUpdate, cr.Spec)).To(Succeed())
			cr.Spec = specUpdate
			Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 5*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)
		},
			Entry("update log level", 3, v1.ClickHouseClusterSpec{Settings: v1.ClickHouseSettings{
				Logger: v1.LoggerConfig{Level: "warning"},
			}}),
			Entry("update server settings", 3, v1.ClickHouseClusterSpec{Settings: v1.ClickHouseSettings{
				ExtraConfig: runtime.RawExtension{Raw: []byte(`{"background_pool_size": 20}`)},
			}}),
			Entry("upgrade version", 3, v1.ClickHouseClusterSpec{ContainerTemplate: v1.ContainerTemplateSpec{
				Image: v1.ContainerImage{Tag: UpdateVersion},
			}}),
			Entry("scale up to 3 replicas", 2, v1.ClickHouseClusterSpec{Replicas: new(int32(3))}),
			Entry("scale down to 2 replicas", 3, v1.ClickHouseClusterSpec{Replicas: new(int32(2))}),
		)

		It("should surface system.warnings as ClickHouseWarning events", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("warnings-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
					Settings: v1.ClickHouseSettings{
						ExtraConfig: runtime.RawExtension{Raw: []byte(`{"max_table_num_to_warn": 1}`)},
					},
				},
			}

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)

			By("creating enough tables to exceed max_table_num_to_warn")

			chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
			Expect(err).NotTo(HaveOccurred())

			defer chClient.Close()

			for i := range 2 {
				Expect(chClient.Exec(ctx, fmt.Sprintf(
					"CREATE TABLE IF NOT EXISTS default.warn_t%d (x UInt64) ENGINE = MergeTree ORDER BY x", i))).To(Succeed())
			}

			const tableWarning = "The number of attached tables"

			By("confirming the table-count warning is present in system.warnings table")
			Eventually(func(g Gomega) {
				rows, err := chClient.Query(ctx, "SELECT message FROM system.warnings")
				g.Expect(err).NotTo(HaveOccurred())

				defer func() { _ = rows.Close() }()

				var warnings []string
				for rows.Next() {
					var m string
					g.Expect(rows.Scan(&m)).To(Succeed())
					warnings = append(warnings, m)
				}

				g.Expect(rows.Err()).NotTo(HaveOccurred())
				g.Expect(warnings).To(ContainElement(ContainSubstring(tableWarning)),
					"expected the table-count warning in system.warnings, got: %v", warnings)
			}).WithPolling(pollingInterval).WithTimeout(time.Minute).Should(Succeed())

			By("asserting the operator surfaced it as a ClickHouseWarning event")
			Eventually(func(g Gomega) {
				var events corev1.EventList
				g.Expect(k8sClient.List(ctx, &events, client.InNamespace(ns))).To(Succeed())

				var seen []string
				for _, e := range events.Items {
					if e.Reason == v1.EventReasonClickHouseWarning && e.InvolvedObject.Name == cr.Name {
						seen = append(seen, e.Message)
					}
				}

				g.Expect(seen).To(ContainElement(ContainSubstring(tableWarning)),
					"no ClickHouseWarning event carrying %q; events seen: %v", tableWarning, seen)
			}).WithPolling(pollingInterval).WithTimeout(2 * time.Minute).Should(Succeed())
		})

		It("controls Pod readiness gate to allow client traffic only for initialized replicas", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				Namespace: ns,
				Name:      fmt.Sprintf("gate-%d", time.Now().UnixNano()),
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(2)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
				},
			}

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)

			survivor, removed := v1.ClickHouseReplicaID{Index: 0}, v1.ClickHouseReplicaID{Index: 1}

			By("creating unreplicated test data", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.Exec(ctx, "CREATE TABLE default.test (a Int) Engine=ReplicatedMergeTree")).To(Succeed())
				Expect(chClient.ExecReplica(ctx, survivor, "SYSTEM STOP FETCHES default.test")).To(Succeed())
				Expect(chClient.ExecReplica(ctx, removed,
					"INSERT INTO default.test SELECT number FROM numbers(1000)")).To(Succeed())

				var survivorRows uint64
				Expect(chClient.QueryRowReplica(ctx, survivor, "SELECT count() FROM default.test", &survivorRows)).To(Succeed())
				Expect(survivorRows).To(Equal(uint64(0)))
			})

			By("scheduling replica 1 deletion", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				*cr.Spec.Replicas = 1
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
			})

			By("ensuring replica 1 is unpublished, but not removed", func() {
				var (
					pod    corev1.Pod
					podUID types.UID
					podKey = types.NamespacedName{Namespace: ns, Name: cr.StatefulSetNameByReplicaID(removed) + "-0"}
				)

				Eventually(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, podKey, &pod)).To(Succeed())
					g.Expect(ctrl.PodConditionTrue(&pod, v1.ReplicaInitializedCondition)).To(BeFalse())
					podUID = pod.UID
				}).WithPolling(pollingInterval).WithTimeout(time.Minute).Should(Succeed())

				Consistently(func(g Gomega) {
					g.Expect(k8sClient.Get(ctx, podKey, &pod)).To(Succeed())
					g.Expect(pod.UID).To(Equal(podUID))
				}).WithPolling(pollingInterval).WithTimeout(20 * time.Second).Should(Succeed())
			})

			By("ensuring replica 1 is deleted, after replication is enabled", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.ExecReplica(ctx, survivor, "SYSTEM START FETCHES default.test")).To(Succeed())
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)

				var survivorRows uint64
				Expect(chClient.QueryRowReplica(ctx, survivor, "SELECT count() FROM default.test", &survivorRows)).To(Succeed())
				Expect(survivorRows).To(Equal(uint64(1000)))
			})
		})

		It("should work with custom data folder mount", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("custom-disk-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(1)),
					DataVolumeClaimSpec: nil, // Diskless configuration
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					PodTemplate: v1.PodTemplateSpec{
						Volumes: []corev1.Volume{{
							Name:     "custom-data",
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						}},
					},
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "custom-data",
							MountPath: "/var/lib/clickhouse",
						}},
					},
				},
			}

			By("creating diskless ClickHouse cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting diskless ClickHouse cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, new(0))
		})

		It("should recreate stuck pods", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("custom-disk-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(1)),
					DataVolumeClaimSpec: nil, // Diskless configuration
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
						Env: []corev1.EnvVar{{
							Name: "BROKEN_REF",
							ValueFrom: &corev1.EnvVarSource{
								SecretKeyRef: &corev1.SecretKeySelector{
									Name: "nonexistent-secret",
									Key:  "key",
								},
							},
						}},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				cond := meta.FindStatusCondition(cr.Status.Conditions, v1.ConditionTypeReplicaStartupSucceeded)
				g.Expect(cond).ToNot(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(BeEquivalentTo(v1.ConditionReasonReplicaError))
			}).WithPolling(pollingInterval).WithTimeout(time.Minute).Should(Succeed())

			cr.Spec.ContainerTemplate.Env = nil
			Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, new(0))
		})

		It("should resize PVCs on every replica", func(ctx context.Context) {
			By("creating an expandable StorageClass")

			sc := &storagev1.StorageClass{
				ObjectMeta: metav1.ObjectMeta{
					Name: fmt.Sprintf("expandable-%d", rand.Uint32()), //nolint:gosec
				},
				Provisioner:          "rancher.io/local-path",
				VolumeBindingMode:    new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowVolumeExpansion: new(true),
				ReclaimPolicy:        new(corev1.PersistentVolumeReclaimDelete),
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sc))).To(Succeed())
			})

			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("pvc-resize-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(3)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					DataVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						StorageClassName: &sc.Name,
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("1Gi"),
							},
						},
					},
				},
			}

			By("creating cluster CR with 3 replicas")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)

			By("recording initial PVC sizes")

			listOpts := []client.ListOption{
				client.InNamespace(ns),
				client.MatchingLabels{controllerutil.LabelAppKey: cr.SpecificName()},
			}

			var pvcs corev1.PersistentVolumeClaimList
			Expect(k8sClient.List(ctx, &pvcs, listOpts...)).To(Succeed())
			Expect(pvcs.Items).To(HaveLen(int(cr.Replicas())), "expected one PVC per replica")

			for _, pvc := range pvcs.Items {
				Expect(pvc.Spec.Resources.Requests.Storage().Cmp(
					*cr.Spec.DataVolumeClaimSpec.Resources.Requests.Storage())).To(Equal(0),
					"actual: %v, spec: %v", pvc.Spec.Resources, cr.Spec.DataVolumeClaimSpec.Resources)
			}

			By("upgrading storage request from 1Gi to 2Gi")

			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
			cr.Spec.DataVolumeClaimSpec.Resources.Requests[corev1.ResourceStorage] = resource.MustParse("2Gi")
			Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)

			Expect(k8sClient.List(ctx, &pvcs, listOpts...)).To(Succeed())
			Expect(pvcs.Items).To(HaveLen(int(cr.Replicas())), "expected one PVC per replica")

			for _, pvc := range pvcs.Items {
				Expect(pvc.Spec.Resources.Requests.Storage().Cmp(
					*cr.Spec.DataVolumeClaimSpec.Resources.Requests.Storage())).To(Equal(0),
					"actual: %v, spec: %v", pvc.Spec.Resources, cr.Spec.DataVolumeClaimSpec.Resources)
			}
		})

		It("should provision and resize JBOD additional disks", func(ctx context.Context) {
			By("creating an expandable StorageClass")

			sc := &storagev1.StorageClass{
				Name:                 fmt.Sprintf("jbod-expandable-%d", rand.Uint32()), //nolint:gosec
				Provisioner:          "rancher.io/local-path",
				VolumeBindingMode:    new(storagev1.VolumeBindingWaitForFirstConsumer),
				AllowVolumeExpansion: new(true),
				ReclaimPolicy:        new(corev1.PersistentVolumeReclaimDelete),
			}
			Expect(k8sClient.Create(ctx, sc)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, sc))).To(Succeed())
			})

			diskSpec := corev1.PersistentVolumeClaimSpec{
				StorageClassName: &sc.Name,
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			}

			cr := v1.ClickHouseCluster{
				Namespace: ns,
				Name:      "jbod",
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
					DataVolumeClaimSpec: &diskSpec,
					AdditionalVolumeClaimTemplates: []v1.PersistentVolumeClaimTemplate{
						{Name: "disk1", Spec: diskSpec},
						{Name: "disk2", Spec: diskSpec},
					},
				},
			}
			checks := 0

			verifyDisks := func(size resource.Quantity) {
				var pvcs corev1.PersistentVolumeClaimList
				Expect(k8sClient.List(ctx, &pvcs, client.InNamespace(ns),
					client.MatchingLabels{controllerutil.LabelAppKey: cr.SpecificName()})).To(Succeed())

				existingDisks := make([]string, 0, len(pvcs.Items))
				for i, d := range pvcs.Items {
					existingDisks = append(existingDisks, pvcs.Items[i].Labels[controllerutil.LabelDiskName])

					Expect(d.Spec.Resources.Requests.Storage().Cmp(size)).To(BeZero())
				}

				Expect(existingDisks).To(ConsistOf(internal.PersistentVolumeName, "disk1", "disk2"))

				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				var diskCount int64
				Expect(chClient.QueryRowReplica(ctx, v1.ClickHouseReplicaID{},
					"SELECT count()::Int64 FROM system.disks", &diskCount)).To(Succeed())
				Expect(diskCount).To(Equal(int64(3)), "server should see base + 2 additional disks")
			}

			By("creating cluster CR with 2 additional disks")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				By("deleting cluster CR")
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)
			verifyDisks(resource.MustParse("1Gi"))

			By("resizing disks")

			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())

			diskSpec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}
			cr.Spec.DataVolumeClaimSpec = &diskSpec
			cr.Spec.AdditionalVolumeClaimTemplates[0].Spec = diskSpec
			cr.Spec.AdditionalVolumeClaimTemplates[1].Spec = diskSpec
			Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)
			verifyDisks(resource.MustParse("2Gi"))
		})

		It("should generate encrypted storage policy if enabled", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("enc-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(1)),
					ContainerTemplate:   v1.ContainerTemplateSpec{Image: v1.ContainerImage{Tag: BaseVersion}},
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
					DataVolumeClaimSpec: &defaultStorage,
					Settings:            v1.ClickHouseSettings{Encryption: &v1.EncryptionSettings{}},
				},
			}

			By("creating cluster CR with encryption enabled")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)

			chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
			Expect(err).NotTo(HaveOccurred())

			defer chClient.Close()

			By("verifying the encrypted storage policy exists")

			var policies int64
			Expect(chClient.QueryRowReplica(ctx, v1.ClickHouseReplicaID{}, `SELECT count()::Int64 
				FROM system.storage_policies WHERE
				policy_name = 'encrypted' AND arrayAll(x -> endsWith(x,'_encrypted'), disks)`, &policies)).To(Succeed())
			Expect(policies).To(BeNumerically(">=", 1))
		})

		It("should correctly configure access", func(ctx context.Context) {
			var (
				password    = fmt.Sprintf("test-password-%d", rand.Uint32()) //nolint:gosec
				passwordSHA = controllerutil.Sha256Hash([]byte(password))
				auth        = clickhouse.Auth{
					Username: "default",
					Password: password,
				}
			)

			secret := corev1.Secret{
				Name:      fmt.Sprintf("default-pass-%d", rand.Uint32()), //nolint:gosec
				Namespace: ns,
				Data: map[string][]byte{
					"password": []byte(passwordSHA),
				},
			}

			cr := &v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("clickhouse-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(2)),
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
					},
					DataVolumeClaimSpec: &defaultStorage,
					Settings: v1.ClickHouseSettings{
						DefaultUserPassword: &v1.DefaultPasswordSelector{
							PasswordType: "password_sha256_hex",
							Secret: &v1.SecretKeySelector{
								Name: secret.Name,
								Key:  "password",
							},
						},
						ExtraUsersConfig: runtime.RawExtension{
							Raw: []byte(fmt.Sprintf(`{"users": {"custom": {"password_sha256_hex": "%s"}}}`, passwordSHA)),
						},
					},
				},
			}

			By("creating secret")
			Expect(k8sClient.Create(ctx, &secret)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &secret)).To(Succeed())
			})

			By("creating clickhouse")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, cr, 2*time.Minute)

			checks := 0

			By("checking accessible with default user credentials")
			env.ClickHouseRWChecks(ctx, cr, &checks, auth)

			By("checking accessible with operator management user credentials")

			var managementSecret corev1.Secret
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      cr.SecretName(),
				Namespace: cr.Namespace,
			}, &managementSecret)).To(Succeed())
			env.ClickHouseRWChecks(ctx, cr, &checks, clickhouse.Auth{
				Username: chctrl.OperatorManagementUsername,
				Password: string(managementSecret.Data[chctrl.SecretKeyManagementPassword]),
			})

			By("checking accessible with custom user credentials")
			env.ClickHouseRWChecks(ctx, cr, &checks, clickhouse.Auth{
				Username: "custom",
				Password: password,
			})

			newPassword := fmt.Sprintf("test-password-%d", rand.Uint32()) //nolint:gosec
			By("creating sql user and granting permissions", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, cr, auth)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.Exec(ctx, fmt.Sprintf(
					"CREATE USER sql_test IDENTIFIED WITH sha256_password BY '%s'", newPassword),
				)).To(Succeed())
				Expect(chClient.Exec(ctx, "GRANT ALL ON *.* TO sql_test")).To(Succeed())
			})

			By("checking accessible with sql user credentials")
			env.ClickHouseRWChecks(ctx, cr, &checks, clickhouse.Auth{
				Username: "sql_test",
				Password: newPassword,
			})
		})

		It("should correctly mount custom configs", func(ctx context.Context) {
			auth := clickhouse.Auth{
				Username: "custom",
				Password: "test-password",
			}

			customConfigMap := corev1.ConfigMap{
				Name:      fmt.Sprintf("custom-config-%d", rand.Uint32()), //nolint:gosec
				Namespace: ns,
				Data: map[string]string{
					"user.yaml": fmt.Sprintf(`{"users": {"%s": {
					"password_sha256_hex": "%s",
					"grants": {"query": ["GRANT ALL ON *.*"]}
				}}}`, auth.Username, controllerutil.Sha256Hash([]byte(auth.Password))),
					"config.yaml": `{"max_table_size_to_drop": 7}`,
				},
			}

			cr := &v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("clickhouse-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(2)),
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					PodTemplate: v1.PodTemplateSpec{
						Volumes: []corev1.Volume{
							{
								Name: "custom-user",
								ConfigMap: &corev1.ConfigMapVolumeSource{
									Name: customConfigMap.Name,
									Items: []corev1.KeyToPath{
										{
											Key:  "user.yaml",
											Path: "custom.yaml",
										},
									},
								},
							},
							{
								Name: "custom-config",
								ConfigMap: &corev1.ConfigMapVolumeSource{
									Name: customConfigMap.Name,
									Items: []corev1.KeyToPath{{
										Key:  "config.yaml",
										Path: "max_size.yaml",
									}},
								},
							},
						},
					},
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "custom-user",
							MountPath: "/etc/clickhouse-server/users.d/",
							ReadOnly:  true,
						}, {
							Name:      "custom-config",
							MountPath: "/etc/clickhouse-server/config.d/",
							ReadOnly:  true,
						}},
					},
					DataVolumeClaimSpec: &defaultStorage,
				},
			}

			By("creating custom configmap")
			Expect(k8sClient.Create(ctx, &customConfigMap)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &customConfigMap)).To(Succeed())
			})

			By("creating clickhouse")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, cr, 2*time.Minute)

			By("checking custom user access works")
			env.ClickHouseRWChecks(ctx, cr, new(0), auth)

			chClient, err := testutil.NewClickHouseClient(ctx, podDialer, cr, auth)
			Expect(err).NotTo(HaveOccurred())

			defer chClient.Close()

			var maxTableSizeToDrop string

			query := "SELECT value FROM system.server_settings WHERE name = 'max_table_size_to_drop'"

			By("checking custom setting applied")
			Expect(chClient.QueryRow(ctx, query, &maxTableSizeToDrop)).To(Succeed())
			Expect(maxTableSizeToDrop).To(Equal("7"))
		})

		It("should expose AdditionalPorts and reach a user-configured MySQL listener", func(ctx context.Context) {
			const (
				mysqlPortName = "mysql"
				mysqlPort     = 9004
			)

			cr := &v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("clickhouse-mysql-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
					AdditionalPorts: []v1.AdditionalPort{
						{Name: mysqlPortName, Port: mysqlPort},
					},
					Settings: v1.ClickHouseSettings{
						ExtraConfig: runtime.RawExtension{Raw: []byte(`{
							"protocols": {
								"mysql": {
									"type": "mysql",
									"port": 9004,
									"description": "user-configured mysql"
								}
							}
						}`)},
					},
				},
			}

			By("creating clickhouse with MySQL interface")
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, cr, 3*time.Minute)

			By("asserting the headless Service carries the user-declared port")
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), cr)).To(Succeed())

			var svc corev1.Service
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: cr.Namespace,
				Name:      cr.HeadlessServiceName(),
			}, &svc)).To(Succeed())

			foundOnService := false
			for _, p := range svc.Spec.Ports {
				if p.Name == mysqlPortName && p.Port == int32(mysqlPort) {
					foundOnService = true
				}
			}

			Expect(foundOnService).To(BeTrue(), "service must expose the AdditionalPort")

			By("connecting to ClickHouse over the MySQL wire protocol via port-forward")
			mysql.RegisterDialContext(cr.Namespace, func(ctx context.Context, addr string) (net.Conn, error) {
				return podDialer(ctx, addr)
			})

			replicaID := v1.ClickHouseReplicaID{}
			addr := fmt.Sprintf("%s:%d", cr.HostnameByID(replicaID), mysqlPort)
			dsn := fmt.Sprintf("default:@%s(%s)/default?timeout=15s&readTimeout=15s&writeTimeout=15s", cr.Namespace, addr)
			db, err := sql.Open("mysql", dsn)

			Expect(err).NotTo(HaveOccurred())

			defer func() { _ = db.Close() }()

			Expect(db.PingContext(ctx)).To(Succeed())
		})

		It("should generate correct sharded cluster configuration", func(ctx context.Context) {
			password := fmt.Sprintf("test-password-%d", rand.Uint32()) //nolint:gosec
			secret := corev1.Secret{
				Name:      fmt.Sprintf("default-pass-%d", rand.Uint32()), //nolint:gosec
				Namespace: ns,
				Data: map[string][]byte{
					"password_sha": []byte(controllerutil.Sha256Hash([]byte(password))),
				},
			}
			Expect(k8sClient.Create(ctx, &secret)).To(Succeed())

			ch := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("clickhouse-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(2)),
					Shards:   new(int32(2)),
					KeeperClusterRef: &v1.KeeperClusterReference{
						Name: keeper.Name,
					},
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{
							Tag: BaseVersion,
						},
					},
					DataVolumeClaimSpec: &defaultStorage,
					Settings: v1.ClickHouseSettings{
						DefaultUserPassword: &v1.DefaultPasswordSelector{
							PasswordType: "password_sha256_hex",
							Secret: &v1.SecretKeySelector{
								Name: secret.Name,
								Key:  "password_sha",
							},
						},
					},
				},
			}
			Expect(k8sClient.Create(ctx, &ch)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &ch)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &ch, 2*time.Minute)

			chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &ch, clickhouse.Auth{
				Username: "default",
				Password: password,
			})
			Expect(err).NotTo(HaveOccurred())

			defer chClient.Close()

			By("creating schema and inserting data")

			setupQueries := `
			CREATE DATABASE test_dist ON CLUSTER default Engine=Replicated;
			CREATE TABLE test_dist.data (id Int32) ENGINE = ReplicatedMergeTree() ORDER BY id;
			CREATE TABLE test_dist.dist (id Int32) ENGINE = Distributed(default, test_dist, data, id%2);
			INSERT INTO test_dist.dist SELECT number FROM numbers(10)`
			for q := range strings.SplitSeq(setupQueries, ";") {
				Expect(chClient.Exec(ctx, q)).To(Succeed())
			}

			By("ensuring data is not duplicated and remote hosts could be queried")
			Eventually(func() string {
				rows, err := chClient.Query(ctx, "SELECT getMacro('shard') shard, sum(id) sum FROM test_dist.dist GROUP BY shard")

				Expect(err).NotTo(HaveOccurred())
				defer func() {
					Expect(rows.Close()).To(Succeed())
				}()

				response := map[string]int64{}
				for rows.Next() {
					var (
						shard string
						sum   int64
					)

					Expect(rows.Scan(&shard, &sum)).To(Succeed())
					response[shard] = sum
				}

				Expect(rows.Err()).ToNot(HaveOccurred())

				return gcmp.Diff(response, map[string]int64{
					"0": 20,
					"1": 25,
				})
			}, "10s").WithPolling(pollingInterval).Should(BeEmpty())
		})

		It("should recreate replicated databases on a replica rebuilt from an empty volume", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("rebuild-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(2)),
					Shards:   new(int32(2)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
				},
			}
			checks := 0

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)

			source := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
			hasLocalDatabase := func(client *testutil.ClickHouseClient, id v1.ClickHouseReplicaID) (bool, error) {
				var n uint64

				query := "SELECT count() FROM system.databases WHERE name = 'local_only'"
				if err := client.QueryRowReplica(ctx, id, query, &n); err != nil {
					return false, fmt.Errorf("count local_only database on %s: %w", id, err)
				}

				return n > 0, nil
			}

			By("creating a database on a single serving replica", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.ExecReplica(ctx, source, "CREATE DATABASE local_only "+
					"ENGINE = Replicated('/clickhouse/databases/local_only', '{shard}', '{replica}')")).To(Succeed())
			})

			By("discarding the replica's volume and pod")

			victim := v1.ClickHouseReplicaID{ShardID: 1, Index: 0}
			podName := cr.StatefulSetNameByReplicaID(victim) + "-0"
			pvcName := internal.PersistentVolumeName + "-" + podName

			var pvc corev1.PersistentVolumeClaim
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pvcName}, &pvc)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &pvc)).To(Succeed())

			pv := corev1.PersistentVolume{Name: pvc.Spec.VolumeName}
			Expect(k8sClient.Delete(ctx, &pv)).To(Succeed())

			var pod corev1.Pod
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &pod)).To(Succeed())

			By("waiting for the pod and volume recreation")
			Eventually(func(g Gomega) {
				var current corev1.Pod
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: podName}, &current)).To(Succeed())
				g.Expect(current.UID).NotTo(Equal(pod.UID))

				var currentPVC corev1.PersistentVolumeClaim
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pvcName}, &currentPVC)).To(Succeed())
				g.Expect(currentPVC.UID).NotTo(Equal(pvc.UID))

				err := k8sClient.Get(ctx, types.NamespacedName{Name: pv.Name}, &corev1.PersistentVolume{})
				g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "old PV should be gone")
			}, 2*time.Minute).WithPolling(pollingInterval).Should(Succeed())

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, &checks)

			By("ensuring only the rebuilt replica received the database, replicas serving traffic are never changed", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(hasLocalDatabase(chClient, victim)).To(BeTrue())

				// Holds after the rebuilt replica holding the database becomes initialized, i.e. a sync source.
				Consistently(func(g Gomega) {
					for _, id := range []v1.ClickHouseReplicaID{{ShardID: 0, Index: 1}, {ShardID: 1, Index: 1}} {
						g.Expect(hasLocalDatabase(chClient, id)).To(BeFalse(), "replica %s", id)
					}
				}).WithTimeout(20 * time.Second).WithPolling(pollingInterval).Should(Succeed())
			})
		})

		It("should successfully stop and start cluster", func(ctx context.Context) {
			cr := testutil.NewClickHouseCluster(ns, "stoppable").
				WithStorage(defaultStorage).
				WithKeeper(keeper.Name).
				WithReplicas(2).
				Cluster()
			checks := 0

			By("creating cluster CR", func() {
				Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
				DeferCleanup(func(ctx context.Context) {
					Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
				})
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
				env.ClickHouseRWChecks(ctx, &cr, &checks)
			})

			assertNothingLeft := func(app string) {
				for _, list := range []client.ObjectList{&corev1.PodList{}, &policyv1.PodDisruptionBudgetList{}} {
					Expect(k8sClient.List(ctx, list, client.InNamespace(ns),
						client.MatchingLabels{controllerutil.LabelAppKey: app})).To(Succeed())
					Expect(meta.ExtractList(list)).To(BeEmpty())
				}
			}

			By("stopping ClickHouse", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				cr.Spec.Replicas = new(int32(0))
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
				assertNothingLeft(cr.SpecificName())
			})

			By("stopping Keeper", func() {
				Expect(k8sClient.Get(ctx, keeper.NamespacedName(), &keeper)).To(Succeed())
				keeper.Spec.Replicas = new(int32(0))
				Expect(k8sClient.Update(ctx, &keeper)).To(Succeed())
				env.WaitKeeperUpdatedAndReady(ctx, &keeper, 2*time.Minute)
				assertNothingLeft(keeper.SpecificName())
			})

			By("starting Keeper", func() {
				Expect(k8sClient.Get(ctx, keeper.NamespacedName(), &keeper)).To(Succeed())
				keeper.Spec.Replicas = new(int32(1))
				Expect(k8sClient.Update(ctx, &keeper)).To(Succeed())
				env.WaitKeeperUpdatedAndReady(ctx, &keeper, 2*time.Minute)
			})

			By("starting ClickHouse", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				cr.Spec.Replicas = new(int32(1))
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
				env.ClickHouseRWChecks(ctx, &cr, &checks)
			})
		})

		DescribeTable("should rejoin replica after scale-down", func(ctx context.Context, keepDisk bool) {
			cr := testutil.NewClickHouseCluster(ns, "rejoin-empty").
				WithStorage(defaultStorage).
				WithReplicas(3).
				WithKeeper(keeper.Name).
				Cluster()

			By("creating cluster CR", func() {
				Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
				DeferCleanup(func(ctx context.Context) {
					Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
				})
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)
			})

			rejoined := v1.ClickHouseReplicaID{Index: 2}

			By("creating a replicated table with rows", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.Exec(ctx,
					"CREATE TABLE default.scale_test (id UInt64) Engine=ReplicatedMergeTree ORDER BY id")).To(Succeed())
				Expect(chClient.Exec(ctx, "INSERT INTO default.scale_test SELECT number FROM numbers(1000)")).To(Succeed())
				Expect(chClient.Exec(ctx,
					"CREATE TABLE default.dropped_table (id UInt64) Engine=ReplicatedMergeTree ORDER BY id")).To(Succeed())
				Expect(chClient.Exec(ctx, "INSERT INTO default.dropped_table SELECT number FROM numbers(100)")).To(Succeed())
				Expect(chClient.Exec(ctx, "CREATE DATABASE dropped_db ON CLUSTER 'default' "+
					"ENGINE = Replicated('/clickhouse/databases/dropped_db')")).To(Succeed())
			})

			By("scaling down to deregister the replica", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				*cr.Spec.Replicas = 2
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)
			})

			By("verifying the removed replica is deregistered from the database and its tables", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Eventually(func(g Gomega) {
					for _, query := range []string{
						"SELECT toUInt64(total_replicas) FROM system.database_replicas WHERE database = 'default'",
						"SELECT toUInt64(total_replicas) FROM system.replicas WHERE database = 'default' AND table = 'scale_test'",
					} {
						var replicas uint64
						g.Expect(chClient.QueryRowReplica(ctx, v1.ClickHouseReplicaID{Index: 0}, query, &replicas)).To(Succeed())
						g.Expect(replicas).To(Equal(uint64(2)), query)
					}
				}, time.Minute).WithPolling(pollingInterval).Should(Succeed())
			})

			if !keepDisk {
				By("discarding the removed replica's retained volume", func() {
					pvcName := internal.PersistentVolumeName + "-" + cr.StatefulSetNameByReplicaID(rejoined) + "-0"

					var pvc corev1.PersistentVolumeClaim
					Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pvcName}, &pvc)).To(Succeed())
					Expect(k8sClient.Delete(ctx, &pvc)).To(Succeed())

					Eventually(func(g Gomega) {
						err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns, Name: pvcName}, &corev1.PersistentVolumeClaim{})
						g.Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "retained PVC should be gone")
					}, time.Minute).WithPolling(pollingInterval).Should(Succeed())
				})
			}

			By("changing data and dropping objects the removed replica still has", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.Exec(ctx,
					"INSERT INTO default.scale_test SELECT number + 1000 FROM numbers(500)")).To(Succeed())

				Expect(chClient.Exec(ctx, "DROP TABLE default.dropped_table SYNC")).To(Succeed())

				for _, id := range []v1.ClickHouseReplicaID{{Index: 0}, {Index: 1}} {
					Expect(chClient.ExecReplica(ctx, id, "DROP DATABASE dropped_db SYNC")).To(Succeed())
				}
			})

			By("recreating replica", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				*cr.Spec.Replicas = 3
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())
			})

			By("waiting for the operator to initialize the rejoined replica", func() {
				podKey := types.NamespacedName{Namespace: ns, Name: cr.StatefulSetNameByReplicaID(rejoined) + "-0"}
				Eventually(func(g Gomega) {
					var pod corev1.Pod
					g.Expect(k8sClient.Get(ctx, podKey, &pod)).To(Succeed())
					g.Expect(ctrl.PodConditionTrue(&pod, v1.ReplicaInitializedCondition)).To(BeTrue())
				}, 5*time.Minute).WithPolling(pollingInterval).Should(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 3*time.Minute)

			By("verifying the rejoined replica content", func() {
				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				Expect(chClient.ExecReplica(ctx, rejoined, "SYSTEM SYNC REPLICA default.scale_test")).To(Succeed())

				var rows uint64
				Expect(chClient.QueryRowReplica(ctx, rejoined, "SELECT count() FROM default.scale_test", &rows)).To(Succeed())
				Expect(rows).To(Equal(uint64(1500)))

				// The rejoined replica still holds dropped_db locally; it must not be restored or copied back.
				Consistently(func(g Gomega) {
					for id := range cr.ReplicaIDs() {
						var tables, dbs uint64

						query := "SELECT count() FROM system.tables WHERE database = 'default' AND name = 'dropped_table'"
						g.Expect(chClient.QueryRowReplica(ctx, id, query, &tables)).To(Succeed())
						g.Expect(tables).To(BeZero(), "replica %s", id)

						query = "SELECT count() FROM system.databases WHERE name = 'dropped_db'"
						g.Expect(chClient.QueryRowReplica(ctx, id, query, &dbs)).To(Succeed())

						if !keepDisk || id != rejoined {
							g.Expect(dbs).To(BeZero(), "replica %s", id)
						} else {
							g.Expect(dbs).ToNot(BeZero(), "replica %s", id)
						}
					}
				}).WithTimeout(20 * time.Second).WithPolling(pollingInterval).Should(Succeed())
			})
		},
			Entry("without data on disk", false),
			Entry("with data on disk", true),
		)

		It("should support named collections in Keeper with encryption", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("named-colls-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
				},
			}

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, time.Minute)

			By("verifying named collections secret key exists")

			var secret corev1.Secret
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Namespace: cr.Namespace,
				Name:      cr.SecretName(),
			}, &secret)).To(Succeed())
			Expect(secret.Data).To(HaveKey(chctrl.SecretKeyNamedCollectionsKey))
			Expect(secret.Data[chctrl.SecretKeyNamedCollectionsKey]).NotTo(BeEmpty())

			By("verifying named collections config exists")

			var configMap corev1.ConfigMap

			cfgName := cr.ConfigMapNameByReplicaID(v1.ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(k8sClient.Get(ctx, types.NamespacedName{Namespace: cr.Namespace, Name: cfgName}, &configMap)).To(Succeed())

			ncConfigKey := controllerutil.PathToName(
				path.Join(chctrl.ConfigPath, chctrl.ConfigDPath, "00-named-collections.yaml"),
			)
			Expect(configMap.Data).To(HaveKey(ncConfigKey))
			Expect(configMap.Data[ncConfigKey]).NotTo(BeEmpty())

			By("connecting to cluster")

			chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
			Expect(err).NotTo(HaveOccurred())

			defer chClient.Close()

			By("creating named collection")
			Expect(chClient.Exec(ctx, "CREATE NAMED COLLECTION e2e_test_named_coll AS test_key = 'test_value'")).To(Succeed())

			By("verifying named collection exists")

			var name string

			query := "SELECT name FROM system.named_collections WHERE name = 'e2e_test_named_coll'"
			Expect(chClient.QueryRow(ctx, query, &name)).To(Succeed())
			Expect(name).To(Equal("e2e_test_named_coll"))
		})

		It("should use external secret instead of creating a managed one", func(ctx context.Context) {
			secretName := fmt.Sprintf("ext-secret-%d", rand.Uint32()) //nolint:gosec

			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: ns,
					Name:      fmt.Sprintf("ext-secret-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(1)),
					ContainerTemplate:   v1.ContainerTemplateSpec{Image: v1.ContainerImage{Tag: BaseVersion}},
					DataVolumeClaimSpec: &defaultStorage,
					KeeperClusterRef:    &v1.KeeperClusterReference{Name: keeper.Name},
					ExternalSecret: &v1.ExternalSecret{
						Name:   secretName,
						Policy: v1.ExternalSecretPolicyObserve,
					},
				},
			}

			By("creating cluster CR referencing a not-yet-existing external secret")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})

			By("verifying ExternalSecretValid=False while secret is absent")
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				cond := meta.FindStatusCondition(cr.Status.Conditions, v1.ClickHouseConditionTypeExternalSecretValid)
				g.Expect(cond).NotTo(BeNil())
				g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(cond.Reason).To(Equal(v1.ClickHouseConditionReasonExternalSecretNotFound))
				g.Expect(cond.Message).To(ContainSubstring("not found"))
			}).WithPolling(pollingInterval).WithTimeout(30 * time.Second).Should(Succeed())

			By("verifying operator did not create a managed secret")

			var secretList corev1.SecretList
			Expect(k8sClient.List(ctx, &secretList, client.InNamespace(ns),
				controllerutil.AppRequirements(ns, cr.SpecificName()))).To(Succeed())
			Expect(secretList.Items).To(BeEmpty())

			By("creating external secret with all required keys")

			password := "e2e-test-password"
			extSecret := corev1.Secret{
				Namespace: ns,
				Name:      secretName,
				Data: map[string][]byte{
					chctrl.SecretKeyInterserverPassword: []byte(password),
					chctrl.SecretKeyManagementPassword:  []byte(password),
					chctrl.SecretKeyKeeperIdentity:      []byte("clickhouse:" + password),
					chctrl.SecretKeyClusterSecret:       []byte(password),
					chctrl.SecretKeyNamedCollectionsKey: []byte("0123456789abcdef0123456789abcdef"),
				},
			}
			Expect(k8sClient.Create(ctx, &extSecret)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &extSecret)).To(Succeed())
			})

			By("waiting for cluster to become ready")
			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, new(0))

			By("verifying ExternalSecretValid=True")
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
			cond := meta.FindStatusCondition(cr.Status.Conditions, v1.ClickHouseConditionTypeExternalSecretValid)
			Expect(cond).NotTo(BeNil())
			Expect(cond.Status).To(Equal(metav1.ConditionTrue))

			By("verifying operator still has not created a managed secret")
			Expect(k8sClient.List(ctx, &secretList, client.InNamespace(ns),
				controllerutil.AppRequirements(ns, cr.SpecificName()))).To(Succeed())
			Expect(secretList.Items).To(BeEmpty())
		})

		It("should replicate through a Keeper ensemble set as externalKeeper", func(ctx context.Context) {
			nodes := make([]v1.ExternalKeeperNode, 0, keeper.Replicas())
			for _, host := range keeper.Hostnames() {
				nodes = append(nodes, v1.ExternalKeeperNode{Host: host, Port: keeperctrl.PortNative})
			}

			cr := v1.ClickHouseCluster{
				Namespace: ns,
				Name:      keeper.Name + "-external",
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(2)),
					ContainerTemplate:   v1.ContainerTemplateSpec{Image: v1.ContainerImage{Tag: BaseVersion}},
					DataVolumeClaimSpec: &defaultStorage,
					ExternalKeeper:      &v1.ExternalKeeperSpec{Nodes: nodes},
				},
			}

			By("creating cluster CR")
			Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, &cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cr, new(0))
		})

		It("should reload config without pod restart when possible", func(ctx context.Context) {
			cr := v1.ClickHouseCluster{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: testutil.EnsureTestNamespace(ctx, env),
					Name:      fmt.Sprintf("test-%d", rand.Uint32()), //nolint:gosec
				},
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					ContainerTemplate: v1.ContainerTemplateSpec{
						Image: v1.ContainerImage{Tag: BaseVersion},
					},
					KeeperClusterRef: &v1.KeeperClusterReference{Name: keeper.Name},
					Settings: v1.ClickHouseSettings{
						ExtraUsersConfig: runtime.RawExtension{Raw: []byte("{}")},
					},
				},
			}
			password := controllerutil.GeneratePassword()
			checks := 0

			By("creating cluster CR", func() {
				Expect(k8sClient.Create(ctx, &cr)).To(Succeed())
				DeferCleanup(func(ctx context.Context) {
					Expect(k8sClient.Delete(ctx, &cr)).To(Succeed())
				})
				env.WaitClickHouseUpdatedAndReady(ctx, &cr, time.Minute)
				env.ClickHouseRWChecks(ctx, &cr, &checks)
			})

			uidBefore := podUIDsByName(ctx, &cr)
			Expect(uidBefore).NotTo(BeEmpty())

			By("updating ExtraUsersConfig with a new user", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())

				cr.Spec.Settings.ExtraUsersConfig.Raw = []byte(fmt.Sprintf(`{"users": {"e2e_test_user": {
					"password_sha256_hex": "%s",
					"grants": {"query": ["GRANT ALL ON *.* WITH GRANT OPTION"]}}}}`,
					controllerutil.Sha256Hash([]byte(password)),
				))
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

				env.WaitClickHouseUpdatedAndReady(ctx, &cr, time.Minute*2)

				Expect(podUIDsByName(ctx, &cr)).To(Equal(uidBefore), "pod was restarted (UID changed)")
				env.ClickHouseRWChecks(ctx, &cr, &checks)

				env.ClickHouseRWChecks(ctx, &cr, &checks, clickhouse.Auth{
					Username: "e2e_test_user",
					Password: password,
				})
			})

			By("scaling to 2 replicas (reload-safe)", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				*cr.Spec.Replicas = 2
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

				env.WaitClickHouseUpdatedAndReady(ctx, &cr, time.Minute*2)
				env.ClickHouseRWChecks(ctx, &cr, &checks)
				uidAfter := podUIDsByName(ctx, &cr)

				for pod, uid := range uidBefore {
					Expect(uidAfter[pod]).To(Equal(uid), "pod %s was restarted (UID changed)", pod)
				}

				chClient, err := testutil.NewClickHouseClient(ctx, podDialer, &cr)
				Expect(err).NotTo(HaveOccurred())

				defer chClient.Close()

				var replicas int64
				Expect(chClient.QueryRowReplica(ctx, v1.ClickHouseReplicaID{},
					`SELECT COUNT(*)::Int64 FROM system.clusters WHERE cluster='default' AND internal_replication=1`,
					&replicas,
				)).To(Succeed())
				Expect(replicas).To(Equal(int64(2)))
			})

			By("verifying that corrupted config is not propagated to every replica", func() {
				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())
				cr.Spec.Settings.ExtraUsersConfig.Raw = []byte(`{"users": {"e2e_test_user": {}}}`)
				Expect(k8sClient.Update(ctx, &cr)).To(Succeed())

				Eventually(func(g Gomega) {
					var cluster v1.ClickHouseCluster
					g.Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cluster)).To(Succeed())
					cond := meta.FindStatusCondition(cluster.Status.Conditions, v1.ConditionTypeConfigurationInSync)
					g.Expect(cond).ToNot(BeNil())
					g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
					g.Expect(cond.Reason).To(Equal(v1.ConditionReasonConfigReloadFailed))
				}).WithTimeout(time.Minute * 2).WithPolling(pollingInterval).To(Succeed())

				Expect(k8sClient.Get(ctx, cr.NamespacedName(), &cr)).To(Succeed())

				var cfg corev1.ConfigMap

				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Namespace: cr.Namespace,
					Name:      cr.ConfigMapNameByReplicaID(v1.ClickHouseReplicaID{ShardID: 0, Index: 0}),
				}, &cfg)).To(Succeed())
				Expect(cfg.Annotations[controllerutil.AnnotationConfigHash]).
					Should(Not(Equal(cr.Status.ConfigurationRevision)), "replica 0 should not be updated")

				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Namespace: cr.Namespace,
					Name:      cr.ConfigMapNameByReplicaID(v1.ClickHouseReplicaID{ShardID: 0, Index: 1}),
				}, &cfg)).To(Succeed())
				Expect(cfg.Annotations[controllerutil.AnnotationConfigHash]).
					Should(Equal(cr.Status.ConfigurationRevision), "replica 1 should be updated")
			})
		})
	})

	It("is handling TLS settings correctly", func(ctx context.Context) {
		var (
			suffix         = rand.Uint32() //nolint:gosec
			issuer         = fmt.Sprintf("issuer-%d", suffix)
			keeperCertName = fmt.Sprintf("keeper-cert-%d", suffix)
			chCertName     = fmt.Sprintf("ch-cert-%d", suffix)
		)

		ns := testutil.EnsureTestNamespace(ctx, env)
		testutil.SetupCA(ctx, k8sClient, ns, suffix)

		keeperCR := &v1.KeeperCluster{
			Namespace: ns,
			Name:      fmt.Sprintf("keeper-%d", suffix),
			Spec: v1.KeeperClusterSpec{
				Replicas: new(int32(1)),
				ContainerTemplate: v1.ContainerTemplateSpec{
					Image: v1.ContainerImage{
						Tag: BaseVersion,
					},
				},
				DataVolumeClaimSpec: &defaultStorage,
				Settings: v1.KeeperSettings{
					TLS: v1.ClusterTLSSpec{
						Enabled:  true,
						Required: true,
						ServerCertSecret: &corev1.LocalObjectReference{
							Name: keeperCertName,
						},
					},
				},
			},
		}
		keeperCert := &certv1.Certificate{
			Namespace: ns,
			Name:      fmt.Sprintf("keeper-cert-%d", suffix),
			Spec: certv1.CertificateSpec{
				IssuerRef: mcertv1.IssuerReference{
					Name: issuer,
					Kind: "Issuer",
				},
				SecretName: keeperCertName,
				DNSNames: []string{
					fmt.Sprintf("*.%s.%s.svc", keeperCR.HeadlessServiceName(), keeperCR.Namespace),
					fmt.Sprintf("*.%s.%s.svc.cluster.local", keeperCR.HeadlessServiceName(), keeperCR.Namespace),
				},
			},
		}
		baseCr := &v1.ClickHouseCluster{
			Namespace: ns,
			Name:      fmt.Sprintf("clickhouse-%d", suffix),
			Spec: v1.ClickHouseClusterSpec{
				Replicas: new(int32(2)),
				KeeperClusterRef: &v1.KeeperClusterReference{
					Name: keeperCR.Name,
				},
				ContainerTemplate: v1.ContainerTemplateSpec{
					Image: v1.ContainerImage{
						Tag: BaseVersion,
					},
				},
				DataVolumeClaimSpec: &defaultStorage,
				Settings: v1.ClickHouseSettings{
					TLS: v1.ClusterTLSSpec{
						Enabled:  true,
						Required: true,
						ServerCertSecret: &corev1.LocalObjectReference{
							Name: chCertName,
						},
						CABundle: &v1.CABundleSelector{
							Name: chCertName,
							Key:  "ca.crt",
						},
					},
				},
			},
		}
		chCert := &certv1.Certificate{
			Namespace: ns,
			Name:      fmt.Sprintf("ch-cert-%d", suffix),
			Spec: certv1.CertificateSpec{
				IssuerRef: mcertv1.IssuerReference{
					Name: issuer,
					Kind: "Issuer",
				},
				SecretName: chCertName,
				DNSNames: []string{
					fmt.Sprintf("*.%s.%s.svc", baseCr.HeadlessServiceName(), baseCr.Namespace),
					fmt.Sprintf("*.%s.%s.svc.cluster.local", baseCr.HeadlessServiceName(), baseCr.Namespace),
				},
			},
		}

		By("issuing certificates", func() {
			Expect(k8sClient.Create(ctx, keeperCert)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, keeperCert)).To(Succeed())
			})

			Expect(k8sClient.Create(ctx, chCert)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, chCert)).To(Succeed())
			})
		})

		By("creating keeper", func() {
			Expect(k8sClient.Create(ctx, keeperCR)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, keeperCR)).To(Succeed())
			})
			env.WaitKeeperUpdatedAndReady(ctx, keeperCR, 2*time.Minute)
		})

		cr := baseCr.DeepCopy()
		checks := 0

		By("checking server cert ca bundle is used to connect to the keeper", func() {
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, cr)).To(Succeed())
			})

			env.WaitClickHouseUpdatedAndReady(ctx, cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, cr, &checks)
		})

		By("checking custom ca bundle is used to connect to the keeper", func() {
			Expect(k8sClient.Get(ctx, cr.NamespacedName(), cr)).To(Succeed())
			cr.Spec.Settings.TLS = v1.ClusterTLSSpec{
				CABundle: &v1.CABundleSelector{
					Name: keeperCertName,
					Key:  "ca.crt",
				},
			}
			Expect(k8sClient.Update(ctx, cr)).To(Succeed())

			env.WaitClickHouseUpdatedAndReady(ctx, cr, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, cr, &checks)
		})
	})

	It("should set default affinity settings", func(ctx context.Context) {
		var (
			ns          = testutil.EnsureTestNamespace(ctx, env)
			nodeToZone  = map[string]string{}
			keeperName  = fmt.Sprintf("test-%d", rand.Uint32()) //nolint:gosec
			keeperZones = map[string]struct{}{}
			nodes       corev1.NodeList
			pods        corev1.PodList
		)

		By("ensuring that cluster has at least 3 nodes in different zones")

		Expect(k8sClient.List(ctx, &nodes)).To(Succeed())
		Expect(len(nodes.Items)).To(BeNumerically(">=", 3), "Too few nodes in the cluster to test affinity")

		zones := map[string]struct{}{}
		for _, node := range nodes.Items {
			if zone, ok := node.Labels["topology.kubernetes.io/zone"]; ok {
				zones[zone] = struct{}{}
				nodeToZone[node.Name] = zone
			} else {
				GinkgoWriter.Printf("Node %s has no zone label\n", node.Name)
			}
		}

		Expect(len(zones)).To(BeNumerically(">=", 3), "Too few zones in the cluster to test affinity")

		By("creating Keeper with affinity settings")

		keeper := v1.KeeperCluster{
			Namespace: ns,
			Name:      keeperName,
			Spec: v1.KeeperClusterSpec{
				Replicas:            new(int32(3)),
				DataVolumeClaimSpec: &defaultStorage,
				ContainerTemplate: v1.ContainerTemplateSpec{
					Image: v1.ContainerImage{Tag: BaseVersion},
				},
				PodTemplate: v1.PodTemplateSpec{
					TopologyZoneKey: new("topology.kubernetes.io/zone"),
					NodeHostnameKey: new("kubernetes.io/hostname"),
				},
			},
		}

		Expect(k8sClient.Create(ctx, &keeper)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(k8sClient.Delete(ctx, &keeper)).To(Succeed())
		})
		env.WaitKeeperUpdatedAndReady(ctx, &keeper, 2*time.Minute)

		By("checking keeper pod affinity")

		Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{controllerutil.LabelAppKey: keeper.SpecificName()})).To(Succeed())
		Expect(pods.Items).To(HaveLen(int(keeper.Replicas())))

		for _, pod := range pods.Items {
			zone, ok := nodeToZone[pod.Spec.NodeName]
			Expect(ok).To(BeTrue(), "Keeper pod %s on node %s without zone label", pod.Name, pod.Spec.NodeName)

			keeperZones[zone] = struct{}{}
			affinity := pod.Spec.Affinity
			Expect(affinity.PodAntiAffinity).NotTo(BeNil())
			Expect(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).NotTo(BeEmpty())
			Expect(pod.Spec.TopologySpreadConstraints).NotTo(BeEmpty())
		}

		By("creating ClickHouse with affinity settings")

		cluster := v1.ClickHouseCluster{
			Namespace: ns,
			Name:      keeperName,
			Spec: v1.ClickHouseClusterSpec{
				Replicas:            new(int32(3)),
				DataVolumeClaimSpec: &defaultStorage,
				KeeperClusterRef: &v1.KeeperClusterReference{
					Name: keeperName,
				},
				ContainerTemplate: v1.ContainerTemplateSpec{
					Image: v1.ContainerImage{Tag: BaseVersion},
				},
				PodTemplate: v1.PodTemplateSpec{
					TopologyZoneKey: new("topology.kubernetes.io/zone"),
					NodeHostnameKey: new("kubernetes.io/hostname"),
				},
			},
		}

		Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			Expect(k8sClient.Delete(ctx, &cluster)).To(Succeed())
		})
		env.WaitClickHouseUpdatedAndReady(ctx, &cluster, 2*time.Minute)

		By("checking clickhouse pod affinity")

		Expect(k8sClient.List(ctx, &pods, client.InNamespace(ns),
			client.MatchingLabels{controllerutil.LabelAppKey: cluster.SpecificName()})).To(Succeed())
		Expect(pods.Items).To(HaveLen(int(cluster.Replicas())))

		zones = map[string]struct{}{}
		for _, pod := range pods.Items {
			zone, ok := nodeToZone[pod.Spec.NodeName]
			Expect(ok).To(BeTrue(), "ClickHouse pod %s on node %s without zone label", pod.Name, pod.Spec.NodeName)

			zones[zone] = struct{}{}
			affinity := pod.Spec.Affinity
			Expect(affinity.PodAffinity).NotTo(BeNil())
			Expect(affinity.PodAffinity.PreferredDuringSchedulingIgnoredDuringExecution).NotTo(BeEmpty())
			Expect(affinity.PodAntiAffinity).NotTo(BeNil())
			Expect(affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).NotTo(BeEmpty())
			Expect(pod.Spec.TopologySpreadConstraints).NotTo(BeEmpty())
			Expect(keeperZones).To(HaveKey(zone), "ClickHouse pod %s in zone %s without keeper", pod.Name, zone)
		}
	})

	It("should manage the cluster NetworkPolicies", func(ctx context.Context) {
		var (
			ns   = testutil.EnsureTestNamespace(ctx, env)
			name = fmt.Sprintf("np-test-%d", rand.Uint32()) //nolint:gosec
		)

		By("denying all ingress in the test namespace by default", func() {
			denyAll := &networkingv1.NetworkPolicy{
				Namespace: ns, Name: "default-deny-ingress",
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				},
			}
			Expect(k8sClient.Create(ctx, denyAll)).To(Succeed())
		})

		keeper := v1.KeeperCluster{
			Namespace: ns,
			Name:      name,
			Spec: v1.KeeperClusterSpec{
				Replicas:            new(int32(3)),
				DataVolumeClaimSpec: &defaultStorage,
				ContainerTemplate:   v1.ContainerTemplateSpec{Image: v1.ContainerImage{Tag: BaseVersion}},
				NetworkPolicy:       &v1.KeeperNetworkPolicySpec{Policy: v1.NetworkPolicyEnabled},
			},
		}
		cluster := v1.ClickHouseCluster{
			Namespace: ns,
			Name:      name,
			Spec: v1.ClickHouseClusterSpec{
				Replicas:            new(int32(2)),
				DataVolumeClaimSpec: &defaultStorage,
				KeeperClusterRef: &v1.KeeperClusterReference{
					Name: name,
				},
				ContainerTemplate: v1.ContainerTemplateSpec{Image: v1.ContainerImage{Tag: BaseVersion}},
				NetworkPolicy:     &v1.ClickHouseNetworkPolicySpec{Policy: v1.NetworkPolicyEnabled},
			},
		}

		npKey := types.NamespacedName{Namespace: ns, Name: cluster.SpecificName()}
		keeperNpKey := types.NamespacedName{Namespace: ns, Name: keeper.SpecificName()}

		By("creating keeper cluster with enabled NetworkPolicies", func() {
			Expect(k8sClient.Create(ctx, &keeper)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &keeper)).To(Succeed())
			})
			env.WaitKeeperUpdatedAndReady(ctx, &keeper, 2*time.Minute)
		})

		By("creating ClickHouse cluster with NetworkPolicies", func() {
			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			DeferCleanup(func(ctx context.Context) {
				Expect(k8sClient.Delete(ctx, &cluster)).To(Succeed())
			})
			env.WaitClickHouseUpdatedAndReady(ctx, &cluster, 2*time.Minute)
			env.ClickHouseRWChecks(ctx, &cluster, new(0))
		})

		By("allowing client traffic with a user-defined policy", func() {
			nativePort := intstr.FromInt32(9000)
			allowClients := &networkingv1.NetworkPolicy{
				Namespace: ns, Name: "allow-clients",
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{
						MatchLabels: map[string]string{controllerutil.LabelAppKey: cluster.SpecificName()},
					},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
					Ingress: []networkingv1.NetworkPolicyIngressRule{{
						From: []networkingv1.NetworkPolicyPeer{{
							PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"role": "allowed"}},
						}},
						Ports: []networkingv1.NetworkPolicyPort{{Protocol: new(corev1.ProtocolTCP), Port: &nativePort}},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, allowClients)).To(Succeed())
		})

		By("operator creates the NetworkPolicy with the expected shape")
		Eventually(func(g Gomega) {
			var np networkingv1.NetworkPolicy
			g.Expect(k8sClient.Get(ctx, npKey, &np)).To(Succeed())
			g.Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(controllerutil.LabelAppKey, cluster.SpecificName()))
			g.Expect(np.Spec.PolicyTypes).To(Equal([]networkingv1.PolicyType{networkingv1.PolicyTypeIngress}))
			g.Expect(np.Spec.Ingress).To(HaveLen(2)) // replicas + operator
			g.Expect(np.OwnerReferences).To(HaveLen(1))
			g.Expect(np.OwnerReferences[0].Name).To(Equal(cluster.Name))
		}).WithTimeout(2 * time.Minute).WithPolling(pollingInterval).Should(Succeed())

		By("operator admits the referencing cluster in the Keeper NetworkPolicy")
		Eventually(func(g Gomega) {
			var np networkingv1.NetworkPolicy
			g.Expect(k8sClient.Get(ctx, keeperNpKey, &np)).To(Succeed())
			g.Expect(np.Spec.PodSelector.MatchLabels).To(HaveKeyWithValue(controllerutil.LabelAppKey, keeper.SpecificName()))
			g.Expect(np.Spec.Ingress).To(HaveLen(2)) // replicas + clients
			g.Expect(np.OwnerReferences).To(HaveLen(1))
			g.Expect(np.OwnerReferences[0].Name).To(Equal(keeper.Name))

			clients := np.Spec.Ingress[1].From
			g.Expect(clients).To(HaveLen(2)) // operator + referencing cluster
			g.Expect(clients[1].PodSelector.MatchLabels).To(HaveKeyWithValue(controllerutil.LabelAppKey, cluster.SpecificName()))
		}).WithTimeout(time.Minute).WithPolling(pollingInterval).Should(Succeed())

		// Probes wearing the cluster pod labels match the managed policies' internal peers exactly.
		clickhousePodLabels := map[string]string{
			controllerutil.LabelAppKey:  cluster.SpecificName(),
			controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue,
		}
		keeperPodLabels := map[string]string{
			controllerutil.LabelAppKey:  keeper.SpecificName(),
			controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
		}

		replicaHost := cluster.HostnameByID(v1.ClickHouseReplicaID{})
		replicaInternalHost := cluster.InternalHostnameByID(v1.ClickHouseReplicaID{})
		keeperHost := keeper.HostnameByID(0)

		connectivityChecks := []struct {
			name   string
			target string
			port   int
			labels map[string]string
		}{
			{name: "a client matching the user-defined policy can reach the native port", target: replicaHost, port: 9000,
				labels: map[string]string{"role": "allowed"}},
			{name: "replica can reach the interserver port", target: replicaInternalHost, port: 9009,
				labels: clickhousePodLabels},
			{name: "keeper replica can reach the raft port", target: keeperHost, port: 9234, labels: keeperPodLabels},
			{name: "clickhouse can reach the keeper client port", target: keeperHost, port: 2181, labels: clickhousePodLabels},
		}

		for i, tc := range connectivityChecks {
			By("allowed: " + tc.name)

			probe := env.RunConnectivityProbe(ctx, ns, fmt.Sprintf("probe-%d", i), tc.target, tc.port, tc.labels)
			Eventually(env.ProbePhase(ctx, probe)).WithTimeout(time.Minute).WithPolling(pollingInterval).
				Should(Equal(corev1.PodSucceeded))
		}

		By("disabling cluster networkPolicy removes its policy")
		Expect(k8sClient.Get(ctx, cluster.NamespacedName(), &cluster)).To(Succeed())
		cluster.Spec.NetworkPolicy.Policy = v1.NetworkPolicyDisabled
		Expect(k8sClient.Update(ctx, &cluster)).To(Succeed())

		Eventually(func() bool {
			var np networkingv1.NetworkPolicy
			return k8serrors.IsNotFound(k8sClient.Get(ctx, npKey, &np))
		}).WithTimeout(time.Minute).WithPolling(pollingInterval).Should(BeTrue())
		Expect(k8sClient.Get(ctx, keeperNpKey, &networkingv1.NetworkPolicy{})).To(Succeed())

		By("disabling keeper networkPolicy removes its object")
		Expect(k8sClient.Get(ctx, keeper.NamespacedName(), &keeper)).To(Succeed())
		keeper.Spec.NetworkPolicy.Policy = v1.NetworkPolicyDisabled
		Expect(k8sClient.Update(ctx, &keeper)).To(Succeed())

		Eventually(func() bool {
			var np networkingv1.NetworkPolicy
			return k8serrors.IsNotFound(k8sClient.Get(ctx, keeperNpKey, &np))
		}).WithTimeout(time.Minute).WithPolling(pollingInterval).Should(BeTrue())
	})
})

func podUIDsByName(ctx context.Context, cr *v1.ClickHouseCluster) map[string]types.UID {
	GinkgoHelper()

	var pods corev1.PodList
	Expect(k8sClient.List(ctx, &pods, client.InNamespace(cr.Namespace),
		client.MatchingLabels{controllerutil.LabelAppKey: cr.SpecificName()})).To(Succeed())

	out := make(map[string]types.UID, len(pods.Items))
	for _, p := range pods.Items {
		out[p.Name] = p.UID
	}

	return out
}
