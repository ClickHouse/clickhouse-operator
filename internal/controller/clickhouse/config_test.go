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

	It("should use the pod hostname for self and internal hostnames for peers in remote servers", func() {
		tmpl := template.Must(template.New("").Parse(clusterConfigTemplateStr))

		for selfID := range ctx.Cluster.ReplicaIDs() {
			data, err := clusterConfigGenerator(tmpl, &ctx, selfID)
			Expect(err).ToNot(HaveOccurred())

			for id := range ctx.Cluster.ReplicaIDs() {
				if id == selfID {
					Expect(data).To(ContainSubstring("host: " + ctx.Cluster.HostnameByID(id)))
					Expect(data).NotTo(ContainSubstring("host: " + ctx.Cluster.InternalHostnameByID(id)))
				} else {
					Expect(data).To(ContainSubstring("host: " + ctx.Cluster.InternalHostnameByID(id)))
					Expect(data).NotTo(ContainSubstring("host: " + ctx.Cluster.HostnameByID(id)))
				}
			}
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
