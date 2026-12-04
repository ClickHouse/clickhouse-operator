package keeper

import (
	"context"
	"errors"
	"net"
	"reflect"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controller"
	util "github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
)

var _ = Describe("UpdateReplica", Ordered, func() {
	const replicaID v1.KeeperReplicaID = 1

	var (
		cancelEvents context.CancelFunc
		log          util.Logger
		rec          *keeperReconciler
		cfgKey       types.NamespacedName
		stsKey       types.NamespacedName
	)

	BeforeAll(func(ctx context.Context) {
		log, rec, cancelEvents = setupReconciler()

		// Populate revisions (normally done by reconcileClusterRevisions).
		_, err := rec.reconcileClusterRevisions(ctx, log)
		Expect(err).ToNot(HaveOccurred())

		cfgKey = types.NamespacedName{
			Namespace: rec.Cluster.Namespace,
			Name:      rec.Cluster.ConfigMapNameByReplicaID(replicaID),
		}
		stsKey = types.NamespacedName{
			Namespace: rec.Cluster.Namespace,
			Name:      rec.Cluster.StatefulSetNameByReplicaID(replicaID),
		}
	})

	AfterAll(func() {
		cancelEvents()
	})

	It("should create replica resources", func(ctx context.Context) {
		rec.ReplicaState[1] = replicaState{}
		result, err := rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.IsZero()).To(BeFalse())

		configMap := mustGet[*corev1.ConfigMap](ctx, rec.GetClient(), cfgKey)
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)

		Expect(configMap).ToNot(BeNil())
		Expect(sts).ToNot(BeNil())
		Expect(sts.Spec.Template.Annotations[util.AnnotationConfigHash]).To(Equal(rec.revs.ConfigurationRevision))
		Expect(util.GetSpecHashFromObject(sts)).To(BeEquivalentTo(rec.revs.StatefulSetRevision))
	})

	It("should do nothing if no changes", func(ctx context.Context) {
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.ReadyReplicas = 1
		rec.ReplicaState[replicaID] = replicaState{
			Status: serverStatus{
				ServerState: ModeStandalone,
			},
			STS: sts,
			CFG: mustGet[*corev1.ConfigMap](ctx, rec.GetClient(), cfgKey),
		}
		result, err := rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.IsZero()).To(BeTrue())
	})

	It("should update resources on spec changes", func(ctx context.Context) {
		rec.Cluster.Spec.ContainerTemplate.Image.Repository = "custom-keeper"
		rec.Cluster.Spec.ContainerTemplate.Image.Tag = "latest"
		rec.revs.StatefulSetRevision = "sts-v2"
		result, err := rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.IsZero()).To(BeFalse())

		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("custom-keeper:latest"))
		Expect(sts.Annotations[util.AnnotationSpecHash]).To(Equal(rec.revs.StatefulSetRevision))
	})

	It("should restart server on config changes", func(ctx context.Context) {
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		previousHash := sts.Spec.Template.Annotations[util.AnnotationConfigHash]
		Expect(previousHash).ToNot(BeEmpty())

		rec.ReplicaState[replicaID] = replicaState{
			Status: serverStatus{
				ServerState: ModeStandalone,
			},
			STS: sts,
		}
		rec.Cluster.Spec.Settings.Logger.Level = "info"
		rec.revs.ConfigurationRevision = "cfg-v2"
		rec.revs.RestartConfigRevision = "cfg-v2"
		newStsRevision, err := getStatefulSetRevision(rec.Cluster, "cfg-v2")
		Expect(err).ToNot(HaveOccurred())

		rec.revs.StatefulSetRevision = newStsRevision
		result, err := rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.IsZero()).To(BeFalse())

		sts = mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		Expect(sts.Spec.Template.Annotations[util.AnnotationConfigHash]).To(Equal(rec.revs.RestartConfigRevision))
	})

	It("should delete stuck pod in error state", func(ctx context.Context) {
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)

		podKey := types.NamespacedName{
			Namespace: rec.Cluster.Namespace,
			Name:      sts.Name + "-0",
		}

		By("creating a pod that simulates a stuck state")

		pod := &corev1.Pod{
			Namespace: podKey.Namespace,
			Name:      podKey.Name,
			Labels: map[string]string{
				appsv1.ControllerRevisionHashLabelKey: "outdated",
			},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{
					Name:  "clickhouse-keeper",
					Image: "custom-keeper:latest",
				}},
			},
		}
		Expect(rec.GetClient().Create(ctx, pod)).To(Succeed())

		By("setting replica state with error and a spec diff")

		rec.ReplicaState[replicaID] = replicaState{
			STS:          sts,
			Pod:          pod,
			StartupError: new("CreateContainerConfigError"),
		}

		result, err := rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.IsZero()).To(BeFalse())

		By("verifying the stuck pod was deleted")

		err = rec.GetClient().Get(ctx, podKey, &corev1.Pod{})
		Expect(k8serrors.IsNotFound(err)).To(BeTrue(), "stuck pod should have been deleted")
	})

	It("should ignore a replica pod that is being deleted", func(ctx context.Context) {
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		pod := &corev1.Pod{
			Namespace:  sts.Namespace,
			Name:       sts.Name + "-0",
			Labels:     replicaLabels(rec.Cluster, replicaID),
			Finalizers: []string{"test/keep"},
		}
		Expect(rec.GetClient().Create(ctx, pod)).To(Succeed())

		_, err := rec.reconcileActiveReplicaStatus(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(rec.ReplicaState[replicaID].Pod.Name).To(Equal(pod.Name))

		Expect(rec.GetClient().Delete(ctx, pod)).To(Succeed())

		_, err = rec.reconcileActiveReplicaStatus(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(rec.ReplicaState[replicaID].Pod).To(BeNil())
	})
})

var _ = Describe("ReplicaResources", func() {
	It("should not update an outdated leader reporting unsynced followers", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		_, err := rec.reconcileClusterRevisions(ctx, log)
		Expect(err).ToNot(HaveOccurred())

		id := v1.KeeperReplicaID(0)
		_, err = rec.updateReplica(ctx, log, id)
		Expect(err).ToNot(HaveOccurred())

		stsKey := types.NamespacedName{Namespace: rec.Cluster.Namespace, Name: rec.Cluster.StatefulSetNameByReplicaID(id)}
		sts := mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey)
		sts.Status.ObservedGeneration = sts.Generation
		rec.ReplicaState[id] = replicaState{
			STS:    sts,
			Status: serverStatus{ServerState: ModeLeader, Followers: 2, SyncedFollowers: 1},
		}

		revision := rec.revs.StatefulSetRevision
		rec.revs.StatefulSetRevision = "sts-v2"

		_, err = rec.reconcileReplicaResources(ctx, log)
		Expect(err).ToNot(HaveOccurred())
		Expect(util.GetSpecHashFromObject(mustGet[*appsv1.StatefulSet](ctx, rec.GetClient(), stsKey))).To(Equal(revision))
	})
})

var _ = Describe("ActiveReplicaStatus", func() {
	It("should probe replicas at their Pod IP", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		var dialed []string

		rec.Dialer = func(_ context.Context, addr string) (net.Conn, error) {
			dialed = append(dialed, addr)

			return nil, errors.New("disabled")
		}

		id := v1.KeeperReplicaID(0)
		sts := &appsv1.StatefulSet{
			Namespace: rec.Cluster.Namespace,
			Name:      rec.Cluster.StatefulSetNameByReplicaID(id),
			Labels:    util.MergeMaps(id.Labels(), map[string]string{util.LabelAppKey: rec.Cluster.SpecificName()}),
			Status:    appsv1.StatefulSetStatus{ReadyReplicas: 1},
		}
		Expect(rec.GetClient().Create(ctx, sts)).To(Succeed())
		Expect(rec.GetClient().Create(ctx, &corev1.Pod{
			Namespace: sts.Namespace, Name: sts.Name + "-0",
			Labels: sts.Labels,
			Status: corev1.PodStatus{PodIP: "10.1.2.3"},
		})).To(Succeed())

		_, err := rec.reconcileActiveReplicaStatus(ctx, log)
		Expect(err).NotTo(HaveOccurred())
		Expect(dialed).To(ConsistOf(net.JoinHostPort("10.1.2.3", strconv.Itoa(PortNative))))
	})
})

var _ = Describe("UpdateStage", func() {
	var rev controller.RevisionState

	BeforeEach(func() {
		rev = controller.RevisionState{
			StatefulSetRevision:   "sts-rev",
			ConfigurationRevision: "cfg-rev",
			RestartConfigRevision: "restart-rev",
		}
	})

	leader := func(followers, synced int) replicaState {
		sts := &appsv1.StatefulSet{
			Generation: 1,
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{util.AnnotationConfigHash: rev.RestartConfigRevision},
					},
				},
			},
			Status: appsv1.StatefulSetStatus{ObservedGeneration: 1, ReadyReplicas: 1},
		}
		util.AddSpecHashToObject(sts, rev.StatefulSetRevision)

		cfg := &corev1.ConfigMap{}
		util.AddObjectConfigHash(cfg, rev.ConfigurationRevision)

		return replicaState{
			STS: sts, CFG: cfg,
			Status: serverStatus{ServerState: ModeLeader, Followers: followers, SyncedFollowers: synced},
		}
	}

	It("should report UpToDate for a leader with synced followers", func() {
		Expect(leader(2, 2).UpdateStage(rev, 3)).To(Equal(controller.StageUpToDate))
	})

	It("should report NotReadyUpToDate for a leader with a follower catching up", func() {
		Expect(leader(2, 1).UpdateStage(rev, 3)).To(Equal(controller.StageNotReadyUpToDate))
	})

	It("should report NotReadyUpToDate for an outdated leader with a follower catching up", func() {
		replica := leader(2, 1)
		util.AddSpecHashToObject(replica.STS, "next-sts-rev")

		Expect(replica.UpdateStage(rev, 3)).To(Equal(controller.StageNotReadyUpToDate))
	})
})

var _ = Describe("Keeper version status", func() {
	It("should report matching live replica versions", func() {
		_, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {Status: serverStatus{Version: "25.8.2.1"}},
			1: {Status: serverStatus{Version: "25.8.2.1"}},
		}

		rec.evaluateReplicaConditions()

		Expect(rec.Cluster.Status.Version).To(Equal("25.8.2.1"))
		cond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeVersionInSync)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(v1.ConditionReasonVersionMatch))
		Expect(meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeVersionUpgraded)).To(BeNil())
	})

	It("should report the numerically newest replica version across a .9 to .10 boundary", func() {
		_, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {Status: serverStatus{Version: "25.9.1.100"}},
			1: {Status: serverStatus{Version: "25.10.2.5"}},
		}

		rec.evaluateReplicaConditions()

		Expect(rec.Cluster.Status.Version).To(Equal("25.10.2.5"))
	})

	It("should keep last known version when no live replica version is observed", func() {
		_, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.Cluster.Status.Version = "25.8.2.1"
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {Status: serverStatus{}},
		}

		rec.evaluateReplicaConditions()

		Expect(rec.Cluster.Status.Version).To(Equal("25.8.2.1"))
		cond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeVersionInSync)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionUnknown))
		Expect(cond.Reason).To(Equal(v1.ConditionReasonVersionPending))
	})

	It("should use deterministic version for upgrade check when replicas diverge", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		updater := upgrade.NewReleaseUpdater(&upgrade.StaticFetcher{Releases: map[string][]upgrade.ClickHouseVersion{
			upgrade.ChannelStable: {
				{Major: 25, Minor: 8, Patch: 2, Build: 1},
				{Major: 25, Minor: 8, Patch: 3, Build: 1},
			},
		}}, time.Hour, log)
		rec.Checker = upgrade.NewChecker(updater)
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {Status: serverStatus{Version: "25.7.2.1"}},
			1: {Status: serverStatus{Version: "25.8.2.1"}},
		}

		updCtx, cancel := context.WithCancel(ctx)
		defer cancel()

		go func() {
			defer GinkgoRecover()

			Expect(updater.Start(updCtx)).To(Succeed())
		}()

		Eventually(updater.GetReleasesData).ShouldNot(BeNil())

		rec.evaluateReplicaConditions()

		Expect(rec.Cluster.Status.Version).To(Equal("25.8.2.1"))

		sync := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeVersionInSync)
		Expect(sync).NotTo(BeNil())
		Expect(sync.Status).To(Equal(metav1.ConditionFalse))
		Expect(sync.Reason).To(Equal(v1.ConditionReasonVersionMismatch))

		cond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeVersionUpgraded)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(v1.ConditionReasonMinorUpdateAvailable))
	})
})

var _ = Describe("Multi-cluster Keeper", func() {
	readySTS := func(cr *v1.KeeperCluster, id v1.KeeperReplicaID, rev string) *appsv1.StatefulSet {
		sts := &appsv1.StatefulSet{
			Namespace: cr.Namespace,
			Name:      cr.StatefulSetNameByReplicaID(id),
			Annotations: map[string]string{
				util.AnnotationSpecHash: rev,
			},
			Spec: appsv1.StatefulSetSpec{
				Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{
						Annotations: map[string]string{
							util.AnnotationConfigHash: cr.Status.ConfigurationRevision,
						},
					},
				},
			},
			Status: appsv1.StatefulSetStatus{
				ReadyReplicas: 1,
			},
		}

		return sts
	}

	readyCFG := func(cr *v1.KeeperCluster, id v1.KeeperReplicaID) *corev1.ConfigMap {
		cm := &corev1.ConfigMap{
			Namespace: cr.Namespace,
			Name:      cr.ConfigMapNameByReplicaID(id),
		}
		util.AddObjectConfigHash(cm, cr.Status.ConfigurationRevision)

		return cm
	}

	It("should include externalPeers and offset local replicas in quorum config", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.Cluster.Spec.Replicas = new(int32(2))
		rec.Cluster.Spec.ReplicaIDOffset = 3
		rec.Cluster.Spec.ClusterDomain = "k8s.dc2"
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 0, Host: "test-keeper-0-0.test-keeper-headless.default.svc.k8s.dc1"},
			{ID: 1, Host: "test-keeper-1-0.test-keeper-headless.default.svc.k8s.dc1", Port: 9234},
			{ID: 2, Host: "test-keeper-2-0.test-keeper-headless.default.svc.k8s.dc1", Port: 9235},
		}

		_, err := rec.reconcileQuorumMembership(ctx, log)
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.ReplicaState).To(HaveKey(v1.KeeperReplicaID(3)))
		Expect(rec.ReplicaState).To(HaveKey(v1.KeeperReplicaID(4)))
		Expect(rec.ReplicaState).To(HaveLen(2))

		quorum := generateQuorumConfig(rec)
		Expect(quorum).To(Equal(quorumConfig{
			{ID: "0", Hostname: "test-keeper-0-0.test-keeper-headless.default.svc.k8s.dc1", Port: PortInterserver},
			{ID: "1", Hostname: "test-keeper-1-0.test-keeper-headless.default.svc.k8s.dc1", Port: 9234},
			{ID: "2", Hostname: "test-keeper-2-0.test-keeper-headless.default.svc.k8s.dc1", Port: 9235},
			{ID: "3", Hostname: "test-keeper-3-0.test-keeper-headless.default.svc.k8s.dc2", Port: PortInterserver},
			{ID: "4", Hostname: "test-keeper-4-0.test-keeper-headless.default.svc.k8s.dc2", Port: PortInterserver},
		}))
	})

	It("should ignore external peers in loadQuorumReplicas", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.Cluster.Spec.Replicas = new(int32(2))
		rec.Cluster.Spec.ReplicaIDOffset = 3
		rec.Cluster.Spec.ClusterDomain = "k8s.dc2"
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 0, Host: "test-keeper-0-0.test-keeper-headless.default.svc.k8s.dc1"},
			{ID: 6, Host: "test-keeper-6-0.test-keeper-headless.default.svc.k8s.dc3"},
		}
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			3: {},
			4: {},
		}

		cm, err := templateQuorumConfig(rec)
		Expect(err).NotTo(HaveOccurred())
		Expect(rec.GetClient().Create(ctx, cm)).To(Succeed())

		// Even after peer 6 is removed from spec.externalPeers, its non-local hostname must not be treated as a local replica.
		rec.Cluster.Spec.ExternalPeers = rec.Cluster.Spec.ExternalPeers[:1]

		loaded, err := rec.loadQuorumReplicas(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(loaded).To(HaveKey(v1.KeeperReplicaID(3)))
		Expect(loaded).To(HaveKey(v1.KeeperReplicaID(4)))
		Expect(loaded).To(HaveLen(2))

		_ = log
	})

	It("should treat a single local follower with externalPeers as Ready and scale-allowed when leader is remote", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.Cluster.Spec.Replicas = new(int32(1))
		rec.Cluster.Spec.ReplicaIDOffset = 6
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 0, Host: "keeper-0.dc1"},
			{ID: 1, Host: "keeper-1.dc1"},
		}
		rec.revs = controller.RevisionState{
			ConfigurationRevision: rec.Cluster.Status.ConfigurationRevision,
			RestartConfigRevision: rec.Cluster.Status.ConfigurationRevision,
			StatefulSetRevision:   rec.Cluster.Status.StatefulSetRevision,
		}
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			6: {
				Status: serverStatus{ServerState: ModeFollower, Version: "25.8.2.1"},
				ReplicaState: controller.ReplicaState{
					ReplicaResources: controller.ReplicaResources{
						STS: readySTS(rec.Cluster, 6, rec.revs.StatefulSetRevision),
						CFG: readyCFG(rec.Cluster, 6),
					},
				},
			},
		}

		Expect(rec.checkHorizontalScalingAllowed(ctx, log)).To(Succeed())
		Expect(rec.HorizontalScaleAllowed).To(BeTrue())

		rec.evaluateReplicaConditions()

		readyCond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(readyCond.Reason).To(Equal(v1.KeeperConditionReasonClusterReady))
		Expect(rec.Cluster.Status.ReadyReplicas).To(BeEquivalentTo(1))
	})

	It("should validate quorum followers against total ensemble size when leader is local", func(ctx context.Context) {
		log, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.Cluster.Spec.Replicas = new(int32(2))
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 2, Host: "keeper-2.dc2"},
			{ID: 3, Host: "keeper-3.dc2"},
			{ID: 4, Host: "keeper-4.dc3"},
		}
		rec.revs = controller.RevisionState{
			ConfigurationRevision: rec.Cluster.Status.ConfigurationRevision,
			RestartConfigRevision: rec.Cluster.Status.ConfigurationRevision,
			StatefulSetRevision:   rec.Cluster.Status.StatefulSetRevision,
		}
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {
				Status: serverStatus{ServerState: ModeLeader, Followers: 1, Version: "25.8.2.1"},
				ReplicaState: controller.ReplicaState{
					ReplicaResources: controller.ReplicaResources{
						STS: readySTS(rec.Cluster, 0, rec.revs.StatefulSetRevision),
						CFG: readyCFG(rec.Cluster, 0),
					},
				},
			},
			1: {
				Status: serverStatus{ServerState: ModeFollower, Version: "25.8.2.1"},
				ReplicaState: controller.ReplicaState{
					ReplicaResources: controller.ReplicaResources{
						STS: readySTS(rec.Cluster, 1, rec.revs.StatefulSetRevision),
						CFG: readyCFG(rec.Cluster, 1),
					},
				},
			},
		}

		// Total ensemble is 5 -> quorum requires at least 2 followers; 1 is not enough.
		Expect(rec.checkHorizontalScalingAllowed(ctx, log)).To(Succeed())
		Expect(rec.HorizontalScaleAllowed).To(BeFalse())

		rec.evaluateReplicaConditions()
		readyCond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal(v1.KeeperConditionReasonNotEnoughFollowers))

		// With all 4 followers connected across DCs, both Ready and ScaleAllowed become True.
		leader := rec.ReplicaState[0]
		leader.Status.Followers = 4
		rec.ReplicaState[0] = leader

		Expect(rec.checkHorizontalScalingAllowed(ctx, log)).To(Succeed())
		Expect(rec.HorizontalScaleAllowed).To(BeTrue())

		rec.evaluateReplicaConditions()
		readyCond = meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
		Expect(readyCond.Reason).To(Equal(v1.KeeperConditionReasonClusterReady))
	})

	It("should require strict Raft majority (N/2 followers) for even-sized multi-cluster ensembles", func() {
		_, rec, cancelEvents := setupReconciler()
		defer cancelEvents()

		rec.revs = controller.RevisionState{
			ConfigurationRevision: rec.Cluster.Status.ConfigurationRevision,
			RestartConfigRevision: rec.Cluster.Status.ConfigurationRevision,
			StatefulSetRevision:   rec.Cluster.Status.StatefulSetRevision,
		}

		By("requiring 1 follower for a 2-node ensemble (1 local + 1 external)")

		rec.Cluster.Spec.Replicas = new(int32(1))
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 1, Host: "keeper-1.dc2"},
		}
		rec.ReplicaState = map[v1.KeeperReplicaID]replicaState{
			0: {
				Status: serverStatus{ServerState: ModeLeader, Followers: 0, Version: "25.8.2.1"},
				ReplicaState: controller.ReplicaState{
					ReplicaResources: controller.ReplicaResources{
						STS: readySTS(rec.Cluster, 0, rec.revs.StatefulSetRevision),
						CFG: readyCFG(rec.Cluster, 0),
					},
				},
			},
		}

		rec.evaluateReplicaConditions()
		readyCond := meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal(v1.KeeperConditionReasonNotEnoughFollowers))

		leader := rec.ReplicaState[0]
		leader.Status.Followers = 1
		rec.ReplicaState[0] = leader

		rec.evaluateReplicaConditions()
		readyCond = meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))

		By("requiring 2 followers for a 4-node ensemble (2 local + 2 external)")

		rec.Cluster.Spec.Replicas = new(int32(2))
		rec.Cluster.Spec.ExternalPeers = []v1.ExternalKeeperPeer{
			{ID: 2, Host: "keeper-2.dc2"},
			{ID: 3, Host: "keeper-3.dc2"},
		}
		rec.ReplicaState[0] = replicaState{
			Status: serverStatus{ServerState: ModeLeader, Followers: 1, Version: "25.8.2.1"},
			STS:    readySTS(rec.Cluster, 0, rec.revs.StatefulSetRevision),
			CFG:    readyCFG(rec.Cluster, 0),
		}
		rec.ReplicaState[1] = replicaState{
			Status: serverStatus{ServerState: ModeFollower, Version: "25.8.2.1"},
			STS:    readySTS(rec.Cluster, 1, rec.revs.StatefulSetRevision),
			CFG:    readyCFG(rec.Cluster, 1),
		}

		rec.evaluateReplicaConditions()
		readyCond = meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(readyCond.Reason).To(Equal(v1.KeeperConditionReasonNotEnoughFollowers))

		leader = rec.ReplicaState[0]
		leader.Status.Followers = 2
		rec.ReplicaState[0] = leader

		rec.evaluateReplicaConditions()
		readyCond = meta.FindStatusCondition(rec.Cluster.Status.Conditions, v1.ConditionTypeReady)
		Expect(readyCond).NotTo(BeNil())
		Expect(readyCond.Status).To(Equal(metav1.ConditionTrue))
	})
})

func mustGet[T client.Object](ctx context.Context, c client.Client, key types.NamespacedName) T {
	var result T

	result, ok := reflect.TypeAssert[T](reflect.New(reflect.TypeOf(result).Elem()))
	if !ok {
		panic("unexpected type created")
	}

	ExpectWithOffset(1, c.Get(ctx, key, result)).To(Succeed())

	return result
}

func setupReconciler() (util.Logger, *keeperReconciler, context.CancelFunc) {
	scheme := runtime.NewScheme()
	Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
	Expect(v1.AddToScheme(scheme)).To(Succeed())

	fakeClient := fake.NewClientBuilder().WithScheme(scheme).Build()
	eventRecorder := events.NewFakeRecorder(32)
	logger := util.NewLogger(zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))

	cluster := &v1.KeeperCluster{
		Namespace: "default",
		Name:      "test",
		Spec: v1.KeeperClusterSpec{
			Replicas: new(int32(1)),
		},
		Status: v1.KeeperClusterStatus{
			ConfigurationRevision: "config-v1",
			StatefulSetRevision:   "sts-v1",
		},
	}

	cc := &ClusterController{Client: fakeClient, Scheme: scheme, Recorder: eventRecorder, EnablePDB: true}

	reconciler := &keeperReconciler{
		Controller:      cc,
		statusManager:   controller.NewStatusManager(cc, cluster),
		ResourceManager: controller.NewResourceManager(cc, cluster),
		Dialer: func(context.Context, string) (net.Conn, error) {
			return nil, errors.New("disabled")
		},
		Cluster:      cluster,
		ReplicaState: map[v1.KeeperReplicaID]replicaState{},
	}

	eventContext, cancel := context.WithCancel(context.Background())

	// Drain events
	go func() {
		for {
			select {
			case <-eventRecorder.Events:
			case <-eventContext.Done():
				return
			}
		}
	}()

	return logger, reconciler, cancel
}
