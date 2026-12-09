package v1alpha1

import (
	"slices"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
)

const testDefaultClusterDomain = "cluster.local"

func TestTypes(t *testing.T) {
	RegisterFailHandler(Fail)

	RunSpecs(t, "Types Suite")
}

var _ = Describe("KeeperCluster", func() {
	Describe("HostnameByID", func() {
		var keeper *KeeperCluster

		BeforeEach(func() {
			keeper = &KeeperCluster{
				Name:      "test",
				Namespace: "test-ns",
				Spec:      KeeperClusterSpec{},
			}
		})

		It("should use cluster.local when clusterDomain is empty", func() {
			keeper.Spec.ClusterDomain = ""
			hostname := keeper.HostnameByID(0)
			Expect(hostname).To(Equal("test-keeper-0-0.test-keeper-headless.test-ns.svc." + testDefaultClusterDomain))
		})

		It("should use custom cluster domain when specified", func() {
			keeper.Spec.ClusterDomain = "k8s.example.com"
			hostname := keeper.HostnameByID(0)
			Expect(hostname).To(Equal("test-keeper-0-0.test-keeper-headless.test-ns.svc.k8s.example.com"))
		})

		It("should use explicit cluster.local when specified", func() {
			keeper.Spec.ClusterDomain = testDefaultClusterDomain
			hostname := keeper.HostnameByID(1)
			Expect(hostname).To(Equal("test-keeper-1-0.test-keeper-headless.test-ns.svc." + testDefaultClusterDomain))
		})

		It("should handle complex domain with subdomains", func() {
			keeper.Spec.ClusterDomain = "internal.corp.example.com"
			hostname := keeper.HostnameByID(2)
			Expect(hostname).To(Equal("test-keeper-2-0.test-keeper-headless.test-ns.svc.internal.corp.example.com"))
		})
	})

	Describe("ReplicaIDs and ExternalPeers", func() {
		It("should apply replicaIDOffset to ReplicaIDs and Hostnames", func() {
			keeper := &KeeperCluster{
				Name:      "test",
				Namespace: "test-ns",
				Spec: KeeperClusterSpec{
					Replicas:        new(int32(2)),
					ReplicaIDOffset: 10,
					ClusterDomain:   "k8s.dc2",
					ExternalPeers: []ExternalKeeperPeer{
						{ID: 0, Host: "test-keeper-0-0.test-keeper-headless.test-ns.svc.k8s.dc1"},
					},
				},
			}

			Expect(slices.Collect(keeper.ReplicaIDs())).To(Equal([]KeeperReplicaID{10, 11}))
			Expect(keeper.Hostnames()).To(Equal([]string{
				"test-keeper-10-0.test-keeper-headless.test-ns.svc.k8s.dc2",
				"test-keeper-11-0.test-keeper-headless.test-ns.svc.k8s.dc2",
			}))
			Expect(keeper.IsExternalPeer(0)).To(BeTrue())
			Expect(keeper.IsExternalPeer(10)).To(BeFalse())
		})
	})
})

var _ = Describe("ClickHouseCluster", func() {
	DescribeTable("DatabaseSyncEnabled", func(value *bool, expected bool) {
		settings := ClickHouseSettings{EnableDatabaseSync: value}
		Expect(settings.DatabaseSyncEnabled()).To(Equal(expected))
	},
		Entry("defaults to enabled", nil, true),
		Entry("is explicitly enabled", new(true), true),
		Entry("is explicitly disabled", new(false), false),
	)

	Describe("KeeperClusterNamespacedName", func() {
		It("should default the keeper namespace to the ClickHouseCluster namespace", func() {
			cluster := &ClickHouseCluster{
				Name:      "test",
				Namespace: "clickhouse-ns",
				Spec: ClickHouseClusterSpec{
					KeeperClusterRef: &KeeperClusterReference{
						Name: "keeper",
					},
				},
			}

			Expect(cluster.KeeperClusterNamespacedName()).To(Equal(types.NamespacedName{
				Namespace: "clickhouse-ns",
				Name:      "keeper",
			}))
		})

		It("should use the explicit keeper namespace when provided", func() {
			cluster := &ClickHouseCluster{
				Name:      "test",
				Namespace: "clickhouse-ns",
				Spec: ClickHouseClusterSpec{
					KeeperClusterRef: &KeeperClusterReference{
						Name:      "keeper",
						Namespace: "keeper-ns",
					},
				},
			}

			Expect(cluster.KeeperClusterNamespacedName()).To(Equal(types.NamespacedName{
				Namespace: "keeper-ns",
				Name:      "keeper",
			}))
		})
	})

	Describe("HostnameByID", func() {
		var cluster *ClickHouseCluster

		BeforeEach(func() {
			cluster = &ClickHouseCluster{
				Name:      "test",
				Namespace: "test-ns",
				Spec:      ClickHouseClusterSpec{},
			}
		})

		It("should use cluster.local when clusterDomain is empty", func() {
			cluster.Spec.ClusterDomain = ""
			hostname := cluster.HostnameByID(ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(hostname).To(Equal("test-clickhouse-0-0-0.test-clickhouse-headless.test-ns.svc." + testDefaultClusterDomain))
		})

		It("should use custom cluster domain when specified", func() {
			cluster.Spec.ClusterDomain = "k8s.example.com"
			hostname := cluster.HostnameByID(ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(hostname).To(Equal("test-clickhouse-0-0-0.test-clickhouse-headless.test-ns.svc.k8s.example.com"))
		})

		It("should use explicit cluster.local when specified", func() {
			cluster.Spec.ClusterDomain = testDefaultClusterDomain
			hostname := cluster.HostnameByID(ClickHouseReplicaID{ShardID: 1, Index: 2})
			Expect(hostname).To(Equal("test-clickhouse-1-2-0.test-clickhouse-headless.test-ns.svc." + testDefaultClusterDomain))
		})

		It("should handle complex domain with subdomains", func() {
			cluster.Spec.ClusterDomain = "internal.corp.example.com"
			hostname := cluster.HostnameByID(ClickHouseReplicaID{ShardID: 0, Index: 1})
			Expect(hostname).To(Equal("test-clickhouse-0-1-0.test-clickhouse-headless.test-ns.svc.internal.corp.example.com"))
		})
	})

	Describe("InternalHostnameByID", func() {
		var cluster *ClickHouseCluster

		BeforeEach(func() {
			cluster = &ClickHouseCluster{
				Name:      "test",
				Namespace: "test-ns",
				Spec:      ClickHouseClusterSpec{},
			}
		})

		It("should use the internal service with the default cluster domain", func() {
			id := ClickHouseReplicaID{ShardID: 0, Index: 1}
			hostname := cluster.InternalHostnameByID(id)
			Expect(cluster.InternalServiceNameByReplicaID(id)).To(Equal("test-clickhouse-internal-0-1"))
			Expect(hostname).To(Equal("test-clickhouse-internal-0-1.test-ns.svc." + testDefaultClusterDomain))
		})

		It("should use a custom cluster domain", func() {
			cluster.Spec.ClusterDomain = "k8s.example.com"
			hostname := cluster.InternalHostnameByID(ClickHouseReplicaID{ShardID: 1, Index: 2})
			Expect(hostname).To(Equal("test-clickhouse-internal-1-2.test-ns.svc.k8s.example.com"))
		})
	})

	Describe("SpecificResourceName", func() {
		It("should add suffix", func() {
			cluster := ClickHouseCluster{Name: "test"}
			Expect(cluster.SpecificResourceName("suffix")).To(HaveSuffix("-suffix"))
		})

		It("should replace forbidden chars", func() {
			cluster := ClickHouseCluster{Name: "test.name"}
			Expect(cluster.SpecificResourceName("suffix")).To(Not(ContainSubstring(".")))
		})

		It("should truncate length", func() {
			name := "very-very.long.resource-name.that-longer-than-limit"
			suffix := "long-suffix-in-result"
			cluster := ClickHouseCluster{Name: name}
			res := cluster.SpecificResourceName(suffix)
			Expect(res).To(HaveLen(maxResourceNameLen), res)
			Expect(res).To(HaveSuffix(suffix), res)
		})
	})

	Describe("Multi-cluster offsets and ExternalReplicas", func() {
		It("should compute ShardIDs, ReplicaIndexes, ReplicaIDs, and obsolescence with offsets", func() {
			cluster := &ClickHouseCluster{
				Name:      "test",
				Namespace: "test-ns",
				Spec: ClickHouseClusterSpec{
					Shards:          new(int32(2)),
					Replicas:        new(int32(2)),
					ShardIDOffset:   1,
					ReplicaIDOffset: 10,
					ExternalReplicas: []ExternalClickHouseReplica{
						{Shard: 0, Replica: 0, Host: "ch-dc1-0-0"},
						{Shard: 1, Replica: 0, Host: "ch-dc1-1-0"},
					},
				},
			}

			Expect(slices.Collect(cluster.ShardIDs())).To(Equal([]int32{1, 2}))
			Expect(slices.Collect(cluster.ReplicaIndexes())).To(Equal([]int32{10, 11}))
			Expect(slices.Collect(cluster.ReplicaIDs())).To(Equal([]ClickHouseReplicaID{
				{ShardID: 1, Index: 10},
				{ShardID: 1, Index: 11},
				{ShardID: 2, Index: 10},
				{ShardID: 2, Index: 11},
			}))

			Expect(cluster.ShardObsolete(0)).To(BeTrue())
			Expect(cluster.ShardObsolete(1)).To(BeFalse())
			Expect(cluster.ShardObsolete(2)).To(BeFalse())
			Expect(cluster.ShardObsolete(3)).To(BeTrue())

			Expect(cluster.ReplicaObsolete(ClickHouseReplicaID{ShardID: 1, Index: 10})).To(BeFalse())
			Expect(cluster.ReplicaObsolete(ClickHouseReplicaID{ShardID: 1, Index: 9})).To(BeTrue())
			Expect(cluster.ReplicaObsolete(ClickHouseReplicaID{ShardID: 1, Index: 12})).To(BeTrue())
			Expect(cluster.ReplicaObsolete(ClickHouseReplicaID{ShardID: 0, Index: 10})).To(BeTrue())

			Expect(cluster.IsExternalReplica(ClickHouseReplicaID{ShardID: 0, Index: 0})).To(BeTrue())
			Expect(cluster.IsExternalReplica(ClickHouseReplicaID{ShardID: 1, Index: 0})).To(BeTrue())
			Expect(cluster.IsExternalReplica(ClickHouseReplicaID{ShardID: 1, Index: 10})).To(BeFalse())
		})
	})
})
