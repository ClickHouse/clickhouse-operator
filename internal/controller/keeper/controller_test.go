package keeper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controller/testutil"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	webhookv1 "github.com/ClickHouse/clickhouse-operator/internal/webhook/v1alpha1"
)

func TestControllers(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Keeper Controller Suite")
}

var _ = AfterSuite(testutil.AssertNoLeakedGoroutines)

var _ = When("reconciling standalone KeeperCluster resource", Ordered, func() {
	var (
		suite        testutil.TestSuit
		recorder     *events.FakeRecorder
		controller   *ClusterController
		services     corev1.ServiceList
		pdbs         policyv1.PodDisruptionBudgetList
		configs      corev1.ConfigMapList
		statefulsets appsv1.StatefulSetList
		cr           *v1.KeeperCluster
	)

	BeforeAll(func() {
		cr = &v1.KeeperCluster{
			Name:      "standalone",
			Namespace: "default",
			Spec: v1.KeeperClusterSpec{
				Replicas: new(int32(1)),
				Labels: map[string]string{
					"test-label": "test-val",
				},
				Annotations: map[string]string{
					"test-annotation": "test-val",
				},
			},
		}

		suite = testutil.SetupEnvironment(v1.AddToScheme)
		recorder = events.NewFakeRecorder(128)
		controller = &ClusterController{
			Client:   suite.Client,
			Scheme:   scheme.Scheme,
			Logger:   suite.Log.Named("keeper"),
			Recorder: recorder,
			Webhook: webhookv1.KeeperClusterWebhook{
				Log: suite.Log.Named("keeper-webhook"),
			},
			Dialer: func(context.Context, string) (net.Conn, error) {
				return nil, errors.New("disabled")
			},
			EnablePDB:    true,
			ResyncPeriod: 30 * time.Second,
		}
	})

	AfterAll(func() {
		By("tearing down the test environment")

		err := suite.TestEnv.Stop()
		Expect(err).NotTo(HaveOccurred())
	})

	AfterEach(func() {
		testutil.EnsureNoEvents(recorder.Events)
	})

	It("should create standalone cluster", func(ctx context.Context) {
		By("by creating standalone resource CR")
		Expect(suite.Client.Create(ctx, cr)).To(Succeed())
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), cr)).To(Succeed())
	})

	It("should successfully create all resources of the new cluster", func(ctx context.Context) {
		By("reconciling the created resource once")

		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), cr)).To(Succeed())

		listOpts := controllerutil.AppRequirements(cr.Namespace, cr.SpecificName())

		Expect(suite.Client.List(ctx, &services, listOpts)).To(Succeed())
		Expect(services.Items).To(HaveLen(1))

		Expect(suite.Client.List(ctx, &pdbs, listOpts)).To(Succeed())
		Expect(pdbs.Items).To(HaveLen(1))

		Expect(suite.Client.List(ctx, &configs, listOpts)).To(Succeed())
		Expect(configs.Items).To(HaveLen(2))

		Expect(suite.Client.List(ctx, &statefulsets, listOpts)).To(Succeed())
		Expect(statefulsets.Items).To(HaveLen(1))

		var jobs batchv1.JobList
		Expect(suite.Client.List(ctx, &jobs, listOpts)).To(Succeed())
		Expect(jobs.Items).To(BeEmpty())
		Expect(meta.FindStatusCondition(cr.Status.Conditions, v1.ConditionTypeVersionUpgraded)).To(BeNil())

		testutil.AssertEvents(recorder.Events, map[string]int{
			"ReplicaCreated":  1,
			"ClusterNotReady": 1,
		})
	})

	It("should not write anything on repeated reconciles of a settled cluster", func(ctx context.Context) {
		listOpts := controllerutil.AppRequirements(cr.Namespace, cr.SpecificName())

		collect := func() map[string]string {
			rvs := map[string]string{}

			var cluster v1.KeeperCluster
			Expect(suite.Client.Get(ctx, cr.NamespacedName(), &cluster)).To(Succeed())
			rvs["KeeperCluster/"+cluster.Name] = cluster.ResourceVersion

			lists := []client.ObjectList{
				&corev1.PodList{},
				&corev1.PersistentVolumeClaimList{},
				&corev1.ServiceList{},
				&corev1.ConfigMapList{},
				&appsv1.StatefulSetList{},
				&policyv1.PodDisruptionBudgetList{},
				&networkingv1.NetworkPolicyList{},
			}
			for _, list := range lists {
				Expect(suite.Client.List(ctx, list, listOpts)).To(Succeed())
				Expect(meta.EachListItem(list, func(obj runtime.Object) error {
					o := obj.(client.Object) //nolint:forcetypeassert
					rvs[fmt.Sprintf("%T/%s", o, o.GetName())] = o.GetResourceVersion()

					return nil
				})).To(Succeed())
			}

			return rvs
		}

		By("settling the cluster with one extra reconcile")

		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		testutil.AssertEvents(recorder.Events, map[string]int{
			"HorizontalScaleBlocked": 1,
		})

		before := collect()

		By("reconciling the unchanged cluster repeatedly")

		for range 5 {
			result, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0), "with a resync period set, every reconcile must schedule a wake-up")
		}

		Expect(collect()).To(Equal(before), "repeated reconciles must not update any resource")
	})

	It("should propagate meta attributes for every resource", func() {
		expectedOwnerRef := metav1.OwnerReference{
			Kind:               "KeeperCluster",
			APIVersion:         "clickhouse.com/v1alpha1",
			UID:                cr.UID,
			Name:               cr.Name,
			Controller:         new(true),
			BlockOwnerDeletion: new(true),
		}

		By("setting meta attributes for service")

		for _, service := range services.Items {
			Expect(service.ObjectMeta.OwnerReferences).To(ContainElement(expectedOwnerRef))

			for k, v := range cr.Spec.Labels {
				Expect(service.ObjectMeta.Labels).To(HaveKeyWithValue(k, v))
			}

			for k, v := range cr.Spec.Annotations {
				Expect(service.ObjectMeta.Annotations).To(HaveKeyWithValue(k, v))
			}
		}

		By("setting meta attributes for pod disruption budget")

		for _, pdb := range pdbs.Items {
			Expect(pdb.ObjectMeta.OwnerReferences).To(ContainElement(expectedOwnerRef))

			for k, v := range cr.Spec.Labels {
				Expect(pdb.ObjectMeta.Labels).To(HaveKeyWithValue(k, v))
			}

			for k, v := range cr.Spec.Annotations {
				Expect(pdb.ObjectMeta.Annotations).To(HaveKeyWithValue(k, v))
			}
		}

		By("setting meta attributes for configs")

		for _, config := range configs.Items {
			Expect(config.ObjectMeta.OwnerReferences).To(ContainElement(expectedOwnerRef))

			for k, v := range cr.Spec.Labels {
				Expect(config.ObjectMeta.Labels).To(HaveKeyWithValue(k, v))
			}

			for k, v := range cr.Spec.Annotations {
				Expect(config.ObjectMeta.Annotations).To(HaveKeyWithValue(k, v))
			}
		}

		By("setting meta attributes for statefulsets")

		for _, sts := range statefulsets.Items {
			Expect(sts.ObjectMeta.OwnerReferences).To(ContainElement(expectedOwnerRef))

			for k, v := range cr.Spec.Labels {
				Expect(sts.ObjectMeta.Labels).To(HaveKeyWithValue(k, v))
				Expect(sts.Spec.Template.ObjectMeta.Labels).To(HaveKeyWithValue(k, v))
			}

			for k, v := range cr.Spec.Annotations {
				Expect(sts.ObjectMeta.Annotations).To(HaveKeyWithValue(k, v))
				Expect(sts.Spec.Template.ObjectMeta.Annotations).To(HaveKeyWithValue(k, v))
			}
		}
	})

	It("should reflect configuration changes in revisions", func(ctx context.Context) {
		updatedCR := cr.DeepCopy()
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		updatedCR.Spec.Settings.Logger.Level = "warning"
		Expect(suite.Client.Update(ctx, updatedCR)).To(Succeed())
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())

		Expect(updatedCR.Status.ObservedGeneration).To(Equal(updatedCR.Generation))
		Expect(updatedCR.Status.UpdateRevision).NotTo(Equal(updatedCR.Status.CurrentRevision))
		Expect(updatedCR.Status.ConfigurationRevision).NotTo(Equal(cr.Status.ConfigurationRevision))
		Expect(updatedCR.Status.StatefulSetRevision).NotTo(Equal(cr.Status.StatefulSetRevision))
	})

	It("should add extra config in configmap", func(ctx context.Context) {
		updatedCR := cr.DeepCopy()
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		suite.ReconcileStatefulSets(ctx, updatedCR)
		updatedCR.Spec.Settings.ExtraConfig = runtime.RawExtension{Raw: []byte(`{"keeper_server": {
				"coordination_settings":{"quorum_reads": true}}}`)}
		Expect(suite.Client.Update(ctx, updatedCR)).To(Succeed())
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())

		Expect(updatedCR.Status.ObservedGeneration).To(Equal(updatedCR.Generation))
		Expect(updatedCR.Status.UpdateRevision).NotTo(Equal(updatedCR.Status.CurrentRevision))
		Expect(updatedCR.Status.ConfigurationRevision).NotTo(Equal(cr.Status.ConfigurationRevision))
		Expect(updatedCR.Status.StatefulSetRevision).NotTo(Equal(cr.Status.StatefulSetRevision))

		var configmap corev1.ConfigMap
		Expect(suite.Client.Get(ctx, types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      cr.ConfigMapNameByReplicaID(0),
		}, &configmap)).To(Succeed())

		Expect(configmap.Data).To(HaveKey(ConfigFileName))
		Expect(configmap.Data).To(HaveKey(ExtraConfigFileName))
		Expect(configmap.Data[ExtraConfigFileName]).To(ContainSubstring("quorum_reads"))
	})

	It("should use security context overrides from spec", func(ctx context.Context) {
		updatedCR := cr.DeepCopy()
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		updatedCR.Spec.PodTemplate.SecurityContext = &corev1.PodSecurityContext{
			RunAsUser: new(int64(7)),
		}
		updatedCR.Spec.ContainerTemplate.SecurityContext = &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(true),
		}
		suite.ReconcileStatefulSets(ctx, updatedCR)
		Expect(suite.Client.Update(ctx, updatedCR)).To(Succeed())
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())

		var sts appsv1.StatefulSet
		Expect(suite.Client.Get(ctx, types.NamespacedName{
			Namespace: cr.Namespace,
			Name:      cr.StatefulSetNameByReplicaID(0),
		}, &sts)).To(Succeed())

		Expect(*sts.Spec.Template.Spec.SecurityContext.RunAsUser).To(BeEquivalentTo(7))
		Expect(*sts.Spec.Template.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation).To(BeEquivalentTo(true))
	})

	It("should ignore PDBs if Ignored", func(ctx context.Context) {
		var updatedCR v1.KeeperCluster
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), &updatedCR)).To(Succeed())

		updatedCR.Spec.PodDisruptionBudget = &v1.PodDisruptionBudgetSpec{
			Policy: v1.PDBPolicyIgnored,
		}

		Expect(suite.Client.Update(ctx, &updatedCR)).To(Succeed())
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		listOpts := controllerutil.AppRequirements(cr.Namespace, cr.SpecificName())
		Expect(suite.Client.List(ctx, &pdbs, listOpts)).To(Succeed())
		Expect(pdbs.Items).To(HaveLen(1))
	})

	It("should delete PDBs if Disabled", func(ctx context.Context) {
		var updatedCR v1.KeeperCluster
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), &updatedCR)).To(Succeed())

		updatedCR.Spec.PodDisruptionBudget = &v1.PodDisruptionBudgetSpec{
			Policy: v1.PDBPolicyDisabled,
		}

		Expect(suite.Client.Update(ctx, &updatedCR)).To(Succeed())
		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		listOpts := controllerutil.AppRequirements(cr.Namespace, cr.SpecificName())
		Expect(suite.Client.List(ctx, &pdbs, listOpts)).To(Succeed())
		Expect(pdbs.Items).To(BeEmpty())
	})

	It("should pause and resume reconciliation via annotation", func(ctx context.Context) {
		updatedCR := cr.DeepCopy()
		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		beforeRevision := updatedCR.Status.UpdateRevision

		By("pausing reconciliation and changing the spec")

		updatedCR.Annotations = map[string]string{controllerutil.AnnotationPauseReconciliation: "true"}
		updatedCR.Spec.Settings.Logger.Level = "trace"
		Expect(suite.Client.Update(ctx, updatedCR)).To(Succeed())

		result, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeZero())

		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		pausedCond := meta.FindStatusCondition(updatedCR.Status.Conditions, v1.ConditionTypeReconcileSucceeded)
		Expect(pausedCond).NotTo(BeNil())
		Expect(pausedCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(pausedCond.Reason).To(BeEquivalentTo(v1.ConditionReasonReconciliationPaused))

		readyCond := meta.FindStatusCondition(updatedCR.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionUnknown), "paused cluster state must be reported as unknown")
		Expect(readyCond.Reason).To(BeEquivalentTo(v1.ConditionReasonReconciliationPaused))
		Expect(updatedCR.Status.UpdateRevision).To(Equal(beforeRevision), "paused reconcile must not observe the spec change")

		By("resuming reconciliation")
		delete(updatedCR.Annotations, controllerutil.AnnotationPauseReconciliation)
		Expect(suite.Client.Update(ctx, updatedCR)).To(Succeed())

		_, err = controller.Reconcile(ctx, ctrl.Request{NamespacedName: cr.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		Expect(suite.Client.Get(ctx, cr.NamespacedName(), updatedCR)).To(Succeed())
		resumedCond := meta.FindStatusCondition(updatedCR.Status.Conditions, v1.ConditionTypeReconcileSucceeded)
		Expect(resumedCond).NotTo(BeNil())
		Expect(resumedCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(resumedCond.Reason).To(BeEquivalentTo(v1.ConditionReasonReconcileFinished))

		testutil.AssertEvents(recorder.Events, map[string]int{
			"ClusterNotReady":          1,
			"HorizontalScaleCompleted": 1,
			"HorizontalScaleBlocked":   1,
		})
		Expect(updatedCR.Status.UpdateRevision).NotTo(Equal(beforeRevision))
	})

	It("should not recreate resources while the cluster is being deleted", func(ctx context.Context) {
		By("creating a cluster to delete")

		deletingCR := &v1.KeeperCluster{
			Name:      "deleting",
			Namespace: "default",
			Spec: v1.KeeperClusterSpec{
				Replicas: new(int32(1)),
			},
		}
		Expect(suite.Client.Create(ctx, deletingCR)).To(Succeed())

		_, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: deletingCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		testutil.AssertEvents(recorder.Events, map[string]int{
			"ReplicaCreated":  1,
			"ClusterNotReady": 1,
		})

		stsKey := types.NamespacedName{
			Namespace: deletingCR.Namespace,
			Name:      deletingCR.StatefulSetNameByReplicaID(0),
		}

		var sts appsv1.StatefulSet
		Expect(suite.Client.Get(ctx, stsKey, &sts)).To(Succeed())

		By("foreground-deleting the cluster so it stays pending deletion")
		Expect(suite.Client.Delete(ctx, deletingCR, client.PropagationPolicy(metav1.DeletePropagationForeground))).To(Succeed())
		Expect(suite.Client.Get(ctx, deletingCR.NamespacedName(), deletingCR)).To(Succeed())
		Expect(deletingCR.DeletionTimestamp.IsZero()).To(BeFalse())

		By("removing a dependent as foreground garbage collection would")
		Expect(suite.Client.Delete(ctx, &sts)).To(Succeed())

		By("reconciling the deleting cluster")

		result, err := controller.Reconcile(ctx, ctrl.Request{NamespacedName: deletingCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(BeZero())

		By("checking the dependent was not recreated")
		Expect(k8serrors.IsNotFound(suite.Client.Get(ctx, stsKey, &sts))).To(BeTrue())
	})

	It("should reject mutating replicaIDOffset via CRD CEL validation", func(ctx context.Context) {
		immutableCR := &v1.KeeperCluster{
			Name:      "immutable-offset",
			Namespace: "default",
			Spec: v1.KeeperClusterSpec{
				Replicas:        new(int32(1)),
				ReplicaIDOffset: 10,
			},
		}
		Expect(suite.Client.Create(ctx, immutableCR)).To(Succeed())

		immutableCR.Spec.ReplicaIDOffset = 11
		err := suite.Client.Update(ctx, immutableCR)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("replicaIDOffset is immutable"))
	})

	It("should update quorum config when externalPeers are added or removed before followers converge", func(ctx context.Context) {
		mcCR := &v1.KeeperCluster{
			Name:      "ext-peers-reconcile",
			Namespace: "default",
			Spec: v1.KeeperClusterSpec{
				Replicas: new(int32(3)),
			},
		}
		Expect(suite.Client.Create(ctx, mcCR)).To(Succeed())

		responses := map[string]string{
			"10.0.1.0": "zk_server_state\tleader\nzk_followers\t2\nzk_synced_followers\t2\n",
			"10.0.1.1": "zk_server_state\tfollower\n",
			"10.0.1.2": "zk_server_state\tfollower\n",
		}
		mcController := &ClusterController{
			Client:   suite.Client,
			Scheme:   scheme.Scheme,
			Logger:   suite.Log.Named("keeper-mc"),
			Recorder: events.NewFakeRecorder(128),
			Webhook: webhookv1.KeeperClusterWebhook{
				Log: suite.Log.Named("keeper-webhook"),
			},
			Dialer:       fakeDialer(responses),
			EnablePDB:    true,
			ResyncPeriod: 30 * time.Second,
		}

		By("bootstrapping a 3-node local cluster")

		_, err := mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())

		for id := range mcCR.ReplicaIDs() {
			var sts appsv1.StatefulSet
			Expect(suite.Client.Get(ctx, types.NamespacedName{
				Namespace: mcCR.Namespace,
				Name:      mcCR.StatefulSetNameByReplicaID(id),
			}, &sts)).To(Succeed())

			sts.Status.ObservedGeneration = sts.Generation
			sts.Status.Replicas = 1
			sts.Status.ReadyReplicas = 1
			sts.Status.CurrentReplicas = 1
			sts.Status.UpdatedReplicas = 1
			sts.Status.CurrentRevision = "rev-1"
			sts.Status.UpdateRevision = "rev-1"
			Expect(suite.Client.Status().Update(ctx, &sts)).To(Succeed())

			pod := &corev1.Pod{
				Name:      sts.Name + "-0",
				Namespace: mcCR.Namespace,
				Labels:    replicaLabels(mcCR, id),
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: ContainerName, Image: "clickhouse/clickhouse-keeper:latest"}},
				},
			}
			Expect(suite.Client.Create(ctx, pod)).To(Succeed())

			pod.Status.PodIP = fmt.Sprintf("10.0.1.%d", id)
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(suite.Client.Status().Update(ctx, pod)).To(Succeed())
		}

		_, err = mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, mcCR.NamespacedName(), mcCR)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.KeeperConditionTypeScaleAllowed)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.ConditionTypeReady)).To(BeTrue())

		By("adding two external peers while the local leader still reports 2 followers")

		mcCR.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 10, Host: "keeper-10.dc2.example.internal", Port: PortInterserver},
			{ID: 11, Host: "keeper-11.dc2.example.internal", Port: PortInterserver},
		}
		Expect(suite.Client.Update(ctx, mcCR)).To(Succeed())

		res, err := mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(suite.Client.Get(ctx, mcCR.NamespacedName(), mcCR)).To(Succeed())

		scaleCond := meta.FindStatusCondition(mcCR.Status.Conditions, v1.KeeperConditionTypeScaleAllowed)
		Expect(scaleCond).NotTo(BeNil())
		Expect(scaleCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(scaleCond.Reason).To(Equal(v1.KeeperConditionReasonWaitingFollowers))

		var quorumCM corev1.ConfigMap
		Expect(suite.Client.Get(ctx, types.NamespacedName{
			Namespace: mcCR.Namespace,
			Name:      mcCR.QuorumConfigMapName(),
		}, &quorumCM)).To(Succeed())
		Expect(quorumCM.Data[QuorumConfigFileName]).To(ContainSubstring("keeper-10.dc2.example.internal"))
		Expect(quorumCM.Data[QuorumConfigFileName]).To(ContainSubstring("keeper-11.dc2.example.internal"))

		By("converging once the external peers join and the leader reports 4 followers")

		responses["10.0.1.0"] = "zk_server_state\tleader\nzk_followers\t4\nzk_synced_followers\t4\n"

		_, err = mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, mcCR.NamespacedName(), mcCR)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.KeeperConditionTypeScaleAllowed)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.ConditionTypeReady)).To(BeTrue())

		By("removing external peers while the local leader still reports 4 followers")

		mcCR.Spec.ExternalPeers = nil
		Expect(suite.Client.Update(ctx, mcCR)).To(Succeed())

		res, err = mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.RequeueAfter).To(BeNumerically(">", 0))
		Expect(suite.Client.Get(ctx, mcCR.NamespacedName(), mcCR)).To(Succeed())

		scaleCond = meta.FindStatusCondition(mcCR.Status.Conditions, v1.KeeperConditionTypeScaleAllowed)
		Expect(scaleCond).NotTo(BeNil())
		Expect(scaleCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(scaleCond.Reason).To(Equal(v1.KeeperConditionReasonWaitingFollowers))

		Expect(suite.Client.Get(ctx, types.NamespacedName{
			Namespace: mcCR.Namespace,
			Name:      mcCR.QuorumConfigMapName(),
		}, &quorumCM)).To(Succeed())
		Expect(quorumCM.Data[QuorumConfigFileName]).NotTo(ContainSubstring("keeper-10.dc2.example.internal"))
		Expect(quorumCM.Data[QuorumConfigFileName]).NotTo(ContainSubstring("keeper-11.dc2.example.internal"))

		By("converging again once the removed peers leave and the leader reports 2 followers")

		responses["10.0.1.0"] = "zk_server_state\tleader\nzk_followers\t2\nzk_synced_followers\t2\n"

		_, err = mcController.Reconcile(ctx, ctrl.Request{NamespacedName: mcCR.NamespacedName()})
		Expect(err).NotTo(HaveOccurred())
		Expect(suite.Client.Get(ctx, mcCR.NamespacedName(), mcCR)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.KeeperConditionTypeScaleAllowed)).To(BeTrue())
		Expect(meta.IsStatusConditionTrue(mcCR.Status.Conditions, v1.ConditionTypeReady)).To(BeTrue())
	})
})

var _ = Describe("KeeperClustersForClickHouse", func() {
	It("should map a ClickHouse cluster to its referenced keeper", func(ctx context.Context) {
		cluster := &v1.ClickHouseCluster{
			Name: "test", Namespace: "ch-ns",
			Spec: v1.ClickHouseClusterSpec{
				KeeperClusterRef: &v1.KeeperClusterReference{Name: "quorum", Namespace: "keeper-ns"},
			},
		}

		Expect(keeperClustersForClickHouse(ctx, cluster)).To(Equal([]reconcile.Request{
			{Namespace: "keeper-ns", Name: "quorum"},
		}))
	})

	It("should default the keeper namespace to the cluster namespace", func(ctx context.Context) {
		cluster := &v1.ClickHouseCluster{
			Name: "test", Namespace: "ch-ns",
			Spec: v1.ClickHouseClusterSpec{
				KeeperClusterRef: &v1.KeeperClusterReference{Name: "quorum"},
			},
		}

		Expect(keeperClustersForClickHouse(ctx, cluster)).To(Equal([]reconcile.Request{
			{Namespace: "ch-ns", Name: "quorum"},
		}))
	})

	It("should skip clusters without a keeper reference", func(ctx context.Context) {
		Expect(keeperClustersForClickHouse(ctx, &v1.ClickHouseCluster{})).To(BeNil())
	})
})

type fakeConn struct {
	data []byte
}

func (f fakeConn) Read(buf []byte) (n int, err error) {
	if len(buf) < len(f.data) {
		panic("buffer too small")
	}

	copy(buf, f.data)

	return len(f.data), io.EOF
}

func (f fakeConn) Close() error { return nil }

func (f fakeConn) LocalAddr() net.Addr { return &net.TCPAddr{} }

func (f fakeConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (f fakeConn) SetDeadline(time.Time) error { return nil }

func (f fakeConn) SetReadDeadline(time.Time) error { return nil }

func (f fakeConn) SetWriteDeadline(time.Time) error { return nil }

func (f fakeConn) Write(b []byte) (n int, err error) { return len(b), nil }

var _ net.Conn = &fakeConn{}

func fakeDialer(responses map[string]string) controllerutil.DialContextFunc {
	return func(_ context.Context, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("parse address %s: %w", addr, err)
		}

		response, ok := responses[host]
		if !ok {
			return nil, fmt.Errorf("dial %s: unknown host", addr)
		}

		return &fakeConn{data: []byte(response)}, nil
	}
}

var _ = Describe("observeDigest", func() {
	cluster := func(replicas int32) *v1.KeeperCluster {
		return &v1.KeeperCluster{
			Name:      "digest",
			Namespace: "default",
			Spec:      v1.KeeperClusterSpec{Replicas: new(replicas)},
		}
	}

	replicaPods := func(cr *v1.KeeperCluster) client.Client {
		builder := fake.NewClientBuilder()
		for id := range cr.Replicas() {
			builder = builder.WithObjects(&corev1.Pod{
				Name:      fmt.Sprintf("replica-%d", id),
				Namespace: cr.Namespace,
				Labels:    replicaLabels(cr, v1.KeeperReplicaID(id)),
				Status:    corev1.PodStatus{PodIP: fmt.Sprintf("10.0.0.%d", id)},
			})
		}

		return builder.Build()
	}

	var log controllerutil.Logger

	BeforeEach(func() {
		log = controllerutil.NewLogger(zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
	})

	It("should digest the server states in replica order", func(ctx context.Context) {
		cr := cluster(3)
		cc := &ClusterController{
			Client: replicaPods(cr),
			Logger: log,
			Dialer: fakeDialer(map[string]string{
				"10.0.0.0": "zk_server_state\tleader\nzk_followers\t2\nzk_synced_followers\t2\n",
				"10.0.0.1": "zk_server_state\tfollower\n",
				"10.0.0.2": "zk_server_state\tfollower\n",
			})}

		Expect(cc.observeDigest(ctx, cr)).To(Equal("0=leader;1=follower;2=follower;"))
	})

	It("should classify unreachable replicas distinctly", func(ctx context.Context) {
		cr := cluster(2)
		cc := &ClusterController{
			Client: replicaPods(cr),
			Logger: log,
			Dialer: func(context.Context, string) (net.Conn, error) { return nil, errors.New("down") }}

		Expect(cc.observeDigest(ctx, cr)).To(Equal("0=unreachable;1=unreachable;"))
	})
})
