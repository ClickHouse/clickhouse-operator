package clickhouse

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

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
	listClusterDatabasesQuery = `SELECT
	name,
	any(engine_full) AS engine_full,
	any(uuid) AS uuid,
	any(engine = 'Replicated')::Bool AS is_replicated
FROM clusterAllReplicas(default, system.databases)
WHERE
	engine NOT IN ('Atomic', 'Lazy', 'SQLite', 'Ordinary', 'Memory')
GROUP BY name
SETTINGS
	format_display_secrets_in_show_and_select=1,
	skip_unavailable_shards=1`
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
	WHERE shard_id IS NOT NULL AND replica_id IS NOT NULL
)
GROUP BY database, shard_id, replica_id
SETTINGS skip_unavailable_shards=1`
	createDefaultDatabaseQuery = `CREATE DATABASE IF NOT EXISTS default UUID ?
		ENGINE=Replicated('/clickhouse/databases/default', '{shard}', '{replica}')`

	// codeReplicaAlreadyExists is the ClickHouse REPLICA_ALREADY_EXISTS error code.
	codeReplicaAlreadyExists = 253
)

type databaseDescriptor struct {
	Name         string `ch:"name"`
	EngineFull   string `ch:"engine_full"`
	UUID         string `ch:"uuid"`
	IsReplicated bool   `ch:"is_replicated"`
}

// replicaResolver returns the host:port address of the replica management endpoint.
type replicaResolver func(id v1.ClickHouseReplicaID) (string, error)

type commander struct {
	log            controllerutil.Logger
	cluster        *v1.ClickHouseCluster
	auth           clickhouse.Auth
	dialer         controllerutil.DialContextFunc
	resolver       replicaResolver
	caBundleLoader func(context.Context) ([]byte, error)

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

func newCommander(log controllerutil.Logger, cluster *v1.ClickHouseCluster, secret *corev1.Secret, dialer controllerutil.DialContextFunc, resolver replicaResolver, cache *connCache) *commander {
	log = log.Named("commander")
	credHash, _ := controllerutil.DeepHashObject(secret.Data[SecretKeyManagementPassword])

	return &commander{
		log:      log,
		entry:    cache.Get(cluster.NamespacedName(), credHash, log),
		cluster:  cluster,
		dialer:   dialer,
		resolver: resolver,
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

	var warnings []string

	rows, err := conn.Query(ctx, "SELECT message FROM system.warnings")
	if err != nil {
		return nil, fmt.Errorf("failed to query system.warnings on replica %s: %w", id, err)
	}
	defer func() {
		_ = rows.Close()
	}()

	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, fmt.Errorf("failed to get data from system.warnings: replica %s, %w", id, err)
		}

		warnings = append(warnings, raw)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to scan data from system.warnings %s: %w", id, err)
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

	if len(cmd.cluster.Spec.ExternalReplicas) > 0 {
		clusterDBs, err := cmd.ClusterDatabases(ctx)
		if err != nil {
			log.Warn("failed to discover databases from remote cluster replicas", "error", err)
		} else {
			for name, desc := range clusterDBs {
				if _, exists := databases[name]; !exists {
					databases[name] = desc
				}
			}
		}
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

	rows, err := conn.Query(ctx, listDatabasesQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to query databases on replica %s: %w", id, err)
	}

	defer func() {
		_ = rows.Close()
	}()

	databases := map[string]databaseDescriptor{}
	for rows.Next() {
		var db databaseDescriptor
		if err := rows.ScanStruct(&db); err != nil {
			return nil, fmt.Errorf("failed to scan database row on replica %s: %w", id, err)
		}

		databases[db.Name] = db
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to fetch all database rows on replica %s: %w", id, err)
	}

	return databases, nil
}

// ClusterDatabases discovers Replicated and integration databases across all reachable replicas in remote_servers.default.
func (cmd *commander) ClusterDatabases(ctx context.Context) (map[string]databaseDescriptor, error) {
	id, conn, err := cmd.getAnyConn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get connection for cluster databases query: %w", err)
	}

	rows, err := conn.Query(ctx, listClusterDatabasesQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to query cluster databases via replica %s: %w", id, err)
	}

	defer func() {
		_ = rows.Close()
	}()

	databases := map[string]databaseDescriptor{}
	for rows.Next() {
		var db databaseDescriptor
		if err := rows.ScanStruct(&db); err != nil {
			return nil, fmt.Errorf("failed to scan cluster database row via replica %s: %w", id, err)
		}

		databases[db.Name] = db
	}

	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("failed to fetch all cluster database rows via replica %s: %w", id, err)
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

		if err = cmd.createDatabase(ctx, log, conn, id, name, fmt.Sprintf(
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
	if err = cmd.createDatabase(ctx, log, conn, id, "default", createDefaultDatabaseQuery, defaultDatabaseUUID); err != nil {
		return false, fmt.Errorf("create default replicated database %s: %w", id, err)
	}

	return true, nil
}

func (cmd *commander) SyncShard(ctx context.Context, log controllerutil.Logger, shardID int32, opts ...controllerutil.ParallelOption) error {
	replicasToSync := make([]v1.ClickHouseReplicaID, 0, cmd.cluster.Replicas())
	for index := range cmd.cluster.ReplicaIndexes() {
		replicasToSync = append(replicasToSync, v1.ClickHouseReplicaID{
			ShardID: shardID,
			Index:   index,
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

	type replicatedTable struct {
		database string
		name     string
	}

	var replicatedTables []replicatedTable

	rows, err := conn.Query(ctx, `SELECT database, name FROM system.tables WHERE engine LIKE 'Replicated%'`)
	if err != nil {
		errs = append(errs, fmt.Errorf("query replicated tables: %w", err))
		return errs
	}

	defer func() {
		_ = rows.Close()
	}()

	for rows.Next() {
		var dbName, tableName string
		if err := rows.Scan(&dbName, &tableName); err != nil {
			errs = append(errs, fmt.Errorf("scan replicated table row: %w", err))
			continue
		}

		replicatedTables = append(replicatedTables, replicatedTable{database: dbName, name: tableName})
	}

	if err = rows.Err(); err != nil {
		errs = append(errs, fmt.Errorf("fetch replicated table rows: %w", err))
	}

	for _, table := range replicatedTables {
		log.Debug("syncing table replica", "database", table.database, "table", table.name)

		syncCtx := clickhouse.Context(ctx, clickhouse.WithParameters(clickhouse.Parameters{
			"database": table.database,
			"table":    table.name,
		}))
		if err = conn.Exec(syncCtx, "SYSTEM SYNC REPLICA {database:Identifier}.{table:Identifier} LIGHTWEIGHT"); err != nil {
			errs = append(errs, fmt.Errorf("sync replica %s.%s: %w", table.database, table.name, err))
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

	rows, err := conn.Query(ctx, listStaleDatabaseReplicasQuery)
	if err != nil {
		return fmt.Errorf("query stale database replicas %v: %w", id, err)
	}

	defer func() {
		_ = rows.Close()
	}()

	total := 0
	succeed := 0

	for rows.Next() {
		var (
			database string
			toDrop   v1.ClickHouseReplicaID
			isActive bool
		)

		if err = rows.Scan(&database, &toDrop.ShardID, &toDrop.Index, &isActive); err != nil {
			total++

			log.Warn("failed to scan stale database replica", "error", err)
			continue
		}

		if !cmd.cluster.ReplicaObsolete(toDrop) ||
			cmd.cluster.IsExternalReplica(toDrop) ||
			toDrop.ShardID < cmd.cluster.Spec.ShardIDOffset ||
			toDrop.Index < cmd.cluster.Spec.ReplicaIDOffset {
			continue
		}

		total++

		if _, ok := running[toDrop]; ok {
			log.Debug("skipping stale database replica cleanup that is still running", "database", database, "replica_id", toDrop)
			continue
		}

		if isActive {
			log.Debug("stale database replica is still active, skipping", "database", database, "replica_id", toDrop)
			continue
		}

		log.Info("deleting stale database replica", "database", database, "replica_id", toDrop)

		// Both parameters don't support query parameters, and arg binding doesn't support identifiers
		err = conn.Exec(ctx, fmt.Sprintf("SYSTEM DROP DATABASE REPLICA '%d|%d' FROM DATABASE `%s`", toDrop.ShardID, toDrop.Index, database))
		if err != nil {
			log.Warn("failed to drop stale database replica", "replica_id", toDrop, "error", err)
			continue
		}

		succeed++
	}

	if err := rows.Err(); err != nil {
		if succeed > 0 {
			return fmt.Errorf("some stale replicas were cleaned up (%d/%d) but failed to fetch all stale database replica rows: %w", succeed, total, err)
		}
		return fmt.Errorf("failed to fetch all stale database replica rows : %w", err)
	}

	if total != succeed {
		return fmt.Errorf("some stale replicas are not cleaned up: %d/%d", succeed, total)
	}

	return nil
}

func isReplicaAlreadyExists(err error) bool {
	var exc *clickhouse.Exception

	return errors.As(err, &exc) && exc.Code == codeReplicaAlreadyExists
}

// createDatabase runs a CREATE DATABASE statement on replica id. REPLICA_ALREADY_EXISTS on a replica
// with no local copy of the database means its metadata in Keeper outlived the volume; the stale
// metadata is dropped from a shard peer and the statement is retried.
func (cmd *commander) createDatabase(
	ctx context.Context,
	log controllerutil.Logger,
	conn clickhouse.Conn,
	id v1.ClickHouseReplicaID,
	database, query string,
	args ...any,
) error {
	err := conn.Exec(ctx, query, args...)
	if err == nil {
		return nil
	}

	if !isReplicaAlreadyExists(err) {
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

type peerConn struct {
	id      v1.ClickHouseReplicaID
	conn    clickhouse.Conn
	cleanup func()
}

// dropStaleReplicaMetadata removes the replica's metadata for the database from Keeper: the database
// replica entry and the per-table replica entries. It runs on a peer of the same shard because
// SYSTEM DROP REPLICA resolves table paths from the tables local to the executing host; both
// statements refuse to drop an active replica.
func (cmd *commander) dropStaleReplicaMetadata(ctx context.Context, id v1.ClickHouseReplicaID, database string) error {
	peer, err := cmd.shardPeerConn(ctx, id)
	if err != nil {
		return err
	}
	defer peer.cleanup()

	// Neither statement accepts query parameters for these positions.
	for _, query := range []string{
		fmt.Sprintf("SYSTEM DROP DATABASE REPLICA '%d|%d' FROM DATABASE `%s`", id.ShardID, id.Index, database),
		fmt.Sprintf("SYSTEM DROP REPLICA '%d' FROM DATABASE `%s`", id.Index, database),
	} {
		if err := peer.conn.Exec(ctx, query); err != nil {
			return fmt.Errorf("on peer %s: %w", peer.id, err)
		}
	}

	return nil
}

func (cmd *commander) shardPeerConn(ctx context.Context, exclude v1.ClickHouseReplicaID) (peerConn, error) {
	for id := range cmd.cluster.ReplicaIDs() {
		if id.ShardID != exclude.ShardID || id.Index == exclude.Index {
			continue
		}

		conn, err := cmd.getConn(id)
		if err != nil || conn.Ping(ctx) != nil {
			continue
		}

		return peerConn{id: id, conn: conn, cleanup: func() {}}, nil
	}

	for _, ext := range cmd.cluster.Spec.ExternalReplicas {
		if ext.Shard != exclude.ShardID {
			continue
		}

		port := ext.Port
		if port == 0 {
			port = PortManagement
		}

		host := strings.Trim(ext.Host, "[]")
		opts := &clickhouse.Options{
			Addr:        []string{net.JoinHostPort(host, strconv.Itoa(int(port)))},
			Auth:        cmd.auth,
			DialContext: cmd.dialer,
			DialTimeout: dialTimeout,
		}

		if ext.TLS == v1.ExternalReplicaTLSEnabled {
			tlsCfg, err := cmd.externalPeerTLSConfig(ctx, host)
			if err != nil {
				cmd.log.Warn("failed to build TLS config for external shard peer", "host", ext.Host, "error", err)
				continue
			}

			opts.TLS = tlsCfg
		}

		conn, err := clickhouse.Open(opts)
		if err != nil {
			continue
		}

		if conn.Ping(ctx) != nil {
			_ = conn.Close()
			continue
		}

		return peerConn{
			id:      v1.ClickHouseReplicaID{ShardID: ext.Shard, Index: ext.Replica},
			conn:    conn,
			cleanup: func() { _ = conn.Close() },
		}, nil
	}

	return peerConn{}, fmt.Errorf("no reachable peer in shard %d for replica %s", exclude.ShardID, exclude)
}

func (cmd *commander) externalPeerTLSConfig(ctx context.Context, host string) (*tls.Config, error) {
	rootCAs, err := x509.SystemCertPool()
	if err != nil || rootCAs == nil {
		rootCAs = x509.NewCertPool()
	}

	if cmd.cluster.Spec.Settings.TLS.CABundle != nil {
		if cmd.caBundleLoader == nil {
			return nil, errors.New("CA bundle configured but loader is not set")
		}

		caPEM, err := cmd.caBundleLoader(ctx)
		if err != nil {
			return nil, fmt.Errorf("load CA bundle: %w", err)
		}

		if !rootCAs.AppendCertsFromPEM(caPEM) {
			return nil, errors.New("CA bundle contains no valid PEM certificates")
		}
	}

	return &tls.Config{
		RootCAs:    rootCAs,
		ServerName: strings.Trim(host, "[]"),
		MinVersion: tls.VersionTLS12,
	}, nil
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

func dbCtx(ctx context.Context, db string) context.Context {
	return clickhouse.Context(ctx, clickhouse.WithParameters(clickhouse.Parameters{
		"database": db,
	}))
}
