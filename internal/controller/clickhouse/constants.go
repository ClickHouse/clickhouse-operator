package clickhouse

import (
	"fmt"
	"time"

	"github.com/blang/semver/v4"

	"github.com/ClickHouse/clickhouse-operator/internal"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
)

// The Port* values below, and the protocolType* names in templates.go, are also hard-coded as reserved
// in the v1alpha1 webhook and the v1alpha2 ClickHouseNetworkSpec.AdditionalPorts CEL rules; keep them in sync.
const (
	PortManagement     = internal.ClickHousePortManagement
	PortManagementHTTP = internal.ClickHousePortManagementHTTP
	PortNative         = internal.ClickHousePortNative
	PortNativeSecure   = internal.ClickHousePortNativeSecure
	PortHTTP           = internal.ClickHousePortHTTP
	PortHTTPSecure     = internal.ClickHousePortHTTPSecure

	PortPrometheusScrape = internal.ClickHousePortPrometheusScrape
	PortInterserver      = internal.ClickHousePortInterserver

	ConfigPath                    = "/etc/clickhouse-server/"
	ConfigDPath                   = "config.d"
	ConfigFileName                = "config.yaml"
	UsersDPath                    = "users.d"
	UsersFileName                 = "users.yaml"
	ExtraConfigFileName           = "99-extra-config.yaml"
	ExtraReloadableConfigFileName = "99-extra-reloadable-config.yaml"
	ExtraUsersConfigFileName      = "99-extra-users-config.yaml"
	ClientConfigPath              = "/etc/clickhouse-client/"
	ClientConfigFileName          = "config.yaml"
	AdditionalDiskBasePath        = internal.ClickHouseDataPath + "/disks/"

	// DefaultDiskName is the built-in ClickHouse disk; at-rest encryption wraps it and each JBOD disk with an encrypted disk.
	DefaultDiskName         = internal.ClickHouseDefaultDiskName
	EncryptedDiskNameSuffix = "_encrypted"
	EncryptedDiskSubPath    = "encrypted/"
	DiskEncryptionAlgorithm = "AES_128_CTR"

	TLSConfigPath       = "/etc/clickhouse-server/tls/"
	CertificateFilename = "clickhouse-server.crt"
	KeyFilename         = "clickhouse-server.key"
	CustomCAFilename    = "custom-ca.crt"

	LogPath = "/var/log/clickhouse-server/"

	DefaultClusterName         = "default"
	KeeperPathUsers            = "/clickhouse/access"
	KeeperPathUDF              = "/clickhouse/user_defined"
	KeeperPathDistributedDDL   = "/clickhouse/task_queue/ddl"
	KeeperPathNamedCollections = "/clickhouse/named_collections"

	ContainerName = "clickhouse-server"

	InterserverUserName        = "interserver"
	OperatorManagementUsername = "operator"
	DefaultProfileName         = "default"

	OperatorNamedCollectionName     = "__operator"
	OperatorConfigRevisionField     = "config_revision"
	OperatorSettingsProfileName     = "__operator"
	OperatorReloadMarkerSettingName = "custom_operator_reload_revision"

	EnvInterserverPassword = "CLICKHOUSE_INTERSERVER_PASSWORD"
	EnvDefaultUserPassword = "CLICKHOUSE_DEFAULT_USER_PASSWORD"
	EnvKeeperIdentity      = "CLICKHOUSE_KEEPER_IDENTITY"
	EnvClusterSecret       = "CLICKHOUSE_CLUSTER_SECRET"
	EnvNamedCollectionsKey = "CLICKHOUSE_NAMED_COLLECTIONS_KEY"
	EnvDiskEncryptionKey   = "CLICKHOUSE_DISK_ENCRYPTION_KEY"

	EnvConfig        = "CLICKHOUSE_CONFIG"
	EnvSkipUserSetup = "CLICKHOUSE_SKIP_USER_SETUP"

	SecretKeyInterserverPassword = "interserver-password"
	SecretKeyManagementPassword  = "management-password"
	SecretKeyKeeperIdentity      = "keeper-identity"
	SecretKeyClusterSecret       = "cluster-secret"
	SecretKeyNamedCollectionsKey = "named-collections-key"
	SecretKeyDiskEncryptionKey   = "disk-encryption-key"

	// NamedCollectionsKeyByteLen and DiskEncryptionKeyByteLen are AES-128 key sizes in bytes (16 bytes = 32 hex chars).
	NamedCollectionsKeyByteLen = 16
	DiskEncryptionKeyByteLen   = 16

	dialTimeout         = 10 * time.Second
	databaseOpsTimeout  = time.Minute
	databaseSyncTimeout = 10 * time.Minute
	shardSyncTimeout    = 10 * time.Minute

	// terminationGracePeriod covers the query drain, the merge_tree unique parts wait from base.yaml.tmpl and the table shutdown.
	terminationGracePeriod = 90 * time.Second

	// backupPollInterval is the interval between the checks of a running backup or restore.
	backupPollInterval = 10 * time.Second
	// backupWaitInterval is the interval between the checks of the dependencies a backup or restore waits for.
	backupWaitInterval = 30 * time.Second
	// statusConflictRequeueInterval is the delay before a backup resource whose status update conflicted is reconciled again.
	statusConflictRequeueInterval = time.Second
	// maxMissedScheduleWindow bounds how far back missed scheduled backup runs are looked for.
	maxMissedScheduleWindow = 7 * 24 * time.Hour
)

type secretSpec struct {
	Key    string
	Env    string
	Format string
	// Hint is a human-readable description of the expected value.
	Hint     string
	Generate func() any
	Enabled  func(cluster *v1.ClickHouseCluster) bool
}

func (s *secretSpec) generate() []byte {
	var arg any
	if s.Generate != nil {
		arg = s.Generate()
	} else {
		arg = controllerutil.GeneratePassword()
	}

	return fmt.Appendf(nil, s.Format, arg)
}

func (s *secretSpec) enabled(cluster *v1.ClickHouseCluster) bool {
	return s.Enabled == nil || s.Enabled(cluster)
}

var (
	// minVersionNamedCollections is the minimum ClickHouse version that supports keeper_encrypted for named collections.
	minVersionNamedCollections = upgrade.ClickHouseVersion{Major: 25, Minor: 12} //nolint:mnd
	breakingStatefulSetVersion = semver.MustParse("0.0.1")
	clusterSecrets             = []secretSpec{
		{Key: SecretKeyInterserverPassword, Env: EnvInterserverPassword, Format: "%s", Hint: "plaintext password"},
		{Key: SecretKeyManagementPassword, Format: "%s", Hint: "plaintext password"},
		{Key: SecretKeyKeeperIdentity, Env: EnvKeeperIdentity, Format: "clickhouse:%s", Hint: `"clickhouse:<password>"`},
		{Key: SecretKeyClusterSecret, Env: EnvClusterSecret, Format: "%s", Hint: "plaintext password"},
		{Key: SecretKeyNamedCollectionsKey, Env: EnvNamedCollectionsKey, Format: "%x",
			Hint:     fmt.Sprintf("hex-encoded %d-byte AES key", NamedCollectionsKeyByteLen),
			Generate: func() any { return controllerutil.GenerateRandomBytes(NamedCollectionsKeyByteLen) },
			Enabled: func(cluster *v1.ClickHouseCluster) bool {
				return upgrade.VersionAtLeast(cluster.Status.Version, minVersionNamedCollections)
			},
		},
		{Key: SecretKeyDiskEncryptionKey, Env: EnvDiskEncryptionKey, Format: "%x",
			Hint:     fmt.Sprintf("hex-encoded %d-byte AES key", DiskEncryptionKeyByteLen),
			Generate: func() any { return controllerutil.GenerateRandomBytes(DiskEncryptionKeyByteLen) },
			Enabled: func(cluster *v1.ClickHouseCluster) bool {
				return cluster.Spec.Settings.Encryption != nil
			},
		},
	}
)
