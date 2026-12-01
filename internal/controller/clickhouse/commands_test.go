package clickhouse

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/go-logr/zapr"
	"github.com/google/uuid"
	"github.com/moby/moby/api/types/container"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/network"
	"github.com/testcontainers/testcontainers-go/wait"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controller/keeper"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/test/supported"
)

const (
	testReplicas             int32 = 3
	keeperHostname                 = "test-keeper"
	clickhouseHostnameFormat       = "test-clickhouse-0-%d-0"
	testPassword                   = "test-password"
	testConfigRevision             = "test-revision-v1"
)

var (
	keeperImage     = "clickhouse/clickhouse-keeper:" + supported.Latest.Version()
	clickhouseImage = "clickhouse/clickhouse-server:" + supported.Latest.Version()
)

func generateKeeperConfig() *strings.Reader {
	return strings.NewReader(fmt.Sprintf(`listen_host: 0.0.0.0
keeper_server:
  tcp_port: %d
  server_id: 1
  log_storage_path: /var/lib/clickhouse/coordination/log
  snapshot_storage_path: /var/lib/clickhouse/coordination/snapshots
  raft_configuration:
    server:
      id: 1
      hostname: %s
      port: %d
`, keeper.PortNative, keeperHostname, keeper.PortInterserver))
}

func generateCHConfig(replica int32) *strings.Reader {
	replicas := make([]string, 0, testReplicas)
	for i := range testReplicas {
		replicas = append(replicas, fmt.Sprintf(`{"host": "%s", "port": %d}`,
			fmt.Sprintf(clickhouseHostnameFormat, i), PortNative))
	}

	return strings.NewReader(fmt.Sprintf(`macros:
  shard: 0
  replica: %d
zookeeper:
  node:
    host: %s
    port: %d
auxiliary_zookeepers:
  aux:
    node:
      host: %s
      port: %d
remote_servers:
  default:
    shard:
      replica: [%s]
named_collections:
  __operator:
    config_revision: %s
display_secrets_in_show_and_select: true
custom_settings_prefixes: custom_
`, replica, keeperHostname, keeper.PortNative, keeperHostname, keeper.PortNative, strings.Join(replicas, ","), testConfigRevision))
}

func generateUsersConfig() *strings.Reader {
	return strings.NewReader(fmt.Sprintf(`users:
  default:
    no_password
  operator:
    password: %s
    profile: __operator
    quota: default
    grants:
      query: GRANT ALL ON *.*
profiles:
  __operator:
    profile: default
    custom_operator_reload_revision: "'%s'"
`, testPassword, testConfigRevision))
}

var _ = Describe("commander", Ordered, Label("integration"), func() {
	var (
		chContainers    []testcontainers.Container
		testNetwork     *testcontainers.DockerNetwork
		cmd             *commander
		cache           *connCache
		startCHNode     func(ctx context.Context, i int32) testcontainers.Container
		refreshCHTarget func(ctx context.Context, ctr testcontainers.Container, i int32)
	)

	BeforeAll(func(ctx context.Context) {
		var err error

		By("creating Docker network")

		testNetwork, err = network.New(ctx)
		Expect(err).NotTo(HaveOccurred())

		DeferCleanup(func(ctx context.Context) {
			By("removing Docker network")

			_ = testNetwork.Remove(ctx)
		})

		By("starting ClickHouse Keeper")

		ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			Image: keeperImage,
			ConfigModifier: func(c *container.Config) {
				c.Hostname = keeperHostname
			},
			Env: map[string]string{
				"KEEPER_CONFIG": "/etc/clickhouse-keeper/keeper_config.yaml",
			},
			Networks: []string{testNetwork.Name},
			Files: []testcontainers.ContainerFile{
				{
					Reader:            generateKeeperConfig(),
					ContainerFilePath: "/etc/clickhouse-keeper/keeper_config.yaml",
					FileMode:          0o644,
				},
			},
			ExposedPorts: []string{strconv.FormatInt(keeper.PortNative, 10) + "/tcp"},
			WaitingFor:   wait.ForListeningPort(strconv.FormatInt(keeper.PortNative, 10) + "/tcp"),
			Started:      true,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx context.Context) {
			By("terminating ClickHouse Keeper")

			_ = ctr.Terminate(ctx, testcontainers.StopTimeout(time.Second))
		})

		chPort := strconv.FormatInt(PortNative, 10) + "/tcp"
		chHTTPPort := strconv.FormatInt(PortHTTP, 10) + "/tcp"
		addrs := map[v1.ClickHouseReplicaID]string{}
		cluster := v1.ClickHouseCluster{
			Name:      "test",
			Namespace: "default",
			Spec: v1.ClickHouseClusterSpec{
				Shards:   new(int32(1)),
				Replicas: new(testReplicas),
			},
		}

		// A stopped container keeps its disk but is remapped to a new host port on start.
		refreshCHTarget = func(ctx context.Context, ctr testcontainers.Container, i int32) {
			host, err := ctr.Host(ctx)
			Expect(err).NotTo(HaveOccurred())
			port, err := ctr.MappedPort(ctx, chPort)
			Expect(err).NotTo(HaveOccurred())

			addrs[v1.ClickHouseReplicaID{Index: i}] = net.JoinHostPort(host, port.Port())
		}

		startCHNode = func(ctx context.Context, i int32) testcontainers.Container {
			By(fmt.Sprintf("starting ClickHouse node %d", i))
			hostname := fmt.Sprintf(clickhouseHostnameFormat, i)
			ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				Image: clickhouseImage,
				ConfigModifier: func(c *container.Config) {
					c.Hostname = hostname
				},
				Networks: []string{testNetwork.Name},
				Files: []testcontainers.ContainerFile{
					{
						Reader:            generateCHConfig(i),
						ContainerFilePath: "/etc/clickhouse-server/config.d/test.yaml",
						FileMode:          0o644,
					},
					{
						Reader:            generateUsersConfig(),
						ContainerFilePath: "/etc/clickhouse-server/users.d/test.yaml",
						FileMode:          0o644,
					},
				},
				ExposedPorts: []string{chPort, chHTTPPort},
				WaitingFor:   wait.ForHTTP("/").WithPort(chHTTPPort).WithStartupTimeout(2 * time.Minute),
				Started:      true,
			})
			Expect(err).NotTo(HaveOccurred())

			refreshCHTarget(ctx, ctr, i)

			return ctr
		}

		for i := range testReplicas {
			chContainers = append(chContainers, startCHNode(ctx, i))
		}

		// Specs may replace chContainers entries; terminate whatever is present at teardown.
		DeferCleanup(func(ctx context.Context) {
			for i, ctr := range chContainers {
				By(fmt.Sprintf("terminating ClickHouse node %d", i))

				_ = ctr.Terminate(ctx, testcontainers.StopTimeout(time.Second))
			}
		})

		zapLogger := zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true))
		logf.SetLogger(zapr.NewLogger(zapLogger))
		logger := controllerutil.NewLogger(zapLogger)

		resolver := func(id v1.ClickHouseReplicaID) (string, error) {
			addr, ok := addrs[id]
			if !ok {
				return "", fmt.Errorf("no test container for replica %s", id)
			}

			return addr, nil
		}

		secret := &corev1.Secret{Data: map[string][]byte{SecretKeyManagementPassword: []byte(testPassword)}}
		cache = newConnCache()
		cmd = newCommander(logger, &cluster, secret, nil, resolver, nil, cache)

		DeferCleanup(func() {
			cache.Close(logger)
		})
	})

	It("should probe version and config revision in a single query", func(ctx context.Context) {
		for id := range cmd.cluster.ReplicaIDs() {
			Eventually(func(g Gomega) {
				probe, err := cmd.Probe(ctx, id)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(probe.Version).To(MatchRegexp(`^\d+\.\d+\.\d+\.\d+$`))
				g.Expect(probe.ReloadConfigRevision).To(Equal(testConfigRevision))
				g.Expect(probe.UsersReloadConfigRevision).To(Equal(testConfigRevision))
			}, "1m", "100ms").Should(Succeed())
		}
	})

	It("preserves a non-empty Atomic default instead of dropping it", func(ctx context.Context) {
		id0 := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}

		By("seeding a table into the Atomic default database")

		conn, err := cmd.getConn(id0)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Exec(ctx, `CREATE TABLE default.seed (id UInt64) ENGINE=MergeTree ORDER BY id`)).To(Succeed())
		Expect(conn.Exec(ctx, `INSERT INTO default.seed SELECT number FROM numbers(10)`)).To(Succeed())

		By("running EnsureDefaultDatabaseEngine")

		// A non-empty Atomic `default` must not be dropped: the cluster reports SchemaInSync=False until the user resolves it.
		replicated, err := cmd.EnsureReplicaDefaultDatabaseEngine(ctx, cmd.log, id0)
		Expect(err).NotTo(HaveOccurred())
		Expect(replicated).To(BeFalse())

		By("verifying default database is still Atomic and the seeded table survived")

		var engine string
		Expect(conn.QueryRow(ctx, `SELECT engine FROM system.databases WHERE name='default'`).Scan(&engine)).To(Succeed())
		Expect(engine).To(Equal("Atomic"))

		var count uint64
		Expect(conn.QueryRow(ctx, `SELECT count() FROM default.seed`).Scan(&count)).To(Succeed())
		Expect(count).To(Equal(uint64(10)))

		By("dropping the seed table so the default database is empty again")

		Expect(conn.Exec(ctx, `DROP TABLE default.seed SYNC`)).To(Succeed())
	})

	It("converts default database from Atomic to Replicated", func(ctx context.Context) {
		By("running EnsureDefaultDatabaseEngine")

		for id := range cmd.cluster.ReplicaIDs() {
			replicated, err := cmd.EnsureReplicaDefaultDatabaseEngine(ctx, cmd.log, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(replicated).To(BeTrue())
		}

		By("verifying default database is now Replicated")

		for id := range cmd.cluster.ReplicaIDs() {
			dbs, err := cmd.Databases(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(dbs).To(HaveKey("default"))
			Expect(dbs["default"].IsReplicated).To(BeTrue())
			Expect(dbs["default"].UUID).To(Equal(uuid.NewSHA1(uuid.Nil, []byte(cmd.cluster.SpecificName())).String()))
		}
	})

	It("replicates databases to all replicas", func(ctx context.Context) {
		By("creating replicated database on replica 0")

		id0 := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
		dbUUID := uuid.New().String()
		q := `CREATE DATABASE testdb UUID '%s' ENGINE=Replicated('/clickhouse/databases/testdb', '{shard}', '{replica}')`
		conn, err := cmd.getConn(id0)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Exec(ctx, fmt.Sprintf(q, dbUUID))).To(Succeed())

		dbs, err := cmd.Databases(ctx, id0)
		Expect(err).NotTo(HaveOccurred())
		Expect(dbs).To(HaveKey("default"))
		Expect(dbs).To(HaveKeyWithValue("testdb", databaseDescriptor{
			Name:         "testdb",
			EngineFull:   "Replicated('/clickhouse/databases/testdb', '{shard}', '{replica}')",
			UUID:         dbUUID,
			IsReplicated: true,
		}))

		// Create on other replicas with same UUID/engine
		for id := range cmd.cluster.ReplicaIDs() {
			Expect(cmd.CreateDatabases(ctx, cmd.log, id, dbs)).To(Succeed())
			newDBs, err := cmd.Databases(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(newDBs).To(Equal(dbs))
		}
	})

	It("takes the database list from the source replicas only", func(ctx context.Context) {
		source := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
		stale := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}

		By("leaving a database on a replica that is not a source")

		connStale, err := cmd.getConn(stale)
		Expect(err).NotTo(HaveOccurred())
		Expect(connStale.Exec(ctx, "CREATE DATABASE orphan ENGINE=Replicated('/clickhouse/databases/orphan', '{shard}', '{replica}')")).To(Succeed())

		DeferCleanup(func(ctx context.Context) {
			Expect(connStale.Exec(ctx, "DROP DATABASE orphan SYNC")).To(Succeed())
		})

		all := slices.Collect(cmd.cluster.ReplicaIDs())
		Expect(cmd.SyncDatabases(ctx, cmd.log, []v1.ClickHouseReplicaID{source}, all)).To(HaveLen(len(all)))

		for _, id := range all {
			dbs, err := cmd.Databases(ctx, id)
			Expect(err).NotTo(HaveOccurred())

			if id == stale {
				Expect(dbs).To(HaveKey("orphan"), "a target keeps databases the sources do not have")
			} else {
				Expect(dbs).NotTo(HaveKey("orphan"), "a database only a non-source replica has must not be propagated")
			}
		}
	})

	It("reports no target synced while a source cannot be listed", func(ctx context.Context) {
		source := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
		unlisted := v1.ClickHouseReplicaID{ShardID: 0, Index: testReplicas}
		target := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}

		conn0, err := cmd.getConn(source)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn0.Exec(ctx, "CREATE DATABASE partial ENGINE=Replicated('/clickhouse/databases/partial', '{shard}', '{replica}')")).To(Succeed())

		DeferCleanup(func(ctx context.Context) {
			for _, id := range []v1.ClickHouseReplicaID{source, target} {
				conn, err := cmd.getConn(id)
				Expect(err).NotTo(HaveOccurred())
				Expect(conn.Exec(ctx, "DROP DATABASE IF EXISTS partial SYNC")).To(Succeed())
			}
		})

		Expect(cmd.SyncDatabases(ctx, cmd.log, []v1.ClickHouseReplicaID{source, unlisted}, []v1.ClickHouseReplicaID{target})).To(BeEmpty())

		dbs, err := cmd.Databases(ctx, target)
		Expect(err).NotTo(HaveOccurred())
		Expect(dbs).To(HaveKey("partial"), "databases of the listed sources are still created")
	})

	It("recovers a replica whose Keeper metadata outlived its volume", func(ctx context.Context) {
		id0 := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
		victim := v1.ClickHouseReplicaID{ShardID: 0, Index: 1}

		By("putting a replicated table with rows into testdb so table-level replica znodes exist")

		conn0, err := cmd.getConn(id0)
		Expect(err).NotTo(HaveOccurred())
		Expect(conn0.Exec(ctx, "CREATE TABLE testdb.probe (id UInt64) ENGINE = ReplicatedMergeTree ORDER BY id")).To(Succeed())
		Expect(conn0.Exec(ctx, "INSERT INTO testdb.probe SELECT number FROM numbers(100)")).To(Succeed())

		By("discarding the replica's container and disk while its metadata stays in Keeper")

		Expect(chContainers[victim.Index].Terminate(ctx)).To(Succeed())
		cache.EvictReplica(cmd.cluster.NamespacedName(), victim, cmd.log)

		By("bringing the replica back empty under the same name")

		chContainers[victim.Index] = startCHNode(ctx, victim.Index)

		Eventually(func() (map[string]databaseDescriptor, error) {
			return cmd.Databases(ctx, victim)
		}, "2m", "2s").ShouldNot(HaveKey("testdb"))

		By("converting the fresh replica's default database first, as the reconcile does")

		Eventually(func() (bool, error) {
			return cmd.EnsureReplicaDefaultDatabaseEngine(ctx, cmd.log, victim)
		}, "2m", "5s").Should(BeTrue())

		By("letting database sync rebuild it, which has to drop the stale metadata first")

		all := slices.Collect(cmd.cluster.ReplicaIDs())
		sources := slices.DeleteFunc(slices.Clone(all), func(id v1.ClickHouseReplicaID) bool { return id == victim })
		Eventually(func() map[v1.ClickHouseReplicaID]bool {
			return cmd.SyncDatabases(ctx, cmd.log, sources, all)
		}, "3m", "5s").Should(HaveLen(len(all)))

		dbs, err := cmd.Databases(ctx, victim)
		Expect(err).NotTo(HaveOccurred())
		Expect(dbs).To(HaveKey("testdb"))

		By("checking the table and its rows came back through the replicated DDL log")

		connV, err := cmd.getConn(victim)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() (uint64, error) {
			var n uint64
			if err := connV.QueryRow(ctx, "SELECT count() FROM testdb.probe").Scan(&n); err != nil {
				return 0, fmt.Errorf("count probe rows: %w", err)
			}

			return n, nil
		}, "2m", "2s").Should(Equal(uint64(100)))
	})

	It("should sync all replicas in shard", func(ctx context.Context) {
		By("creating test tables")

		conn, err := cmd.getConn(v1.ClickHouseReplicaID{ShardID: 0, Index: 0})
		Expect(err).NotTo(HaveOccurred())
		Expect(conn.Exec(ctx, `CREATE TABLE testdb.test (id UInt64) ENGINE=ReplicatedMergeTree ORDER BY id`)).To(Succeed())
		Expect(conn.Exec(ctx, `INSERT INTO testdb.test SELECT number FROM numbers(10)`)).To(Succeed())

		auxCtx := clickhouse.Context(ctx, clickhouse.WithSettings(clickhouse.Settings{"database_replicated_allow_replicated_engine_arguments": 3}))
		Expect(conn.Exec(auxCtx, `CREATE TABLE testdb.aux (id UInt64)
			ENGINE=ReplicatedMergeTree('aux:/clickhouse/tables/{uuid}/{shard}', '{replica}') ORDER BY id`)).To(Succeed())
		Expect(conn.Exec(ctx, `INSERT INTO testdb.aux SELECT number FROM numbers(10)`)).To(Succeed())

		By("syncing shard")
		Eventually(func() error {
			err := cmd.SyncShard(ctx, cmd.log, 0)
			if err != nil {
				By(fmt.Sprintf("retrying sync shard error: %v", err))
			}

			return err
		}, "5s", "100ms").To(Succeed())

		var count uint64
		for id := range cmd.cluster.ReplicaIDs() {
			By(fmt.Sprintf("verifying data is replicated to replica %d", id.Index))

			conn, err := cmd.getConn(id)
			Expect(err).NotTo(HaveOccurred())

			row := conn.QueryRow(ctx, `SELECT count() FROM testdb.test`)
			Expect(row.Err()).ToNot(HaveOccurred())
			Expect(row.Scan(&count)).To(Succeed())
			Expect(count).To(Equal(uint64(10)))
		}
	})

	It("should evict a single replica connection from the cache", func(_ context.Context) {
		id := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}

		_, err := cmd.getConn(id)
		Expect(err).NotTo(HaveOccurred())
		Expect(cmd.entry.conns).To(HaveKey(id))

		cache.EvictReplica(cmd.cluster.NamespacedName(), id, cmd.log)
		Expect(cmd.entry.conns).NotTo(HaveKey(id))
	})

	Describe("CleanupDatabaseReplicas", Ordered, func() {
		It("should do nothing if nothing changed", func(ctx context.Context) {
			Expect(cmd.CleanupDatabaseReplicas(ctx, cmd.log, map[v1.ClickHouseReplicaID]struct{}{})).To(Succeed())
		})

		It("should ignore replicated databases whose shard and replica names the operator did not choose", func(ctx context.Context) {
			// system.clusters lists every Replicated database on the server, including ones created by
			// users with their own shard and replica names, next to the static clusters from
			// remote_servers whose names are empty. None of those parse as replica numbers.
			id0 := v1.ClickHouseReplicaID{ShardID: 0, Index: 0}
			conn, err := cmd.getConn(id0)
			Expect(err).NotTo(HaveOccurred())
			Expect(conn.Exec(ctx, "CREATE DATABASE named ENGINE = Replicated('/clickhouse/databases/named', 'shard-a', 'replica-b')")).To(Succeed())

			DeferCleanup(func(ctx context.Context) {
				Expect(conn.Exec(ctx, "DROP DATABASE named SYNC")).To(Succeed())
			})

			Expect(cmd.CleanupDatabaseReplicas(ctx, cmd.log, map[v1.ClickHouseReplicaID]struct{}{})).To(Succeed())
		})

		It("should do nothing if still active", func(ctx context.Context) {
			*cmd.cluster.Spec.Replicas = testReplicas - 1
			err := cmd.CleanupDatabaseReplicas(ctx, cmd.log, map[v1.ClickHouseReplicaID]struct{}{})
			Expect(err.Error()).To(ContainSubstring("not cleaned up"))
		})

		It("should do nothing if not in sync", func(ctx context.Context) {
			Expect(chContainers[len(chContainers)-1].Stop(ctx, new(time.Nanosecond))).To(Succeed())
			Eventually(func() uint64 {
				_, conn, err := cmd.getAnyConn(ctx)
				Expect(err).ToNot(HaveOccurred())

				row := conn.QueryRow(ctx, `SELECT COUNT(DISTINCT host_name) FROM system.clusters WHERE is_active`)
				Expect(row.Err()).ToNot(HaveOccurred())

				var activeCount uint64
				Expect(row.Scan(&activeCount)).To(Succeed())

				return activeCount
			}, "1m", "1s").To(Equal(uint64(testReplicas - 1)))

			err := cmd.CleanupDatabaseReplicas(ctx, cmd.log, map[v1.ClickHouseReplicaID]struct{}{
				{Index: testReplicas - 1}: {},
			})
			Expect(err.Error()).To(ContainSubstring("not cleaned up"))
		})

		It("should cleanup outdated replica", func(ctx context.Context) {
			Expect(cmd.CleanupDatabaseReplicas(ctx, cmd.log, map[v1.ClickHouseReplicaID]struct{}{})).To(Succeed())
			_, conn, err := cmd.getAnyConn(ctx)
			Expect(err).ToNot(HaveOccurred())

			row := conn.QueryRow(ctx, `SELECT MAX(total_replicas) FROM system.database_replicas`)
			Expect(row.Err()).ToNot(HaveOccurred())

			var count uint32
			Expect(row.Scan(&count)).To(Succeed())
			Expect(count).To(Equal(uint32(testReplicas - 1)))

			By("verifying the table-level replica registration is dropped together with the database-level one")

			row = conn.QueryRow(ctx, `SELECT toUInt32(MAX(total_replicas)) FROM system.replicas`)
			Expect(row.Err()).ToNot(HaveOccurred())
			Expect(row.Scan(&count)).To(Succeed())
			Expect(count).To(Equal(uint32(testReplicas - 1)))
		})
	})

	Describe("replica rejoin after deregistration", Ordered, func() {
		var victim v1.ClickHouseReplicaID

		BeforeEach(func() {
			victim = v1.ClickHouseReplicaID{ShardID: 0, Index: testReplicas - 1}
		})

		It("restores a deregistered replica that kept its volume", func(ctx context.Context) {
			By("inserting rows on the survivors while the replica is deregistered and down")

			conn0, err := cmd.getConn(v1.ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(err).NotTo(HaveOccurred())
			Expect(conn0.Exec(ctx, `INSERT INTO testdb.test SELECT number + 10 FROM numbers(10)`)).To(Succeed())

			By("scaling back up and restarting the replica with its retained disk")

			*cmd.cluster.Spec.Replicas = testReplicas

			Expect(chContainers[victim.Index].Start(ctx)).To(Succeed())
			refreshCHTarget(ctx, chContainers[victim.Index], victim.Index)
			cache.EvictReplica(cmd.cluster.NamespacedName(), victim, cmd.log)

			Eventually(func() (replicaProbe, error) {
				return cmd.Probe(ctx, victim)
			}, "2m", "2s").ShouldNot(BeZero())

			By("restoring the database and table registrations")

			Eventually(func(g Gomega) {
				g.Expect(cmd.RestoreReplica(ctx, cmd.log, victim)).To(Succeed())

				var databaseReplicas, tableReplicas uint32
				g.Expect(conn0.QueryRow(ctx, `SELECT toUInt32(count()) FROM system.clusters WHERE cluster = 'testdb'`).Scan(&databaseReplicas)).To(Succeed())
				g.Expect(databaseReplicas).To(Equal(uint32(testReplicas)))
				g.Expect(conn0.QueryRow(ctx, `SELECT toUInt32(MIN(total_replicas)) FROM system.replicas`).Scan(&tableReplicas)).To(Succeed())
				g.Expect(tableReplicas).To(Equal(uint32(testReplicas)))
			}, "2m", "2s").Should(Succeed())

			By("verifying the replica reuses its local data and serves every row exactly once")

			connV, err := cmd.getConn(victim)
			Expect(err).NotTo(HaveOccurred())

			Eventually(func(g Gomega) {
				g.Expect(cmd.SyncReplica(ctx, cmd.log, victim)).To(BeEmpty())

				var n uint64
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM testdb.test`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(20)))
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM testdb.probe`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(100)))
			}, "2m", "2s").Should(Succeed())
		})

		It("recovers a replica rebuilt from an empty volume after a half-done deregistration", func(ctx context.Context) {
			conn0, err := cmd.getConn(v1.ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(err).NotTo(HaveOccurred())

			By("creating a second database whose table the replica holds, to be recreated through the database sync")

			for id := range cmd.cluster.ReplicaIDs() {
				conn, err := cmd.getConn(id)
				Expect(err).NotTo(HaveOccurred())
				Expect(conn.Exec(ctx, "CREATE DATABASE leakdb ENGINE=Replicated('/clickhouse/databases/leakdb', '{shard}', '{replica}')")).To(Succeed())
			}

			Expect(conn0.Exec(ctx, "CREATE TABLE leakdb.t (id UInt64) ENGINE = ReplicatedMergeTree ORDER BY id")).To(Succeed())
			Expect(conn0.Exec(ctx, "INSERT INTO leakdb.t SELECT number FROM numbers(30)")).To(Succeed())
			Eventually(func() []error {
				return cmd.SyncReplica(ctx, cmd.log, victim)
			}, "1m", "2s").Should(BeEmpty())

			By("stopping the replica and dropping only its database-level registration, leaking the table-level one")

			Expect(chContainers[victim.Index].Stop(ctx, new(time.Nanosecond))).To(Succeed())
			cache.EvictReplica(cmd.cluster.NamespacedName(), victim, cmd.log)

			for _, db := range []string{"default", "testdb", "leakdb"} {
				Eventually(func() error {
					return conn0.Exec(ctx, fmt.Sprintf("SYSTEM DROP DATABASE REPLICA '%d|%d' FROM DATABASE `%s`", victim.ShardID, victim.Index, db))
				}, "1m", "2s").Should(Succeed())
			}

			var leaked uint32

			row := conn0.QueryRow(ctx, `SELECT toUInt32(MAX(total_replicas)) FROM system.replicas`)
			Expect(row.Err()).NotTo(HaveOccurred())
			Expect(row.Scan(&leaked)).To(Succeed())
			Expect(leaked).To(Equal(uint32(testReplicas)), "table-level replica registration should be leaked")

			By("bringing the replica back with an empty volume")

			Expect(chContainers[victim.Index].Terminate(ctx)).To(Succeed())
			chContainers[victim.Index] = startCHNode(ctx, victim.Index)

			Eventually(func() (map[string]databaseDescriptor, error) {
				return cmd.Databases(ctx, victim)
			}, "2m", "2s").ShouldNot(HaveKey("testdb"))

			By("creating the database while the stale table registrations are still in Keeper, as when the proactive drop fails")

			Eventually(func() (bool, error) {
				return cmd.EnsureReplicaDefaultDatabaseEngine(ctx, cmd.log, victim)
			}, "2m", "5s").Should(BeTrue())

			peerDatabases, err := cmd.Databases(ctx, v1.ClickHouseReplicaID{ShardID: 0, Index: 0})
			Expect(err).NotTo(HaveOccurred())
			Expect(peerDatabases).To(HaveKey("testdb"))

			connV, err := cmd.getConn(victim)
			Expect(err).NotTo(HaveOccurred())
			Expect(connV.Exec(ctx, fmt.Sprintf("CREATE DATABASE testdb UUID '%s' ENGINE = %s",
				peerDatabases["testdb"].UUID, peerDatabases["testdb"].EngineFull))).To(Succeed())

			By("creating the second database through the database sync, which drops its stale table registrations first")

			sources := slices.DeleteFunc(slices.Collect(cmd.cluster.ReplicaIDs()), func(id v1.ClickHouseReplicaID) bool { return id == victim })
			Expect(cmd.SyncDatabases(ctx, cmd.log, sources, []v1.ClickHouseReplicaID{victim})).To(HaveKeyWithValue(victim, true))

			Eventually(func(g Gomega) {
				var n uint64
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM leakdb.t`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(30)))
			}, "2m", "2s").Should(Succeed())

			By("restoring the joining replica as the reconcile does")

			Eventually(func() error {
				return cmd.RestoreReplica(ctx, cmd.log, victim)
			}, "3m", "5s").Should(Succeed())

			By("verifying the previously wedged tables replicate to the fresh replica")

			Eventually(func(g Gomega) {
				g.Expect(cmd.SyncReplica(ctx, cmd.log, victim)).To(BeEmpty())

				var n uint64
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM testdb.test`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(20)))
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM testdb.probe`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(100)))
				g.Expect(connV.QueryRow(ctx, `SELECT count() FROM testdb.aux`).Scan(&n)).To(Succeed())
				g.Expect(n).To(Equal(uint64(10)))
			}, "2m", "2s").Should(Succeed())

			By("verifying the replica re-registered at both levels")

			var registered uint32

			row = conn0.QueryRow(ctx, `SELECT toUInt32(MIN(total_replicas)) FROM system.replicas`)
			Expect(row.Err()).NotTo(HaveOccurred())
			Expect(row.Scan(&registered)).To(Succeed())
			Expect(registered).To(Equal(uint32(testReplicas)))
		})
	})
})

var _ = Describe("connCache", func() {
	var (
		log controllerutil.Logger
		key types.NamespacedName
	)

	BeforeEach(func() {
		log = controllerutil.NewLogger(zap.NewRaw(zap.WriteTo(GinkgoWriter), zap.UseDevMode(true)))
		key = types.NamespacedName{Namespace: "default", Name: "cached"}
	})

	It("should expose entries read-only through TryGet", func() {
		cache := newConnCache()

		_, ok := cache.TryGet(key, "hash-a")
		Expect(ok).To(BeFalse(), "TryGet must not create entries")

		entry := cache.Get(key, "hash-a", log)
		current, ok := cache.TryGet(key, "hash-a")
		Expect(ok).To(BeTrue())
		Expect(current).To(BeIdenticalTo(entry))

		_, ok = cache.TryGet(key, "hash-b")
		Expect(ok).To(BeFalse(), "rotated credentials must not match")

		current, ok = cache.TryGet(key, "hash-a")
		Expect(ok).To(BeTrue())
		Expect(current).To(BeIdenticalTo(entry), "TryGet must not rotate the entry")
	})

	It("should refuse dialing through a closed entry", func() {
		cache := newConnCache()
		stale := cache.Get(key, "hash-a", log)

		By("rotating the credentials while the stale entry is still held")

		fresh := cache.Get(key, "hash-b", log)
		Expect(fresh).NotTo(BeIdenticalTo(stale))

		_, err := stale.Conn(v1.ClickHouseReplicaID{}, "10.0.0.1:9001", func() (clickhouse.Conn, error) {
			Fail("a closed entry must not dial")
			return nil, nil
		})
		Expect(err).To(MatchError("connection cache entry is closed"))
	})
})
