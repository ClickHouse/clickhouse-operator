package clickhouse

import (
	"context"
	"errors"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	ctrlutil "github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

var _ = Describe("schema sync steps", func() {
	var log ctrlutil.Logger

	BeforeEach(func() {
		log = ctrlutil.NewLogger(zap.NewRaw(zap.WriteTo(GinkgoWriter)))
	})

	replica := func(initialized bool) replicaState {
		status := corev1.ConditionFalse
		if initialized {
			status = corev1.ConditionTrue
		}

		return replicaState{Pod: &corev1.Pod{
			Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{
				Type:   v1.ReplicaInitializedCondition,
				Status: status,
			}}},
		}}
	}

	reconciler := func(syncEnabled bool, states map[v1.ClickHouseReplicaID]replicaState, sync schemaSyncResult) *clickhouseReconciler {
		cluster := &v1.ClickHouseCluster{Spec: v1.ClickHouseClusterSpec{
			Shards:   new(int32(1)),
			Replicas: new(int32(2)),
			Settings: v1.ClickHouseSettings{EnableDatabaseSync: new(syncEnabled)},
		}}

		return &clickhouseReconciler{
			statusManager:  chctrl.NewStatusManager(nil, cluster),
			Cluster:        cluster,
			ReplicaState:   states,
			schemaSync:     sync,
			unsyncedShards: map[int32]bool{},
		}
	}

	type admissionCase struct {
		obsolete            bool
		syncDisabled        bool
		initialized         bool
		defaultDBReplicated *bool // nil: the default database step failed
		databasesSynced     bool
		restored            bool
		admitted            bool
	}

	DescribeTable("decides which replicas may serve client traffic",
		func(c admissionCase) {
			id := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}
			if c.obsolete {
				id.Index = 2 // beyond the 2 desired replicas
			}

			sync := schemaSyncResult{
				defaultDBReplicated: map[v1.ClickHouseReplicaID]bool{},
				databasesSynced:     map[v1.ClickHouseReplicaID]bool{id: c.databasesSynced},
				restored:            map[v1.ClickHouseReplicaID]bool{id: c.restored},
			}
			if c.defaultDBReplicated != nil {
				sync.defaultDBReplicated[id] = *c.defaultDBReplicated
			}

			r := reconciler(!c.syncDisabled, map[v1.ClickHouseReplicaID]replicaState{id: replica(c.initialized)}, sync)
			Expect(r.trafficAdmission()).To(HaveKeyWithValue(id, c.admitted))
		},
		Entry("withdraws traffic from a replica scheduled for deletion",
			admissionCase{obsolete: true, initialized: true}),
		Entry("keeps traffic on an initialized replica",
			admissionCase{initialized: true, admitted: true}),
		Entry("admits every desired replica when sync is disabled",
			admissionCase{syncDisabled: true, admitted: true}),
		Entry("admits a replica whose populated default database stays non-Replicated",
			admissionCase{defaultDBReplicated: new(false), databasesSynced: true, restored: true, admitted: true}),
		Entry("holds a replica whose default database step failed",
			admissionCase{databasesSynced: true, restored: true}),
		Entry("holds a replica whose databases are not synced",
			admissionCase{defaultDBReplicated: new(true)}),
		Entry("holds a replica whose Keeper registration is not restored",
			admissionCase{defaultDBReplicated: new(true), databasesSynced: true}),
	)

	It("reports SchemaSyncDisabled even when the schema sync steps did not run", func(ctx context.Context) {
		r := reconciler(false, map[v1.ClickHouseReplicaID]replicaState{}, schemaSyncResult{})

		_, err := r.reconcileSyncCondition(ctx, log)
		Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(r.Cluster.Status.Conditions, v1.ClickHouseConditionTypeSchemaInSync)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Reason).To(Equal(v1.ClickHouseConditionSchemaSyncDisabled))
	})

	It("reports SchemaInSync without syncing databases to replicas already serving traffic", func(ctx context.Context) {
		serving := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
		r := reconciler(true, map[v1.ClickHouseReplicaID]replicaState{serving: replica(true)}, schemaSyncResult{
			defaultDBReplicated:    map[v1.ClickHouseReplicaID]bool{serving: true},
			databasesSynced:        map[v1.ClickHouseReplicaID]bool{},
			staleReplicasCleanedUp: true,
		})
		r.reachableReplicas = []v1.ClickHouseReplicaID{serving}

		_, err := r.reconcileSyncCondition(ctx, log)
		Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(r.Cluster.Status.Conditions, v1.ClickHouseConditionTypeSchemaInSync)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(v1.ClickHouseConditionReplicasInSync))
	})

	It("allows deleting every replica of a shard scaled to zero", func(ctx context.Context) {
		r := reconciler(true, map[v1.ClickHouseReplicaID]replicaState{{ShardID: 0, Index: 0}: replica(false)}, schemaSyncResult{})
		r.Cluster.Spec.Replicas = new(int32(0))
		r.commander = &commander{}

		_, err := r.reconcilePreScaleDownSync(ctx, log)
		Expect(err).NotTo(HaveOccurred())
		Expect(r.unsyncedShards).To(BeEmpty())
	})

	It("reports ReplicaRestorePending while a joining replica's Keeper registration is not restored", func(ctx context.Context) {
		joining := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}
		r := reconciler(true, map[v1.ClickHouseReplicaID]replicaState{joining: replica(false)}, schemaSyncResult{
			defaultDBReplicated:    map[v1.ClickHouseReplicaID]bool{joining: true},
			databasesSynced:        map[v1.ClickHouseReplicaID]bool{joining: true},
			restoreErrors:          map[v1.ClickHouseReplicaID]error{joining: errors.New("restore replica of default.t: readonly")},
			staleReplicasCleanedUp: true,
		})
		r.reachableReplicas = []v1.ClickHouseReplicaID{joining}

		_, err := r.reconcileSyncCondition(ctx, log)
		Expect(err).NotTo(HaveOccurred())

		cond := meta.FindStatusCondition(r.Cluster.Status.Conditions, v1.ClickHouseConditionTypeSchemaInSync)
		Expect(cond).NotTo(BeNil())
		Expect(cond.Reason).To(Equal(v1.ClickHouseConditionReplicaRestorePending))
		Expect(cond.Message).To(ContainSubstring(joining.String() + " (restore replica of default.t: readonly)"))

		By("truncating a restore error that does not fit a condition message")

		r.schemaSync.restoreErrors[joining] = errors.New(strings.Repeat("x", 64*1024))
		_, err = r.reconcileSyncCondition(ctx, log)
		Expect(err).NotTo(HaveOccurred())

		cond = meta.FindStatusCondition(r.Cluster.Status.Conditions, v1.ClickHouseConditionTypeSchemaInSync)
		Expect(cond).NotTo(BeNil())
		Expect(len(cond.Message)).To(BeNumerically("<=", 32*1024))
	})
})
