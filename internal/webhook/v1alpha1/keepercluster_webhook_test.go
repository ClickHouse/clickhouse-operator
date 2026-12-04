package v1alpha1

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	chv1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
)

var _ = Describe("KeeperCluster Webhook", func() {
	Context("When creating KeeperCluster under Defaulting Webhook", func() {
		It("Should fill in the default value if a required field is empty", func(ctx context.Context) {
			By("Setting the default value")

			keeperCluster := &chv1.KeeperCluster{
				Namespace: "default",
				Name:      "test-keeper-default",
				Spec:      chv1.KeeperClusterSpec{},
			}
			Expect(k8sClient.Create(ctx, keeperCluster)).Should(Succeed())
			deferCleanup(keeperCluster)
			Expect(k8sClient.Get(ctx, keeperCluster.NamespacedName(), keeperCluster)).Should(Succeed())

			Expect(keeperCluster.Spec.ContainerTemplate.Image.Repository).Should(Equal(chv1.DefaultKeeperContainerRepository))
			Expect(keeperCluster.Spec.ContainerTemplate.Resources.Limits).Should(Equal(corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(chv1.DefaultKeeperCPULimit),
				corev1.ResourceMemory: resource.MustParse(chv1.DefaultKeeperMemoryLimit),
			}))
		})

		It("Should set default access modes if data volume enabled", func(ctx context.Context) {
			keeperCluster := &chv1.KeeperCluster{
				Namespace: "default",
				Name:      "test-default",
				Spec: chv1.KeeperClusterSpec{
					DataVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					},
					},
				},
			}
			Expect(k8sClient.Create(ctx, keeperCluster)).Should(Succeed())
			deferCleanup(keeperCluster)
			Expect(k8sClient.Get(ctx, keeperCluster.NamespacedName(), keeperCluster)).Should(Succeed())

			Expect(keeperCluster.Spec.DataVolumeClaimSpec.AccessModes).To(ContainElement(chv1.DefaultAccessMode))
		})
	})

	Context("When creating KeeperCluster under Validating Webhook", func() {
		var meta metav1.ObjectMeta

		BeforeEach(func() {
			meta = metav1.ObjectMeta{
				Namespace: "default",
				Name:      "test-keeper-validate",
			}
		})

		It("Should check TLS enabled if required", func(ctx context.Context) {
			By("Rejecting wrong settings")

			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Settings: chv1.KeeperSettings{
						TLS: chv1.ClusterTLSSpec{
							Enabled:  false,
							Required: true,
						},
					},
				},
			}

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("TLS cannot be required"))
		})

		It("Should check certificate passed if TLS enabled", func(ctx context.Context) {
			By("Rejecting wrong settings")

			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Settings: chv1.KeeperSettings{
						TLS: chv1.ClusterTLSSpec{
							Enabled: true,
						},
					},
				},
			}

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("serverCertSecret must be specified"))
		})

		It("Should check that all volumes from volume mounts are exists", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					ContainerTemplate: chv1.ContainerTemplateSpec{
						VolumeMounts: []corev1.VolumeMount{{
							Name: "non-existing-volume",
						}},
					},
				},
			}

			By("Rejecting cr with non existing volume")

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("the volume mount 'non-existing-volume' is invalid because the volume is not defined"))

			cluster.Spec.ContainerTemplate.VolumeMounts = nil
			cluster.Spec.PodTemplate.Volumes = []corev1.Volume{{
				Name: "clickhouse-keeper-config-volume",
			}}
			err = k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("reserved and cannot be used"))
		})

		It("Should reject cluster with custom volume mounted at data path when DataVolumeClaimSpec is defined", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					DataVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("1Gi"),
							},
						},
					},
					PodTemplate: chv1.PodTemplateSpec{
						Volumes: []corev1.Volume{{
							Name:     "custom-data",
							EmptyDir: &corev1.EmptyDirVolumeSource{},
						}},
					},
					ContainerTemplate: chv1.ContainerTemplateSpec{
						VolumeMounts: []corev1.VolumeMount{{
							Name:      "custom-data",
							MountPath: "/var/lib/clickhouse",
						}},
					},
				},
			}

			By("Rejecting cr with data volume mount collision")

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot mount a custom volume at the data path"))
		})

		It("Should warn when no volume is mounted at data path without DataVolumeClaimSpec", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec:       chv1.KeeperClusterSpec{},
			}

			By("Creating diskless cluster with warning")
			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)

			By("Verifying warning about data loss")
			Expect(warnings).To(ContainElement(ContainSubstring("no volume is mounted at the data path")))
		})

		It("Should check that data volume cannot be added after creation", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec:       chv1.KeeperClusterSpec{},
			}
			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)

			cluster.Spec.DataVolumeClaimSpec = &corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("1Gi"),
				},
			}}

			By("Rejecting cr with added data volume")

			err := k8sClient.Update(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be added"))
		})

		It("Should check that data volume cannot be removed after creation", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					DataVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceStorage: resource.MustParse("1Gi"),
						},
					}},
				},
			}
			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)
			cluster.Spec.DataVolumeClaimSpec = nil

			By("Rejecting cr with added data volume")

			err := k8sClient.Update(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("cannot be removed"))
		})

		It("Should reject invalid PodDisruptionBudged", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					PodDisruptionBudget: &chv1.PodDisruptionBudgetSpec{
						Policy:         chv1.PDBPolicyEnabled,
						MinAvailable:   new(intstr.FromInt32(1)),
						MaxUnavailable: new(intstr.FromInt32(1)),
					},
				},
			}

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("only one of"))
		})

		It("Should reject even replicas when externalPeers is empty", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Replicas: new(int32(2)),
				},
			}

			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must be odd"))
		})

		It("Should accept even replicas with externalPeers and default peer Raft port", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Replicas:        new(int32(2)),
					ReplicaIDOffset: 3,
					ClusterDomain:   "k8s.dc2",
					ExternalPeers: []chv1.ExternalKeeperPeer{
						{ID: 0, Host: "keeper-0.dc1"},
						{ID: 1, Host: "keeper-1.dc1", Port: 9234, ClientPort: 2181},
						{ID: 2, Host: "keeper-2.dc1"},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)
			Expect(k8sClient.Get(ctx, cluster.NamespacedName(), &cluster)).To(Succeed())
			Expect(cluster.Spec.ExternalPeers[0].Port).To(BeEquivalentTo(9234))
		})

		It("Should warn when total multi-cluster Keeper ensemble size is even", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Replicas:        new(int32(2)),
					ReplicaIDOffset: 2,
					ExternalPeers: []chv1.ExternalKeeperPeer{
						{ID: 0, Host: "keeper-0.dc1"},
						{ID: 1, Host: "keeper-1.dc1"},
					},
				},
			}

			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)
			Expect(warnings).To(ContainElement(ContainSubstring("total Keeper ensemble size")))
		})

		It("Should reject externalPeers colliding with local replica IDs or repeating ids/endpoints", func(ctx context.Context) {
			By("rejecting collision with local replica range")

			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Replicas:        new(int32(3)),
					ReplicaIDOffset: 3,
					ExternalPeers: []chv1.ExternalKeeperPeer{
						{ID: 4, Host: "keeper-4.dc1"},
					},
				},
			}
			err := k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("collide"))

			By("rejecting duplicate peer IDs")

			cluster.Spec.ExternalPeers = []chv1.ExternalKeeperPeer{
				{ID: 0, Host: "keeper-0.dc1"},
				{ID: 0, Host: "keeper-1.dc1"},
			}
			err = k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("externalPeers must not repeat the same id"))

			By("rejecting duplicate peer host and port")

			cluster.Spec.ExternalPeers = []chv1.ExternalKeeperPeer{
				{ID: 0, Host: "keeper-0.dc1", Port: 9234},
				{ID: 1, Host: "KEEPER-0.dc1"},
			}
			err = k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("externalPeers must not repeat the same host and port"))

			By("rejecting total ensemble size above 15")

			cluster.Spec.Replicas = new(int32(14))
			cluster.Spec.ReplicaIDOffset = 2
			cluster.Spec.ExternalPeers = []chv1.ExternalKeeperPeer{
				{ID: 0, Host: "keeper-0.dc1"},
				{ID: 1, Host: "keeper-1.dc1"},
			}
			err = k8sClient.Create(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("must not exceed 15"))
		})

		It("Should reject changing replicaIDOffset after creation", func(ctx context.Context) {
			cluster := chv1.KeeperCluster{
				ObjectMeta: meta,
				Spec: chv1.KeeperClusterSpec{
					Replicas:        new(int32(1)),
					ReplicaIDOffset: 3,
				},
			}
			Expect(k8sClient.Create(ctx, &cluster)).To(Succeed())
			deferCleanup(&cluster)

			cluster.Spec.ReplicaIDOffset = 6
			err := k8sClient.Update(ctx, &cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("replicaIDOffset is immutable"))
		})
	})
})
