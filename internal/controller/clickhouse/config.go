package clickhouse

import (
	"cmp"
	_ "embed"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"
	"text/template"

	"gopkg.in/yaml.v2"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal"
	"github.com/ClickHouse/clickhouse-operator/internal/controller"
	"github.com/ClickHouse/clickhouse-operator/internal/controller/keeper"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
)

var (
	//go:embed templates/base.yaml.tmpl
	baseConfigTemplateStr string
	//go:embed templates/cluster.yaml.tmpl
	clusterConfigTemplateStr string
	//go:embed templates/named_collections.yaml.tmpl
	namedCollectionsTemplateStr string
	//go:embed templates/network.yaml.tmpl
	networkConfigTemplateStr string
	//go:embed templates/log_tables.yaml.tmpl
	logTablesConfigTemplateStr string
	//go:embed templates/users.yaml.tmpl
	userConfigTemplateStr string
	//go:embed templates/client.yaml.tmpl
	clientConfigTemplateStr string
	//go:embed templates/storage_jbod.yaml.tmpl
	storageJBODConfigTemplateStr string

	generators []configGenerator
)

func init() {
	templateFuncs := template.FuncMap{
		"yaml": func(v any) (string, error) {
			data, err := yaml.Marshal(v)
			return string(data), err
		},
		"indent": func(countRaw any, strRaw any) (string, error) {
			count, ok := countRaw.(int)
			if !ok {
				return "", fmt.Errorf("indent: expected int for indentation value, got %T", countRaw)
			}

			str, ok := strRaw.(string)
			if !ok {
				return "", fmt.Errorf("indent: expected string for content value, got %T", strRaw)
			}

			builder := strings.Builder{}
			indentation := strings.Repeat(" ", count)

			for line := range strings.SplitSeq(str, "\n") {
				if _, err := fmt.Fprintf(&builder, "%s%s\n", indentation, line); err != nil {
					return "", fmt.Errorf("failed to write indented line: %w", err)
				}
			}

			return builder.String(), nil
		},
	}

	for _, templateSpec := range []struct {
		Path            string
		Filename        string
		Raw             string
		Generator       configGeneratorFunc
		Enabled         func(r *clickhouseReconciler) bool
		RequiresRestart bool
	}{{
		Path:            ConfigPath,
		Filename:        ConfigFileName,
		Raw:             baseConfigTemplateStr,
		Generator:       baseConfigGenerator,
		RequiresRestart: true,
	}, {
		Path:      path.Join(ConfigPath, ConfigDPath),
		Filename:  "00-cluster.yaml",
		Raw:       clusterConfigTemplateStr,
		Generator: clusterConfigGenerator,
	}, {
		Path:            path.Join(ConfigPath, ConfigDPath),
		Filename:        "00-network.yaml",
		Raw:             networkConfigTemplateStr,
		Generator:       networkConfigGenerator,
		RequiresRestart: true,
	}, {
		Path:      path.Join(ConfigPath, ConfigDPath),
		Filename:  "00-logs-tables.yaml",
		Raw:       logTablesConfigTemplateStr,
		Generator: logTablesConfigGenerator,
	}, {
		Path:      path.Join(ConfigPath, ConfigDPath),
		Filename:  "00-named-collections.yaml",
		Raw:       namedCollectionsTemplateStr,
		Generator: namedCollectionsConfigGenerator,
		Enabled: func(r *clickhouseReconciler) bool {
			return upgrade.VersionAtLeast(r.Cluster.Status.Version, minVersionNamedCollections)
		},
	}, {
		Path:      ConfigPath,
		Filename:  UsersFileName,
		Raw:       userConfigTemplateStr,
		Generator: userConfigGenerator,
	}, {
		Path:      ClientConfigPath,
		Filename:  ClientConfigFileName,
		Raw:       clientConfigTemplateStr,
		Generator: clientConfigGenerator,
	}, {
		Path:      path.Join(ConfigPath, ConfigDPath),
		Filename:  "10-storage-jbod.yaml",
		Raw:       storageJBODConfigTemplateStr,
		Generator: storageJBODConfigGenerator,
		Enabled: func(r *clickhouseReconciler) bool {
			return len(r.Cluster.Spec.AdditionalVolumeClaimTemplates) > 0 || r.Cluster.Spec.Settings.Encryption != nil
		},
	}} {
		tmpl := template.Must(template.New("").Funcs(templateFuncs).Parse(templateSpec.Raw))

		generators = append(generators, &templateConfigGenerator{
			filename:        templateSpec.Filename,
			path:            templateSpec.Path,
			template:        tmpl,
			generator:       templateSpec.Generator,
			enabled:         templateSpec.Enabled,
			requiresRestart: templateSpec.RequiresRestart,
		})
	}

	generators = append(generators,
		&extraConfigGenerator{
			Name:            ExtraConfigFileName,
			ConfigSubPath:   ConfigDPath,
			requiresRestart: true,
			Getter:          func(r *clickhouseReconciler) []byte { return r.Cluster.Spec.Settings.ExtraConfig.Raw },
		},
		&extraConfigGenerator{
			Name:          ExtraReloadableConfigFileName,
			ConfigSubPath: ConfigDPath,
			Getter:        func(r *clickhouseReconciler) []byte { return r.Cluster.Spec.Settings.ExtraReloadableConfig.Raw },
		},
		&extraConfigGenerator{
			Name:          ExtraUsersConfigFileName,
			ConfigSubPath: UsersDPath,
			Getter:        func(r *clickhouseReconciler) []byte { return r.Cluster.Spec.Settings.ExtraUsersConfig.Raw },
		})
}

type configGenerator interface {
	Filename() string
	Path() string
	ConfigKey() string
	Enabled(r *clickhouseReconciler) bool
	RequiresRestart() bool
	Generate(r *clickhouseReconciler, id v1.ClickHouseReplicaID) (string, error)
}

type templateConfigGenerator struct {
	filename        string
	path            string
	template        *template.Template
	generator       configGeneratorFunc
	enabled         func(r *clickhouseReconciler) bool
	requiresRestart bool
}

func (g *templateConfigGenerator) Filename() string {
	return g.filename
}

func (g *templateConfigGenerator) Path() string {
	return g.path
}

func (g *templateConfigGenerator) ConfigKey() string {
	return controllerutil.PathToName(path.Join(g.path, g.filename))
}

func (g *templateConfigGenerator) Enabled(r *clickhouseReconciler) bool {
	return g.enabled == nil || g.enabled(r)
}

func (g *templateConfigGenerator) RequiresRestart() bool {
	return g.requiresRestart
}

func (g *templateConfigGenerator) Generate(r *clickhouseReconciler, id v1.ClickHouseReplicaID) (string, error) {
	data, err := g.generator(g.template, r, id)
	if err != nil {
		return "", fmt.Errorf("generate config %s: %w", g.filename, err)
	}

	return data, nil
}

type configGeneratorFunc func(tmpl *template.Template, r *clickhouseReconciler, id v1.ClickHouseReplicaID) (string, error)

type baseConfigParams struct {
	Path string
	Log  controller.LoggerConfig

	DistributedDDLPath        string
	DistributedDDLProfileName string
	UsersXMLPath              string
	UsersZookeeperPath        string
	UDFZookeeperPath          string

	OpenSSL controller.OpenSSLConfig
}

func baseConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	openSSL := controller.OpenSSLConfig{}
	if r.Cluster.Spec.Settings.TLS.Enabled {
		openSSL = controller.OpenSSLConfig{
			Server: controller.OpenSSLParams{
				CertificateFile:     path.Join(TLSConfigPath, CertificateFilename),
				PrivateKeyFile:      path.Join(TLSConfigPath, KeyFilename),
				VerificationMode:    controller.OpenSSLVerificationModeRelaxed,
				DisableProtocols:    controller.OpenSSLDisabledProtocols,
				PreferServerCiphers: true,
			},
		}
	}

	if r.Cluster.Spec.Settings.TLS.CABundle != nil {
		openSSL.Client.CAConfig = path.Join(TLSConfigPath, CustomCAFilename)
		openSSL.Client.VerificationMode = controller.OpenSSLVerificationModeRelaxed
		openSSL.Client.DisableProtocols = controller.OpenSSLDisabledProtocols
		openSSL.Client.PreferServerCiphers = true
	}

	params := baseConfigParams{
		Path: internal.ClickHouseDataPath,
		Log:  controller.GenerateLoggerConfig(r.Cluster.Spec.Settings.Logger, LogPath, "clickhouse-server"),

		DistributedDDLPath:        KeeperPathDistributedDDL,
		DistributedDDLProfileName: DefaultProfileName,
		UsersXMLPath:              UsersFileName,
		UsersZookeeperPath:        KeeperPathUsers,
		UDFZookeeperPath:          KeeperPathUDF,

		OpenSSL: openSSL,
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template base config: %w", err)
	}

	return builder.String(), nil
}

type clusterConfigParams struct {
	Macros []macro

	KeeperNodes       []keeperNode
	KeeperIdentityEnv string

	ClusterSecretEnv string
	ClusterShards    []clusterShard

	NamedCollections []namedCollection
}

type clusterShard struct {
	Replicas []clusterReplica
}

type clusterReplica struct {
	Host   string
	Port   int32
	Secure bool
}

type macro struct {
	Name  string
	Value any
}
type keeperNode struct {
	Host   string
	Port   int32
	Secure bool
}

type namedCollection struct {
	Name   string
	Values []namedCollectionValue
}

type namedCollectionValue struct {
	Key   string
	Value string
}

// keeperNodes returns the Keeper servers ClickHouse connects to.
func (r *clickhouseReconciler) keeperNodes() []keeperNode {
	if external := r.Cluster.Spec.ExternalKeeper; external != nil {
		secure := external.TLS == v1.ExternalKeeperTLSEnabled

		nodes := make([]keeperNode, 0, len(external.Nodes))
		for _, node := range external.Nodes {
			nodes = append(nodes, keeperNode{
				Host:   node.Host,
				Port:   node.Port,
				Secure: secure,
			})
		}

		return nodes
	}

	nodes := make([]keeperNode, 0, int(r.keeper.Replicas())+len(r.keeper.Spec.ExternalPeers))
	secure := r.keeper.Spec.Settings.TLS.Enabled

	defaultPort := int32(keeper.PortNative)
	if secure {
		defaultPort = keeper.PortNativeSecure
	}

	for _, host := range r.keeper.Hostnames() {
		nodes = append(nodes, keeperNode{
			Host:   host,
			Port:   defaultPort,
			Secure: secure,
		})
	}

	externalPeers := slices.Clone(r.keeper.Spec.ExternalPeers)
	slices.SortFunc(externalPeers, func(a, b v1.ExternalKeeperPeer) int {
		return cmp.Compare(a.ID, b.ID)
	})

	for _, peer := range externalPeers {
		port := defaultPort
		if peer.ClientPort > 0 {
			port = peer.ClientPort
		}

		nodes = append(nodes, keeperNode{
			Host:   peer.Host,
			Port:   port,
			Secure: secure,
		})
	}

	return nodes
}

func (r *clickhouseReconciler) clusterShards() []clusterShard {
	type indexedReplica struct {
		index   int32
		replica clusterReplica
	}

	byShard := map[int32][]indexedReplica{}

	for id := range r.Cluster.ReplicaIDs() {
		byShard[id.ShardID] = append(byShard[id.ShardID], indexedReplica{
			index: id.Index,
			replica: clusterReplica{
				Host: r.Cluster.InternalHostnameByID(id),
				Port: PortManagement,
			},
		})
	}

	for _, ext := range r.Cluster.Spec.ExternalReplicas {
		port := ext.Port
		if port == 0 {
			port = PortManagement
		}

		byShard[ext.Shard] = append(byShard[ext.Shard], indexedReplica{
			index: ext.Replica,
			replica: clusterReplica{
				Host:   ext.Host,
				Port:   port,
				Secure: ext.TLS == v1.ExternalReplicaTLSEnabled,
			},
		})
	}

	shardIDs := make([]int32, 0, len(byShard))
	for shardID := range byShard {
		shardIDs = append(shardIDs, shardID)
	}

	slices.Sort(shardIDs)

	shards := make([]clusterShard, 0, len(shardIDs))
	for _, shardID := range shardIDs {
		entries := byShard[shardID]
		slices.SortFunc(entries, func(a, b indexedReplica) int {
			return cmp.Compare(a.index, b.index)
		})

		replicas := make([]clusterReplica, 0, len(entries))
		for _, entry := range entries {
			replicas = append(replicas, entry.replica)
		}

		shards = append(shards, clusterShard{Replicas: replicas})
	}

	return shards
}

func clusterConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, id v1.ClickHouseReplicaID) (string, error) {
	keeperNodes := r.keeperNodes()

	params := clusterConfigParams{
		Macros: []macro{
			{Name: "cluster", Value: DefaultClusterName},
			{Name: "shard", Value: id.ShardID},
			{Name: "replica", Value: id.Index},
		},

		KeeperNodes:       keeperNodes,
		KeeperIdentityEnv: EnvKeeperIdentity,

		ClusterSecretEnv: EnvClusterSecret,
		ClusterShards:    r.clusterShards(),

		NamedCollections: []namedCollection{{
			Name: OperatorNamedCollectionName,
			Values: []namedCollectionValue{{
				Key:   OperatorConfigRevisionField,
				Value: r.revs.ReloadConfigRevision,
			}},
		}},
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template cluster config: %w", err)
	}

	return builder.String(), nil
}

type networkConfigParams struct {
	InterserverHTTPHost           string
	InterserverHTTPPort           uint16
	InterserverHTTPUser           string
	InterserverHTTPPasswordEnvVar string
	ManagementPort                uint16
	Protocols                     []namedProtocol
}

type namedProtocol struct {
	Name     string
	Protocol protocol
}

func networkConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, id v1.ClickHouseReplicaID) (string, error) {
	var protocols []namedProtocol
	for name, proto := range buildProtocols(r.Cluster) {
		if name == protocolTypeInterserver || name == protocolTypeManagement {
			continue
		}

		protocols = append(protocols, namedProtocol{
			Name:     name,
			Protocol: proto,
		})
	}

	controllerutil.SortKey(protocols, func(p namedProtocol) string { return p.Name })

	params := networkConfigParams{
		InterserverHTTPHost:           r.Cluster.InternalHostnameByID(id),
		InterserverHTTPPort:           PortInterserver,
		InterserverHTTPUser:           InterserverUserName,
		InterserverHTTPPasswordEnvVar: EnvInterserverPassword,
		ManagementPort:                PortManagement,
		Protocols:                     protocols,
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template network config: %w", err)
	}

	return builder.String(), nil
}

// systemLogTables are the system log tables the operator enables and bounds with SystemLogsTTLDays.
var systemLogTables = []string{"query_log", "part_log", "text_log", "asynchronous_metric_log", "metric_log"}

type logTablesParams struct {
	Tables []string
	// TTLDays of 0 renders the tables without a TTL.
	TTLDays int32
}

func logTablesConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	params := logTablesParams{Tables: systemLogTables}
	if ttl := r.Cluster.Spec.Settings.SystemLogsTTLDays; ttl != nil {
		params.TTLDays = *ttl
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template log tables: %w", err)
	}

	return builder.String(), nil
}

type userConfigParams struct {
	DefaultUserPasswordEnv   string
	DefaultUserType          string
	DefaultProfileName       string
	OperatorUserName         string
	OperatorUserPasswordHash string
	OperatorProfileName      string
	ReloadConfigRevision     string
}

func userConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	passEnv := EnvDefaultUserPassword

	passType := ""
	if r.Cluster.Spec.Settings.DefaultUserPassword == nil {
		passEnv = ""
	} else {
		passType = r.Cluster.Spec.Settings.DefaultUserPassword.PasswordType
	}

	params := userConfigParams{
		DefaultUserPasswordEnv:   passEnv,
		DefaultUserType:          passType,
		DefaultProfileName:       DefaultProfileName,
		OperatorUserName:         OperatorManagementUsername,
		OperatorUserPasswordHash: controllerutil.Sha256Hash(r.secret.Data[SecretKeyManagementPassword]),
		OperatorProfileName:      OperatorSettingsProfileName,
		ReloadConfigRevision:     r.revs.ReloadConfigRevision,
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template user config: %w", err)
	}

	return builder.String(), nil
}

type clientConfigParams struct {
	ManagementPort         uint16
	DefaultUserPasswordEnv string
}

func clientConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	params := clientConfigParams{
		ManagementPort:         PortManagement,
		DefaultUserPasswordEnv: "",
	}

	// Only plaintext password could be set in client config.
	if r.Cluster.Spec.Settings.DefaultUserPassword != nil && r.Cluster.Spec.Settings.DefaultUserPassword.PasswordType == "password" {
		params.DefaultUserPasswordEnv = EnvDefaultUserPassword
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template client config: %w", err)
	}

	return builder.String(), nil
}

type namedCollectionsConfigParams struct {
	NamedCollectionsKeyEnv string
	NamedCollectionsPath   string
}

func namedCollectionsConfigGenerator(tmpl *template.Template, _ *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	params := namedCollectionsConfigParams{
		NamedCollectionsKeyEnv: EnvNamedCollectionsKey,
		NamedCollectionsPath:   KeeperPathNamedCollections,
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template named collections config: %w", err)
	}

	return builder.String(), nil
}

type additionalDisk struct {
	Name string
	Path string
}

// storageConfigParams is the template data for the storage configuration (JBOD disks and/or encryption).
type storageConfigParams struct {
	AdditionalDisks []additionalDisk
	Encryption      *encryptionParams
}

type encryptionParams struct {
	PolicyName string
	KeyEnv     string
	Algorithm  string
	Disks      []encryptedDisk
}

// encryptedDisk is a ClickHouse `encrypted` disk wrapping a physical disk.
type encryptedDisk struct {
	Name        string
	WrappedDisk string
	Path        string
}

func storageJBODConfigGenerator(tmpl *template.Template, r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	disks := make([]additionalDisk, 0, len(r.Cluster.Spec.AdditionalVolumeClaimTemplates))
	for _, d := range r.Cluster.Spec.AdditionalVolumeClaimTemplates {
		disks = append(disks, additionalDisk{
			Name: strings.ReplaceAll(d.Name, "-", "_"),
			Path: AdditionalDiskBasePath + d.Name + "/",
		})
	}

	params := storageConfigParams{AdditionalDisks: disks}

	if enc := r.Cluster.Spec.Settings.Encryption; enc != nil {
		policyName := enc.PolicyName
		encrypted := make([]encryptedDisk, 0, 1+len(disks))
		encrypted = append(encrypted, encryptedDisk{
			Name:        DefaultDiskName + EncryptedDiskNameSuffix,
			WrappedDisk: DefaultDiskName,
			Path:        EncryptedDiskSubPath,
		})

		for _, d := range disks {
			encrypted = append(encrypted, encryptedDisk{
				Name:        d.Name + EncryptedDiskNameSuffix,
				WrappedDisk: d.Name,
				Path:        EncryptedDiskSubPath,
			})
		}

		params.Encryption = &encryptionParams{
			PolicyName: policyName,
			KeyEnv:     EnvDiskEncryptionKey,
			Algorithm:  DiskEncryptionAlgorithm,
			Disks:      encrypted,
		}
	}

	builder := strings.Builder{}
	if err := tmpl.Execute(&builder, params); err != nil {
		return "", fmt.Errorf("template storage config: %w", err)
	}

	return builder.String(), nil
}

type extraConfigGenerator struct {
	Name            string
	ConfigSubPath   string
	requiresRestart bool
	Getter          func(r *clickhouseReconciler) []byte
}

func (g *extraConfigGenerator) Filename() string {
	return g.Name
}

func (g *extraConfigGenerator) Path() string {
	return path.Join(ConfigPath, g.ConfigSubPath)
}

func (g *extraConfigGenerator) ConfigKey() string {
	return g.Name
}

func (g *extraConfigGenerator) Enabled(r *clickhouseReconciler) bool {
	return len(g.Getter(r)) > 0
}

func (g *extraConfigGenerator) RequiresRestart() bool {
	return g.requiresRestart
}

func (g *extraConfigGenerator) Generate(r *clickhouseReconciler, _ v1.ClickHouseReplicaID) (string, error) {
	if !g.Enabled(r) {
		return "", errors.New("extra config generator called, but no extra config provided")
	}

	return string(g.Getter(r)), nil
}
