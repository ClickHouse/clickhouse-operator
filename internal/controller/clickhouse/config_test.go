package clickhouse

import (
	"fmt"
	"strings"
	"text/template"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controller/keeper"
)

var _ = Describe("ConfigGenerator", func() {
	var ctx clickhouseReconciler

	BeforeEach(func() {
		ctx = clickhouseReconciler{
			Cluster: &v1.ClickHouseCluster{
				Name:      "test-cluster",
				Namespace: "test-namespace",
				Spec: v1.ClickHouseClusterSpec{
					Replicas:            new(int32(3)),
					Shards:              new(int32(2)),
					DataVolumeClaimSpec: &corev1.PersistentVolumeClaimSpec{},
					AdditionalVolumeClaimTemplates: []v1.PersistentVolumeClaimTemplate{
						{Name: "test1"},
						{Name: "test2"},
					},
					Settings: v1.ClickHouseSettings{
						Encryption: &v1.EncryptionSettings{
							PolicyName: "encrypted",
						},
						ExtraConfig: runtime.RawExtension{
							Raw: []byte(`{"test": "value"}`),
						},
						ExtraReloadableConfig: runtime.RawExtension{
							Raw: []byte(`{"reloadable": "value"}`),
						},
						ExtraUsersConfig: runtime.RawExtension{
							Raw: []byte(`{}`),
						},
					},
				},
				Status: v1.ClickHouseClusterStatus{
					Version: "25.12.1.1",
				},
			},
			keeper: v1.KeeperCluster{
				Spec: v1.KeeperClusterSpec{
					Replicas: new(int32(3)),
				},
			},
		}
	})

	for _, generator := range generators {
		It("should generate config: "+generator.Filename(), func() {
			Expect(generator.Enabled(&ctx)).To(BeTrue())
			data, err := generator.Generate(&ctx, v1.ClickHouseReplicaID{})
			Expect(err).ToNot(HaveOccurred())

			obj := map[any]any{}
			Expect(yaml.Unmarshal([]byte(data), &obj)).To(Succeed())
			Expect(findExposedEnvVars(obj)).To(BeEmpty(), "env vars should be hidden in preprocessed config")
		})
	}

	It("should generate valid disk encryption config", func() {
		var g configGenerator
		for _, generator := range generators {
			if generator.Filename() == "10-storage-jbod.yaml" {
				g = generator
				break
			}
		}

		Expect(g).ToNot(BeNil())

		cfg := struct {
			StorageConfiguration struct {
				Disks map[string]struct {
					Type, Disk, Path, Algorithm string
					KeyHex                      map[string]string `yaml:"key_hex"`
				} `yaml:"disks"`
				Policies map[string]struct {
					Volumes map[string]struct {
						Disk []string
					} `yaml:"volumes"`
				} `yaml:"policies"`
			} `yaml:"storage_configuration"`
		}{}

		Expect(g.Enabled(&ctx)).To(BeTrue())
		data, err := g.Generate(&ctx, v1.ClickHouseReplicaID{})
		Expect(err).ToNot(HaveOccurred())

		Expect(yaml.Unmarshal([]byte(data), &cfg)).To(Succeed())

		var (
			disks          []string
			encryptedDisks []string
		)
		for disk, conf := range cfg.StorageConfiguration.Disks {
			if strings.HasSuffix(disk, EncryptedDiskNameSuffix) {
				Expect(conf.Type).To(Equal("encrypted"))
				Expect(cfg.StorageConfiguration.Disks).To(HaveKey(strings.TrimSuffix(disk, EncryptedDiskNameSuffix)))
				encryptedDisks = append(encryptedDisks, disk)
			} else {
				Expect(cfg.StorageConfiguration.Disks).To(HaveKey(disk + EncryptedDiskNameSuffix))
				disks = append(disks, disk)
			}
		}

		Expect(cfg.StorageConfiguration.Policies[ctx.Cluster.Spec.Settings.Encryption.PolicyName].Volumes["main"].Disk).To(ConsistOf(encryptedDisks))
		Expect(cfg.StorageConfiguration.Policies["default"].Volumes["main"].Disk).To(ConsistOf(disks))
	})

	It("should use internal replica hostnames for remote servers", func() {
		data, err := clusterConfigGenerator(template.Must(template.New("").Parse(clusterConfigTemplateStr)), &ctx, v1.ClickHouseReplicaID{})
		Expect(err).ToNot(HaveOccurred())

		for id := range ctx.Cluster.ReplicaIDs() {
			Expect(data).To(ContainSubstring("host: " + ctx.Cluster.InternalHostnameByID(id)))
		}
	})

	DescribeTable("should render zookeeper nodes",
		func(external *v1.ExternalKeeperSpec, keeperTLS bool, port int32, expectedSecure int) {
			r := clickhouseReconciler{
				Cluster: ctx.Cluster.DeepCopy(),
				keeper: v1.KeeperCluster{
					Name:      "keeper",
					Namespace: "test-namespace",
					Spec: v1.KeeperClusterSpec{
						Replicas: new(int32(3)),
						Settings: v1.KeeperSettings{TLS: v1.ClusterTLSSpec{Enabled: keeperTLS}},
					},
				},
			}
			r.Cluster.Spec.ExternalKeeper = external

			hosts := r.keeper.Hostnames()
			if external != nil {
				hosts = []string{external.Nodes[0].Host, external.Nodes[1].Host}
			}

			data, err := clusterConfigGenerator(template.Must(template.New("").Parse(clusterConfigTemplateStr)), &r, v1.ClickHouseReplicaID{})
			Expect(err).ToNot(HaveOccurred())

			cfg := struct {
				Zookeeper struct {
					Nodes []struct {
						Host   string
						Port   int32
						Secure int
					}
				}
			}{}
			Expect(yaml.Unmarshal([]byte(data), &cfg)).To(Succeed())

			Expect(cfg.Zookeeper.Nodes).To(HaveLen(len(hosts)))

			for i, node := range cfg.Zookeeper.Nodes {
				Expect(node.Host).To(Equal(hosts[i]))
				Expect(node.Port).To(Equal(port))
				Expect(node.Secure).To(Equal(expectedSecure))
			}
		},
		Entry("from the KeeperCluster in plain text", nil, false, int32(keeper.PortNative), 0),
		Entry("from the KeeperCluster over TLS", nil, true, int32(keeper.PortNativeSecure), 1),
		Entry("from an external Keeper in plain text", &v1.ExternalKeeperSpec{
			TLS:   v1.ExternalKeeperTLSDisabled,
			Nodes: []v1.ExternalKeeperNode{{Host: "keeper-1.example.internal", Port: 9181}, {Host: "[fd00::2]", Port: 9181}},
		}, false, int32(9181), 0),
		Entry("from an external Keeper over TLS", &v1.ExternalKeeperSpec{
			TLS:   v1.ExternalKeeperTLSEnabled,
			Nodes: []v1.ExternalKeeperNode{{Host: "keeper-1.example.internal", Port: 9281}, {Host: "[fd00::2]", Port: 9281}},
		}, false, int32(9281), 1),
	)

	It("should set the internal hostname as the interserver HTTP host", func() {
		id := v1.ClickHouseReplicaID{ShardID: 1, Index: 2}
		data, err := networkConfigGenerator(template.Must(template.New("").Parse(networkConfigTemplateStr)), &ctx, id)
		Expect(err).ToNot(HaveOccurred())
		Expect(data).To(ContainSubstring("interserver_http_host: " + ctx.Cluster.InternalHostnameByID(id)))
	})

	It("should render multi-cluster Keeper peers when using keeperClusterRef", func() {
		r := clickhouseReconciler{
			Cluster: ctx.Cluster.DeepCopy(),
			keeper: v1.KeeperCluster{
				Name:      "keeper",
				Namespace: "test-namespace",
				Spec: v1.KeeperClusterSpec{
					Replicas:        new(int32(2)),
					ReplicaIDOffset: 3,
					ClusterDomain:   "k8s.dc2",
					ExternalPeers: []v1.ExternalKeeperPeer{
						{ID: 6, Host: "keeper-6.dc3", ClientPort: 9181},
						{ID: 0, Host: "keeper-0.dc1"},
					},
				},
			},
		}

		data, err := clusterConfigGenerator(template.Must(template.New("").Parse(clusterConfigTemplateStr)), &r, v1.ClickHouseReplicaID{})
		Expect(err).ToNot(HaveOccurred())

		cfg := struct {
			Zookeeper struct {
				Nodes []struct {
					Host   string
					Port   int32
					Secure int
				}
			}
		}{}
		Expect(yaml.Unmarshal([]byte(data), &cfg)).To(Succeed())

		Expect(cfg.Zookeeper.Nodes).To(Equal([]struct {
			Host   string
			Port   int32
			Secure int
		}{
			{Host: "keeper-keeper-3-0.keeper-keeper-headless.test-namespace.svc.k8s.dc2", Port: keeper.PortNative, Secure: 0},
			{Host: "keeper-keeper-4-0.keeper-keeper-headless.test-namespace.svc.k8s.dc2", Port: keeper.PortNative, Secure: 0},
			{Host: "keeper-0.dc1", Port: keeper.PortNative, Secure: 0},
			{Host: "keeper-6.dc3", Port: 9181, Secure: 0},
		}))
	})

	It("should merge local offsets and externalReplicas in remote_servers and macros", func() {
		r := clickhouseReconciler{
			Cluster: &v1.ClickHouseCluster{
				Name:      "langfuse",
				Namespace: "prod",
				Spec: v1.ClickHouseClusterSpec{
					Shards:          new(int32(1)),
					Replicas:        new(int32(1)),
					ShardIDOffset:   0,
					ReplicaIDOffset: 1,
					ClusterDomain:   "k8s.dc2",
					ExternalReplicas: []v1.ExternalClickHouseReplica{
						{Shard: 0, Replica: 0, Host: "langfuse-clickhouse-internal-0-0.prod.svc.k8s.dc1"},
						{Shard: 0, Replica: 2, Host: "langfuse-clickhouse-internal-0-2.prod.svc.k8s.dc3", Port: 9440, TLS: v1.ExternalReplicaTLSEnabled},
						{Shard: 1, Replica: 0, Host: "langfuse-clickhouse-internal-1-0.prod.svc.k8s.dc1", Port: 9001},
					},
				},
			},
			keeper: v1.KeeperCluster{
				Name:      "keeper",
				Namespace: "prod",
				Spec:      v1.KeeperClusterSpec{Replicas: new(int32(1))},
			},
		}

		localID := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}
		data, err := clusterConfigGenerator(template.Must(template.New("").Parse(clusterConfigTemplateStr)), &r, localID)
		Expect(err).ToNot(HaveOccurred())

		cfg := struct {
			Macros struct {
				Cluster string
				Shard   int32
				Replica int32
			}
			RemoteServers struct {
				Default struct {
					Shard []struct {
						InternalReplication bool `yaml:"internal_replication"`
						Replica             []struct {
							Host   string
							Port   int32
							Secure int
						}
					}
				}
			} `yaml:"remote_servers"`
		}{}
		Expect(yaml.Unmarshal([]byte(data), &cfg)).To(Succeed())

		Expect(cfg.Macros.Cluster).To(Equal(DefaultClusterName))
		Expect(cfg.Macros.Shard).To(BeEquivalentTo(0))
		Expect(cfg.Macros.Replica).To(BeEquivalentTo(1))

		Expect(cfg.RemoteServers.Default.Shard).To(HaveLen(2))
		Expect(cfg.RemoteServers.Default.Shard[0].Replica).To(Equal([]struct {
			Host   string
			Port   int32
			Secure int
		}{
			{Host: "langfuse-clickhouse-internal-0-0.prod.svc.k8s.dc1", Port: PortManagement, Secure: 0},
			{Host: "langfuse-clickhouse-internal-0-1.prod.svc.k8s.dc2", Port: PortManagement, Secure: 0},
			{Host: "langfuse-clickhouse-internal-0-2.prod.svc.k8s.dc3", Port: 9440, Secure: 1},
		}))
		Expect(cfg.RemoteServers.Default.Shard[1].Replica).To(Equal([]struct {
			Host   string
			Port   int32
			Secure int
		}{
			{Host: "langfuse-clickhouse-internal-1-0.prod.svc.k8s.dc1", Port: PortManagement, Secure: 0},
		}))
	})
})

func findExposedEnvVars(value any) []string {
	switch value := value.(type) {
	case map[any]any:
		env, ok := value["@from_env"]
		if !ok {
			var exposed []string
			for path, child := range value {
				for _, e := range findExposedEnvVars(child) {
					exposed = append(exposed, fmt.Sprintf("%v.%s", path, e))
				}
			}

			return exposed
		}

		if _, ok := value["@hide_in_preprocessed"]; !ok {
			return []string{fmt.Sprintf("%v", env)}
		}

	case []any:
		var exposed []string
		for i, child := range value {
			for _, e := range findExposedEnvVars(child) {
				exposed = append(exposed, fmt.Sprintf("%d.%s", i, e))
			}
		}

		return exposed
	}

	return nil
}

var _ = Describe("logTablesConfigGenerator", func() {
	var tmpl *template.Template

	BeforeEach(func() {
		tmpl = template.Must(template.New("").Parse(logTablesConfigTemplateStr))
	})

	generate := func(ttlDays *int32) string {
		r := &clickhouseReconciler{
			Cluster: &v1.ClickHouseCluster{
				Name: "test",
				Spec: v1.ClickHouseClusterSpec{
					Replicas: new(int32(1)),
					Settings: v1.ClickHouseSettings{SystemLogsTTLDays: ttlDays},
				},
			},
		}

		data, err := logTablesConfigGenerator(tmpl, r, v1.ClickHouseReplicaID{})
		Expect(err).ToNot(HaveOccurred())
		Expect(yaml.Unmarshal([]byte(data), &map[any]any{})).To(Succeed())

		return data
	}

	It("should render a TTL for every table when set", func() {
		data := generate(new(int32(30)))
		for _, table := range systemLogTables {
			Expect(data).To(ContainSubstring(table + ":"))
		}

		Expect(strings.Count(data, "ttl: event_date + INTERVAL 30 DAY DELETE")).To(Equal(len(systemLogTables)))
	})

	It("should render no TTL when unset", func() {
		Expect(generate(nil)).ToNot(ContainSubstring("ttl:"))
	})

	It("should render no TTL when explicitly disabled", func() {
		Expect(generate(new(int32(0)))).ToNot(ContainSubstring("ttl:"))
	})
})
