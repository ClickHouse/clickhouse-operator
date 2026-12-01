package clickhouse

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	chproto "github.com/ClickHouse/ch-go/proto"
	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

const (
	listDatabasesQuery = `SELECT name, engine_full, uuid, engine = 'Replicated' AS is_replicated
FROM system.databases
WHERE
	engine NOT IN ('Atomic', 'Lazy', 'SQLite', 'Ordinary', 'Memory')
SETTINGS
	format_display_secrets_in_show_and_select=1`
	// system.clusters also lists static clusters from remote_servers and Replicated databases with
	// names the operator did not choose; their shard and replica names are empty or non-numeric.
	// toInt32OrNull keeps the cast from throwing on those rows, and the NULL filter drops them, so
	// only replicas that the operator itself numbered are considered for cleanup.
	listStaleDatabaseReplicasQuery = `SELECT
	database,
	shard_id,
	replica_id,
	sum(is_active)::Bool AS is_active
FROM (
	SELECT
		cluster as database,
		toInt32OrNull(database_shard_name) AS shard_id,
		toInt32OrNull(database_replica_name) AS replica_id,
		is_active
	FROM clusterAllReplicas(default, system.clusters)
	WHERE shard_id IS NOT NULL AND replica_id IS NOT NULL AND (shard_id >= ? OR replica_id >= ?)
)
GROUP BY database, shard_id, replica_id
SETTINGS skip_unavailable_shards=1`
	createDefaultDatabaseQuery = `CREATE DATABASE IF NOT EXISTS default UUID ?
		ENGINE=Replicated('/clickhouse/databases/default', '{shard}', '{replica}')`
	databaseReplicasQuery = `SELECT database, '' AS table, 'default' AS zookeeper_name, replica_path FROM system.database_replicas`
	// A table that lost its replica path is readonly.
	readonlyTableReplicasQuery = `SELECT database, table, zookeeper_name, replica_path FROM system.replicas WHERE is_readonly`
	// system.zookeeper reads a single Keeper per query.
	zookeeperChildrenQuery = `SELECT path, name, ctime FROM system.zookeeper WHERE zookeeperName = ? AND path IN ?`
	tableReplicasQuery     = `SELECT database, table, zookeeper_name, zookeeper_path FROM system.replicas WHERE database IN ?`
	localTablesQuery       = `SELECT database, name FROM system.tables WHERE database IN ?`
)

type databaseDescriptor struct {
	Name         string `ch:"name"`
	EngineFull   string `ch:"engine_full"`
	UUID         string `ch:"uuid"`
	IsReplicated bool   `ch:"is_replicated"`
}

// replicaResolver returns the host:port address of the replica management endpoint.
type replicaResolver func(id v1.ClickHouseReplicaID) (string, error)

// replicaPeerFilter reports whether a replica can resolve Keeper paths of its shard's tables for its peers.
type replicaPeerFilter func(id v1.ClickHouseReplicaID) bool

type replicaRegistration struct {
	Database      string `ch:"database"`
	Table         string `ch:"table"`
	ZookeeperName string `ch:"zookeeper_name"`
	ReplicaPath   string `ch:"replica_path"`
}

// znode is a node of the default or an auxiliary Keeper.
type znode struct {
	Keeper string `ch:"zookeeper_name"`
	Path   string `ch:"zookeeper_path"`
}

func (r replicaRegistration) String() string {
	if r.Table == "" {
		return r.Database
	}

	return r.Database + "." + r.Table
}

type commander struct {
	log      controllerutil.Logger
	cluster  *v1.ClickHouseCluster
	auth     clickhouse.Auth
	dialer   controllerutil.DialContextFunc
	resolver replicaResolver
	peers    replicaPeerFilter

	entry *connCacheEntry
}

// newObservingCommander wraps the current cache entry without mutating the cache; false when the entry is missing or rotated.
func newObservingCommander(log controllerutil.Logger, cluster *v1.ClickHouseCluster, secret *corev1.Secret, dialer controllerutil.DialContextFunc, cache *connCache) (*commander, bool) {
	credHash, _ := controllerutil.DeepHashObject(secret.Data[SecretKeyManagementPassword])

	entry, ok := cache.TryGet(cluster.NamespacedName(), credHash)
	if !ok {
		return nil, false
	}

	return &commander{
		log:      log.Named("commander"),
		entry:    entry,
		cluster:  cluster,
		dialer:   dialer,
		resolver: entry.Addr,
		auth: clickhouse.Auth{
			Username: OperatorManagementUsername,
			Password: string(secret.Data[SecretKeyManagementPassword]),
		},
	}, true
}

func newCommander(
	log controllerutil.Logger,
	cluster *v1.ClickHouseCluster,
	secret *corev1.Secret,
	dialer controllerutil.DialContextFunc,
	resolver replicaResolver,
	peers replicaPeerFilter,
	cache *connCache,
) *commander {
	log = log.Named("commander")
	credHash, _ := controllerutil.DeepHashObject(secret.Data[SecretKeyManagementPassword])

	return &commander{
		log:      log,
		entry:    cache.Get(cluster.NamespacedName(), credHash, log),
		cluster:  cluster,
		dialer:   dialer,
		resolver: resolver,
		peers:    peers,
		auth: clickhouse.Auth{
			Username: OperatorManagementUsername,
			Password: string(secret.Data[SecretKeyManagementPassword]),
		},
	}
}

type replicaProbe struct {
	Version                   string
	ReloadConfigRevision      string
	UsersReloadConfigRevision string
}

func (p replicaProbe) Reloaded(rev string) bool {
	return p.ReloadConfigRevision == rev && p.UsersReloadConfigRevision == rev
}

// Probe reads the replica server version and the latest applied reload-safe config revision.
func (cmd *commander) Probe(ctx context.Context, id v1.ClickHouseReplicaID) (replicaProbe, error) {
	conn, err := cmd.getConn(id)
	if err != nil {
		return replicaProbe{}, fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	var probe replicaProbe

	row := conn.QueryRow(ctx,
		"SELECT version(),"+
			" ifNull((SELECT collection[?] FROM system.named_collections WHERE name = ?), ''),"+
			" ifNull((SELECT trim(BOTH '''' FROM value) FROM system.settings_profile_elements WHERE profile_name = ? AND setting_name = ?), '')"+
			" SETTINGS format_display_secrets_in_show_and_select=1",
		OperatorConfigRevisionField, OperatorNamedCollectionName,
		OperatorSettingsProfileName, OperatorReloadMarkerSettingName,
	)
	if err := row.Scan(&probe.Version, &probe.ReloadConfigRevision, &probe.UsersReloadConfigRevision); err != nil {
		return replicaProbe{}, fmt.Errorf("probe replica %s: %w", id, err)
	}

	probe.Version, err = controllerutil.ParseVersion(probe.Version)
	if err != nil {
		return replicaProbe{}, fmt.Errorf("parse version from replica %s response: %w", id, err)
	}

	return probe, nil
}

// Warnings reads system warnings from the server.
func (cmd *commander) Warnings(ctx context.Context, id v1.ClickHouseReplicaID) ([]string, error) {
	conn, err := cmd.getConn(id)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	var rows []struct {
		Message string `ch:"message"`
	}
	if err := conn.Select(ctx, &rows, "SELECT message FROM system.warnings"); err != nil {
		return nil, fmt.Errorf("failed to query system.warnings on replica %s: %w", id, err)
	}

	warnings := make([]string, 0, len(rows))
	for _, row := range rows {
		warnings = append(warnings, row.Message)
	}

	return warnings, nil
}

// ReloadConfig queries the replica to reload its configuration.
func (cmd *commander) ReloadConfig(ctx context.Context, id v1.ClickHouseReplicaID) error {
	conn, err := cmd.getConn(id)
	if err != nil {
		return fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	if err := conn.Exec(ctx, "SYSTEM RELOAD CONFIG"); err != nil {
		return fmt.Errorf("reload config on replica %s: %w", id, err)
	}

	return nil
}

// SyncDatabases creates the sources' databases on every target and reports the succeeded targets, none if a source is unlisted.
func (cmd *commander) SyncDatabases(
	ctx context.Context,
	log controllerutil.Logger,
	sources, targets []v1.ClickHouseReplicaID,
	opts ...controllerutil.ParallelOption,
) map[v1.ClickHouseReplicaID]bool {
	synced := map[v1.ClickHouseReplicaID]bool{}

	replicas := slices.Concat(sources, targets)
	slices.SortFunc(replicas, compareReplicaID)

	replicaDatabases := controllerutil.ExecuteParallel(ctx, slices.Compact(replicas), cmd.Databases, opts...)

	for id, dbs := range replicaDatabases {
		if dbs.Err != nil {
			log.Warn("failed to get databases from replica", "replica_id", id, "error", dbs.Err)
		}
	}

	// Without every source the database list is incomplete: create what is known, but report no target synced.
	allSourcesListed := true
	databases := map[string]databaseDescriptor{}

	for _, id := range sources {
		if replicaDatabases[id].Err != nil {
			allSourcesListed = false
			continue
		}

		maps.Copy(databases, replicaDatabases[id].Result)
	}

	results := controllerutil.ExecuteParallel(ctx, targets, func(ctx context.Context, id v1.ClickHouseReplicaID) (struct{}, error) {
		if err := replicaDatabases[id].Err; err != nil {
			return struct{}{}, err
		}

		dbsToSync := map[string]databaseDescriptor{}
		for name, desc := range databases {
			if _, ok := replicaDatabases[id].Result[name]; !ok {
				dbsToSync[name] = desc
			}
		}

		return struct{}{}, cmd.CreateDatabases(ctx, log, id, dbsToSync)
	}, opts...)

	for id, res := range results {
		if res.Err != nil {
			log.Warn("failed to sync databases", "replica_id", id, "error", res.Err)

			continue
		}

		if allSourcesListed {
			synced[id] = true
		}
	}

	return synced
}

func (cmd *commander) Databases(ctx context.Context, id v1.ClickHouseReplicaID) (map[string]databaseDescriptor, error) {
	conn, err := cmd.getConn(id)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	var rows []databaseDescriptor
	if err := conn.Select(ctx, &rows, listDatabasesQuery); err != nil {
		return nil, fmt.Errorf("failed to query databases on replica %s: %w", id, err)
	}

	databases := make(map[string]databaseDescriptor, len(rows))
	for _, db := range rows {
		databases[db.Name] = db
	}

	return databases, nil
}

func (cmd *commander) CreateDatabases(ctx context.Context, log controllerutil.Logger, id v1.ClickHouseReplicaID, databases map[string]databaseDescriptor) error {
	conn, err := cmd.getConn(id)
	if err != nil {
		return fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	for name, desc := range databases {
		ctx := dbCtx(ctx, name)

		log.Info("creating database", "replica_id", id, "database", name)

		if err = cmd.createDatabase(ctx, log, conn, id, name, desc.IsReplicated, fmt.Sprintf(
			"CREATE DATABASE IF NOT EXISTS {database:Identifier} UUID '%s' ENGINE = %s",
			desc.UUID, desc.EngineFull,
		)); err != nil {
			return fmt.Errorf("failed to create database %s on replica %s: %w", name, id, err)
		}

		if desc.IsReplicated {
			log.Debug("sync database replica", "replica_id", id, "database", name)

			if err = conn.Exec(ctx, "SYSTEM SYNC DATABASE REPLICA {database:Identifier}"); err != nil {
				return fmt.Errorf("failed to sync replica for database %s on replica %s: %w", name, id, err)
			}
		}
	}

	return nil
}

// EnsureReplicaDefaultDatabaseEngine makes the default database Replicated when safe; it returns false without an error when a populated non-Replicated default database is preserved.
func (cmd *commander) EnsureReplicaDefaultDatabaseEngine(ctx context.Context, log controllerutil.Logger, id v1.ClickHouseReplicaID) (bool, error) {
	log = log.With("replica_id", id)

	conn, err := cmd.getConn(id)
	if err != nil {
		return false, fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	var engine string

	rows := conn.QueryRow(ctx, "SELECT engine FROM system.databases WHERE name='default' ")
	if err = rows.Scan(&engine); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("failed to scan default database engine for replica %s: %w", id, err)
		}

		log.Debug("no default database found")
	} else {
		if engine == "Replicated" {
			return true, nil
		}

		var count uint64
		if err = conn.QueryRow(ctx, "SELECT COUNT() FROM system.tables WHERE database='default'").Scan(&count); err != nil {
			return false, fmt.Errorf("check tables in  %s: %w", id, err)
		}

		if count > 0 {
			log.Warn("database `default` has tables, but its engine is not Replicated; refusing to drop it to avoid data loss")
			return false, nil
		}

		log.Info("dropping default database")

		if err := conn.Exec(ctx, "DROP DATABASE default SYNC"); err != nil {
			return false, fmt.Errorf("failed to drop default database on replica %s: %w", id, err)
		}
	}

	log.Info("creating replicated default database")

	defaultDatabaseUUID := uuid.NewSHA1(uuid.Nil, []byte(cmd.cluster.SpecificName())).String()
	if err = cmd.createDatabase(ctx, log, conn, id, "default", true, createDefaultDatabaseQuery, defaultDatabaseUUID); err != nil {
		return false, fmt.Errorf("create default replicated database %s: %w", id, err)
	}

	return true, nil
}

func (cmd *commander) SyncShard(ctx context.Context, log controllerutil.Logger, shardID int32, opts ...controllerutil.ParallelOption) error {
	replicasToSync := make([]v1.ClickHouseReplicaID, 0, cmd.cluster.Replicas())
	for id := range cmd.cluster.Replicas() {
		replicasToSync = append(replicasToSync, v1.ClickHouseReplicaID{
			ShardID: shardID,
			Index:   id,
		})
	}

	results := controllerutil.ExecuteParallel(ctx, replicasToSync, func(ctx context.Context, id v1.ClickHouseReplicaID) (struct{}, error) {
		errs := cmd.SyncReplica(ctx, log.With("replica_id", id), id)
		if len(errs) > 0 {
			return struct{}{}, fmt.Errorf("sync replica %s: %w", id, errors.Join(errs...))
		}

		return struct{}{}, nil
	}, opts...)

	var errs []error
	for _, res := range results {
		if res.Err != nil {
			errs = append(errs, res.Err)
		}
	}

	return errors.Join(errs...)
}

func (cmd *commander) SyncReplica(ctx context.Context, log controllerutil.Logger, id v1.ClickHouseReplicaID) (errs []error) {
	databases, err := cmd.Databases(ctx, id)
	if err != nil {
		errs = append(errs, fmt.Errorf("get databases for replica %s: %w", id, err))
		return errs
	}

	conn, err := cmd.getConn(id)
	if err != nil {
		errs = append(errs, fmt.Errorf("get connection for replica %s: %w", id, err))
		return errs
	}

	for name, desc := range databases {
		if desc.IsReplicated {
			log.Debug("syncing database replica", "database", name)

			if err = conn.Exec(dbCtx(ctx, name), "SYSTEM SYNC DATABASE REPLICA {database:Identifier}"); err != nil {
				errs = append(errs, fmt.Errorf("sync database %s: %w", name, err))
			}
		}
	}

	var replicatedTables []struct {
		Database string `ch:"database"`
		Name     string `ch:"name"`
	}
	if err := conn.Select(ctx, &replicatedTables, `SELECT database, name FROM system.tables WHERE engine LIKE 'Replicated%'`); err != nil {
		errs = append(errs, fmt.Errorf("query replicated tables: %w", err))
		return errs
	}

	for _, table := range replicatedTables {
		log.Debug("syncing table replica", "database", table.Database, "table", table.Name)

		syncCtx := tableCtx(ctx, table.Database, table.Name)
		if err = conn.Exec(syncCtx, "SYSTEM SYNC REPLICA {database:Identifier}.{table:Identifier} LIGHTWEIGHT"); err != nil {
			errs = append(errs, fmt.Errorf("sync replica %s.%s: %w", table.Database, table.Name, err))
		}
	}

	return errs
}

// CleanupDatabaseReplicas removes stale replicated database replicas, skipping unsync ones.
func (cmd *commander) CleanupDatabaseReplicas(
	ctx context.Context,
	log controllerutil.Logger,
	running map[v1.ClickHouseReplicaID]struct{},
) error {
	id, conn, err := cmd.getAnyConn(ctx)
	if err != nil {
		return err
	}

	log = log.With("replica_id", id)

	var staleReplicas []struct {
		Database string `ch:"database"`
		ShardID  int32  `ch:"shard_id"`
		Index    int32  `ch:"replica_id"`
		IsActive bool   `ch:"is_active"`
	}
	if err := conn.Select(ctx, &staleReplicas, listStaleDatabaseReplicasQuery, cmd.cluster.Shards(), cmd.cluster.Replicas()); err != nil {
		return fmt.Errorf("query stale database replicas %v: %w", id, err)
	}

	succeed := 0

	for _, stale := range staleReplicas {
		database := stale.Database
		toDrop := v1.ClickHouseReplicaID{ShardID: stale.ShardID, Index: stale.Index}

		if _, ok := running[toDrop]; ok {
			log.Debug("skipping stale database replica cleanup that is still running", "database", database, "replica_id", toDrop)
			continue
		}

		if stale.IsActive {
			log.Debug("stale database replica is still active, skipping", "database", database, "replica_id", toDrop)
			continue
		}

		log.Info("deleting stale database replica", "database", database, "replica_id", toDrop)

		if toDrop.ShardID < cmd.cluster.Shards() {
			err = cmd.dropStaleReplicaMetadata(ctx, toDrop, database)
		} else {
			// A removed shard has no surviving peer for table-level paths; its data is dropped by design.
			// Both parameters don't support query parameters, and arg binding doesn't support identifiers
			err = conn.Exec(ctx, fmt.Sprintf("SYSTEM DROP DATABASE REPLICA '%d|%d' FROM DATABASE %s", toDrop.ShardID, toDrop.Index, quoteIdentifier(database)))
		}

		if err != nil {
			log.Warn("failed to drop stale database replica", "replica_id", toDrop, "error", err)
			continue
		}

		succeed++
	}

	if succeed != len(staleReplicas) {
		return fmt.Errorf("some stale replicas are not cleaned up: %d/%d", succeed, len(staleReplicas))
	}

	return nil
}

// RestoreReplica re-registers the replica's databases, then tables, that lost their Keeper registration, and syncs its databases.
func (cmd *commander) RestoreReplica(ctx context.Context, log controllerutil.Logger, id v1.ClickHouseReplicaID) error {
	log = log.With("replica_id", id)

	conn, err := cmd.getConn(id)
	if err != nil {
		return fmt.Errorf("failed to get connection for replica %s: %w", id, err)
	}

	databases, err := restoreRegistrations(ctx, log, conn, databaseReplicasQuery, "SYSTEM RESTORE DATABASE REPLICA {database:Identifier}")
	if err != nil {
		return fmt.Errorf("restore databases of replica %s: %w", id, err)
	}

	// A previous incarnation's table registrations wedge the database recovery on a fresh volume.
	if err := cmd.dropLeakedTableReplicas(ctx, log, conn, id, databases); err != nil {
		return fmt.Errorf("drop leaked table registrations of replica %s: %w", id, err)
	}

	// Lets the database recovery move or recreate its tables before they are restored.
	for _, database := range databases {
		if err := conn.Exec(dbCtx(ctx, database.Database), "SYSTEM SYNC DATABASE REPLICA {database:Identifier}"); err != nil {
			return fmt.Errorf("sync database %s on replica %s: %w", database, id, err)
		}
	}

	if _, err := restoreRegistrations(ctx, log, conn, readonlyTableReplicasQuery, "SYSTEM RESTORE REPLICA {database:Identifier}.{table:Identifier}"); err != nil {
		return fmt.Errorf("restore tables of replica %s: %w", id, err)
	}

	return nil
}

func isErrorCode(err error, code chproto.Error) bool {
	var exc *clickhouse.Exception

	return errors.As(err, &exc) && chproto.Error(exc.Code) == code
}

// createDatabase creates a database the replica has no local copy of, dropping a previous incarnation's leftovers first.
func (cmd *commander) createDatabase(
	ctx context.Context,
	log controllerutil.Logger,
	conn clickhouse.Conn,
	id v1.ClickHouseReplicaID,
	database string,
	replicated bool,
	query string,
	args ...any,
) error {
	// Leaked table replicas wedge the database's DDL recovery, RestoreReplica retries if this fails.
	if replicated && cmd.cluster.Replicas() > 1 {
		if err := cmd.dropStaleTableReplicas(ctx, id, database); err != nil {
			log.Debug("failed to drop stale table registrations of the replica",
				"replica_id", id, "database", database, "error", err)
		}
	}

	err := conn.Exec(ctx, query, args...)
	if err == nil {
		return nil
	}

	if !isErrorCode(err, chproto.ErrReplicaAlreadyExists) {
		return fmt.Errorf("create database %s: %w", database, err)
	}

	log.Warn("dropping stale replica metadata from Keeper", "replica_id", id, "database", database)

	if dropErr := cmd.dropStaleReplicaMetadata(ctx, id, database); dropErr != nil {
		return fmt.Errorf("drop stale metadata of database %s: %w", database, dropErr)
	}

	if err = conn.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("create database %s after dropping stale metadata: %w", database, err)
	}

	return nil
}

// dropStaleReplicaMetadata drops the replica's table and database registrations through a same-shard peer.
func (cmd *commander) dropStaleReplicaMetadata(ctx context.Context, id v1.ClickHouseReplicaID, database string) error {
	peer, conn, err := cmd.shardPeerConn(ctx, id)
	if err != nil {
		return err
	}

	// The statement does not accept query parameters for these positions.
	if err := conn.Exec(ctx, fmt.Sprintf("SYSTEM DROP DATABASE REPLICA '%d' FROM SHARD '%d' FROM DATABASE %s WITH TABLES",
		id.Index, id.ShardID, quoteIdentifier(database))); err != nil {
		return fmt.Errorf("on peer %s: %w", peer, err)
	}

	return nil
}

// dropStaleTableReplicas drops the replica's table registrations of the database through a same-shard peer.
func (cmd *commander) dropStaleTableReplicas(ctx context.Context, id v1.ClickHouseReplicaID, database string) error {
	peer, conn, err := cmd.shardPeerConn(ctx, id)
	if err != nil {
		return err
	}

	// The statement does not accept query parameters for these positions.
	if err := conn.Exec(ctx, fmt.Sprintf("SYSTEM DROP REPLICA '%d' FROM DATABASE %s", id.Index, quoteIdentifier(database))); err != nil {
		return fmt.Errorf("on peer %s: %w", peer, err)
	}

	return nil
}

// dropLeakedTableReplicas drops, through a same-shard peer, the replica's Keeper registrations of tables it does not have.
func (cmd *commander) dropLeakedTableReplicas(
	ctx context.Context,
	log controllerutil.Logger,
	conn clickhouse.Conn,
	id v1.ClickHouseReplicaID,
	databases []replicaRegistration,
) error {
	if len(databases) == 0 {
		return nil
	}

	peer, peerConn, err := cmd.shardPeerConn(ctx, id)
	if err != nil {
		log.Debug("no reachable shard peer to check table registrations", "error", err)
		return nil
	}

	names := make([]any, 0, len(databases))
	for _, database := range databases {
		names = append(names, database.Database)
	}

	type tableReplica struct {
		znode

		Database string `ch:"database"`
		Table    string `ch:"table"`
	}

	var peerTables []tableReplica
	if err := peerConn.Select(ctx, &peerTables, tableReplicasQuery, clickhouse.GroupSet{Value: names}); err != nil {
		return fmt.Errorf("query replicated tables on peer %s: %w", peer, err)
	}

	type tableName struct {
		Database string `ch:"database"`
		Name     string `ch:"name"`
	}

	var localTables []tableName
	if err := conn.Select(ctx, &localTables, localTablesQuery, clickhouse.GroupSet{Value: names}); err != nil {
		return fmt.Errorf("query local tables: %w", err)
	}

	var localReplicas []tableReplica
	if err := conn.Select(ctx, &localReplicas, tableReplicasQuery, clickhouse.GroupSet{Value: names}); err != nil {
		return fmt.Errorf("query local replicated tables: %w", err)
	}

	localNames := map[tableName]bool{}
	for _, table := range localTables {
		localNames[table] = true
	}

	localPaths := map[znode]bool{}
	for _, table := range localReplicas {
		localPaths[table.znode] = true
	}

	// A table renamed meanwhile keeps its Keeper path, one still loading is only listed by name.
	missing := slices.DeleteFunc(peerTables, func(table tableReplica) bool {
		return localNames[tableName{table.Database, table.Table}] || localPaths[table.znode]
	})

	replicasNodes := make([]znode, 0, len(missing))
	for _, table := range missing {
		replicasNodes = append(replicasNodes, znode{table.Keeper, path.Join(table.Path, "replicas")})
	}

	replicas, err := zookeeperChildren(ctx, peerConn, replicasNodes)
	if err != nil {
		return err
	}

	var started time.Time
	if err := conn.QueryRow(ctx, "SELECT now() - uptime()").Scan(&started); err != nil {
		return fmt.Errorf("query server start time: %w", err)
	}

	var errs []error

	for _, table := range missing {
		// A registration created since the server start belongs to a table the database recovery is creating.
		created, ok := replicas[znode{table.Keeper, path.Join(table.Path, "replicas")}][strconv.Itoa(int(id.Index))]
		if !ok || !created.Before(started) {
			continue
		}

		log.Info("dropping leaked table registration", "database", table.Database, "table", table.Table)

		query := fmt.Sprintf("SYSTEM DROP REPLICA '%d' FROM TABLE {database:Identifier}.{table:Identifier}", id.Index)
		if err := peerConn.Exec(tableCtx(ctx, table.Database, table.Table), query); err != nil {
			errs = append(errs, fmt.Errorf("drop replica of %s.%s on peer %s: %w", table.Database, table.Table, peer, err))
		}
	}

	return errors.Join(errs...)
}

// restoreRegistrations restores the listed objects whose replica path is gone and returns those not dropped from the cluster.
func restoreRegistrations(ctx context.Context, log controllerutil.Logger, conn clickhouse.Conn, query, restore string) ([]replicaRegistration, error) {
	var registrations []replicaRegistration
	if err := conn.Select(ctx, &registrations, query); err != nil {
		return nil, fmt.Errorf("query replica registrations: %w", err)
	}

	replicasNodes := make([]znode, 0, len(registrations))
	for _, registration := range registrations {
		replicasNodes = append(replicasNodes, znode{registration.ZookeeperName, path.Dir(registration.ReplicaPath)})
	}

	replicas, err := zookeeperChildren(ctx, conn, replicasNodes)
	if err != nil {
		return nil, err
	}

	var (
		alive []replicaRegistration
		errs  []error
	)

	for _, registration := range registrations {
		siblings := replicas[znode{registration.ZookeeperName, path.Dir(registration.ReplicaPath)}]

		// The last replica dropping an object removes its whole path; restoring it then would resurrect the object.
		if len(siblings) == 0 {
			log.Warn("dropped from the cluster while the replica was away, drop it on the replica",
				"database", registration.Database, "table", registration.Table)
			continue
		}

		if _, registered := siblings[path.Base(registration.ReplicaPath)]; !registered {
			log.Info("restoring replica registration", "database", registration.Database, "table", registration.Table)

			if err := conn.Exec(tableCtx(ctx, registration.Database, registration.Table), restore); err != nil {
				errs = append(errs, fmt.Errorf("restore replica of %s: %w", registration, err))
				continue
			}
		}

		alive = append(alive, registration)
	}

	return alive, errors.Join(errs...)
}

// shardPeerConn returns a reachable shard peer, preferring the ones the peer filter accepts.
func (cmd *commander) shardPeerConn(ctx context.Context, exclude v1.ClickHouseReplicaID) (v1.ClickHouseReplicaID, clickhouse.Conn, error) {
	for _, preferred := range []bool{true, false} {
		for id := range cmd.cluster.ReplicaIDs() {
			if id.ShardID != exclude.ShardID || id.Index == exclude.Index || (cmd.peers != nil && cmd.peers(id)) != preferred {
				continue
			}

			conn, err := cmd.getConn(id)
			if err != nil || conn.Ping(ctx) != nil {
				continue
			}

			return id, conn, nil
		}
	}

	return v1.ClickHouseReplicaID{}, nil, fmt.Errorf("no reachable peer in shard %d for replica %s", exclude.ShardID, exclude)
}

func (cmd *commander) getConn(id v1.ClickHouseReplicaID) (clickhouse.Conn, error) {
	addr, err := cmd.resolver(id)
	if err != nil {
		return nil, fmt.Errorf("resolve replica %s address: %w", id, err)
	}

	return cmd.entry.Conn(id, addr, func() (clickhouse.Conn, error) {
		cmd.log.Debug("creating new ClickHouse connection", "replica_id", id, "addr", addr)

		conn, err := clickhouse.Open(&clickhouse.Options{
			Addr:        []string{addr},
			Auth:        cmd.auth,
			DialContext: cmd.dialer,
			DialTimeout: dialTimeout,
		})
		if err != nil {
			return nil, fmt.Errorf("open ClickHouse connection: %w", err)
		}

		return conn, nil
	})
}

func (cmd *commander) getAnyConn(ctx context.Context) (v1.ClickHouseReplicaID, clickhouse.Conn, error) {
	return cmd.entry.AnyConn(ctx)
}

// zookeeperChildren lists the children of the given Keeper nodes with their creation time; a missing node has none.
func zookeeperChildren(ctx context.Context, conn clickhouse.Conn, nodes []znode) (map[znode]map[string]time.Time, error) {
	paths := map[string][]any{}
	for _, node := range nodes {
		paths[node.Keeper] = append(paths[node.Keeper], node.Path)
	}

	children := map[znode]map[string]time.Time{}

	for keeper, keeperPaths := range paths {
		var rows []struct {
			Path  string    `ch:"path"`
			Name  string    `ch:"name"`
			Ctime time.Time `ch:"ctime"`
		}
		if err := conn.Select(ctx, &rows, zookeeperChildrenQuery, keeper, clickhouse.GroupSet{Value: keeperPaths}); err != nil {
			return nil, fmt.Errorf("query children of %s Keeper nodes: %w", keeper, err)
		}

		for _, row := range rows {
			node := znode{keeper, row.Path}
			if children[node] == nil {
				children[node] = map[string]time.Time{}
			}

			children[node][row.Name] = row.Ctime
		}
	}

	return children, nil
}

// quoteIdentifier back-quotes a name for the statement positions that do not accept query parameters.
func quoteIdentifier(name string) string {
	return "`" + strings.NewReplacer(`\`, `\\`, "`", "\\`").Replace(name) + "`"
}

func dbCtx(ctx context.Context, db string) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithParameters(clickhouse.Parameters{
		"database": db,
	}))
}

func tableCtx(ctx context.Context, db, table string) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithParameters(clickhouse.Parameters{
		"database": db,
		"table":    table,
	}))
}
