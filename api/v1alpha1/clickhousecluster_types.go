package v1alpha1

import (
	"errors"
	"fmt"
	"iter"
	"strconv"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// ClickHouseNetworkPolicySpec configures the NetworkPolicy managed for the ClickHouse cluster.
// The managed policy covers cluster-internal traffic:
// - Inter replica connectivity
// - Access from the operator to the cluster
// Any other ingress, including client connections and metrics scraping, requires user-defined NetworkPolicies.
type ClickHouseNetworkPolicySpec struct {
	// Policy controls whether the operator manages a NetworkPolicy restricting ingress to the cluster Pods.
	// Defaults to "Disabled" when unset.
	// +optional
	// +kubebuilder:default:=Disabled
	Policy NetworkPolicyPolicy `json:"policy,omitempty"`
}

// Enabled returns true if the operator should manage the cluster NetworkPolicy.
func (s *ClickHouseNetworkPolicySpec) Enabled() bool {
	return s != nil && s.Policy == NetworkPolicyEnabled
}

// ClickHouseClusterSpec defines the desired state of ClickHouseCluster.
// +kubebuilder:validation:XValidation:rule="has(self.keeperClusterRef) != has(self.externalKeeper)",message="exactly one of keeperClusterRef or externalKeeper must be set"
// +kubebuilder:validation:XValidation:rule="!has(self.externalReplicas) || self.externalReplicas.all(r, r.shard < (has(self.shardIDOffset) ? self.shardIDOffset : 0) || r.shard >= (has(self.shardIDOffset) ? self.shardIDOffset : 0) + (has(self.shards) ? self.shards : 1) || r.replica < (has(self.replicaIDOffset) ? self.replicaIDOffset : 0) || r.replica >= (has(self.replicaIDOffset) ? self.replicaIDOffset : 0) + (has(self.replicas) ? self.replicas : 3))",message="externalReplicas must not collide with locally managed shard and replica IDs"
// +kubebuilder:validation:XValidation:rule="(has(self.shardIDOffset) ? self.shardIDOffset : 0) == (has(oldSelf.shardIDOffset) ? oldSelf.shardIDOffset : 0)",message="shardIDOffset is immutable"
// +kubebuilder:validation:XValidation:rule="(has(self.replicaIDOffset) ? self.replicaIDOffset : 0) == (has(oldSelf.replicaIDOffset) ? oldSelf.replicaIDOffset : 0)",message="replicaIDOffset is immutable"
type ClickHouseClusterSpec struct {
	// Number of replicas in the single shard.
	// +optional
	// +kubebuilder:default:=3
	// +kubebuilder:validation:Minimum=0
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Replica count in shard"
	Replicas *int32 `json:"replicas"`

	// Number of shards in the cluster.
	// +optional
	// +kubebuilder:default:=1
	// +kubebuilder:validation:Minimum=0
	Shards *int32 `json:"shards"`

	// ShardIDOffset is the starting shard index for locally managed shards.
	// Set distinct offsets across Kubernetes clusters when distributing shards across multiple clusters.
	// Defaults to 0. Cannot be changed after cluster creation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	ShardIDOffset int32 `json:"shardIDOffset,omitempty"`

	// ReplicaIDOffset is the starting replica index within each shard for locally managed replicas.
	// Set distinct non-overlapping offsets across Kubernetes clusters sharing the same shards
	// (for example 0, 10, 20 to leave room for independent scaling in each cluster).
	// Defaults to 0. Cannot be changed after cluster creation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	ReplicaIDOffset int32 `json:"replicaIDOffset,omitempty"`

	// ExternalReplicas lists ClickHouse replicas of the same logical cluster managed outside this Kubernetes cluster
	// (for example, by another clickhouse-operator instance in a different cluster or region).
	// The operator includes them in `remote_servers` and preserves their Keeper metadata during cleanup
	// without creating Kubernetes workloads for them.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=256
	// +kubebuilder:validation:XValidation:rule="self.all(r, self.exists_one(m, m.shard == r.shard && m.replica == r.replica))",message="externalReplicas must not repeat the same shard and replica"
	ExternalReplicas []ExternalClickHouseReplica `json:"externalReplicas,omitempty"`

	// Reference to the KeeperCluster that is used for ClickHouse coordination.
	// When namespace is omitted, the ClickHouseCluster namespace is used.
	// Mutually exclusive with `externalKeeper`, exactly one of them must be set.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Keeper Cluster Reference"
	KeeperClusterRef *KeeperClusterReference `json:"keeperClusterRef,omitempty"`

	// Keeper ensemble that is not managed by this operator, used for ClickHouse coordination.
	// The operator does not own the lifecycle of these servers and only points ClickHouse at them.
	// Mutually exclusive with `keeperClusterRef`, exactly one of them must be set.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="External Keeper"
	ExternalKeeper *ExternalKeeperSpec `json:"externalKeeper,omitempty"`

	// Parameters passed to the ClickHouse pod spec.
	// +optional
	PodTemplate PodTemplateSpec `json:"podTemplate,omitempty"`

	// Parameters passed to the ClickHouse container spec.
	// +optional
	ContainerTemplate ContainerTemplateSpec `json:"containerTemplate,omitempty"`

	// Specification of persistent storage for ClickHouse data.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Data Volume Claim Spec"
	DataVolumeClaimSpec *corev1.PersistentVolumeClaimSpec `json:"dataVolumeClaimSpec,omitempty"`

	// Additional per-pod PVC templates for JBOD / multi-disk storage.
	// Each entry is propagated in StatefulSet volumeClaimTemplate, mounted at `/var/lib/clickhouse/disks/<name>` and
	// added to the generated JBOD storage policy.
	// The set of disks is fixed at creation.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=128
	// +kubebuilder:validation:XValidation:rule="self.all(t, !has(t.metadata) || !t.metadata.name.endsWith('-encrypted'))",message="names ending in '-encrypted' are reserved for generated encrypted disk names"
	AdditionalVolumeClaimTemplates []PersistentVolumeClaimTemplate `json:"additionalVolumeClaimTemplates,omitempty"`

	// Additional labels that are added to resources.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Additional annotations that are added to resources.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// PodDisruptionBudget configures the PDB created for each shard.
	// When unset, the operator defaults to maxUnavailable=1 for single-replica
	// shards and minAvailable=1 for multi-replica shards.
	// +optional
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`

	// NetworkPolicy configures the NetworkPolicy managed for the cluster.
	// +optional
	NetworkPolicy *ClickHouseNetworkPolicySpec `json:"networkPolicy,omitempty"`

	// Configuration parameters for ClickHouse server.
	// +optional
	// +kubebuilder:default:={}
	Settings ClickHouseSettings `json:"settings,omitempty"`

	// ClusterDomain is the Kubernetes cluster domain suffix used for DNS resolution.
	// +optional
	// +kubebuilder:default:="cluster.local"
	ClusterDomain string `json:"clusterDomain,omitempty"`

	// UpgradeChannel specifies the release channel for major version upgrade checks.
	// When empty, only minor updates will be proposed. Allowed values are: stable, lts or specific major.minor version (e.g. 25.8).
	// +optional
	// +kubebuilder:validation:Pattern=`^(lts|stable|\d+\.\d+)?$`
	UpgradeChannel string `json:"upgradeChannel,omitempty"`

	// VersionProbeTemplate overrides for the version detection Job.
	//
	// Deprecated: replaced by imageVersionCatalog in v1alpha2; still used by the v1alpha1 controller.
	// +optional
	VersionProbeTemplate *VersionProbeTemplate `json:"versionProbeTemplate,omitempty"`

	// ImageVersionCatalog maps ClickHouse server container images to the ClickHouse version they contain.
	// The v1alpha1 controller ignores this field and keeps detecting the version with the version probe Job.
	// It exists as a migration preparation step: fill it in before migrating the cluster to v1alpha2,
	// where it replaces the version probe and is required for every custom ClickHouse image.
	// +optional
	// +listType=map
	// +listMapKey=image
	// +kubebuilder:validation:MaxItems=64
	ImageVersionCatalog []ImageVersionEntry `json:"imageVersionCatalog,omitempty"`

	// ExternalSecret is an optional reference to an externally-managed Secret containing cluster secrets.
	// The secret must reside in the same namespace as the cluster.
	// +optional
	ExternalSecret *ExternalSecret `json:"externalSecret,omitempty"`

	// AdditionalPorts declares extra TCP ports to expose on the ClickHouse Pod and the public headless Service.
	// The operator only adds the ports to the Kubernetes resources, it does not configure the ClickHouse server to listen on them.
	// +listType=map
	// +listMapKey=name
	// +optional
	AdditionalPorts []AdditionalPort `json:"additionalPorts,omitempty"`
}

// AdditionalPort declares one extra TCP port to expose on the ClickHouse Pod and the public headless Service.
type AdditionalPort struct {
	// Name uniquely identifies the port within the list. Used as both the container port name and the Service port name.
	// This must be a DNS_LABEL.
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Port is the TCP port number to expose.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// WithDefaults sets default values for ClickHouseClusterSpec fields.
func (s *ClickHouseClusterSpec) WithDefaults() {
	defaultSpec := ClickHouseClusterSpec{
		Replicas: new(int32(DefaultClickHouseReplicaCount)),
		Shards:   new(int32(DefaultClickHouseShardCount)),
		ContainerTemplate: ContainerTemplateSpec{
			Image: ContainerImage{
				Repository: DefaultClickHouseContainerRepository,
				Tag:        DefaultClickHouseContainerTag,
			},
			ImagePullPolicy: DefaultClickHouseContainerPolicy,
		},
		Settings: ClickHouseSettings{
			Logger: LoggerConfig{
				LogToFile: new(true),
				Level:     DefaultLogLevel,
				Size:      DefaultMaxLogFileSize,
				Count:     DefaultMaxLogFiles,
			},
		},
	}

	if err := controllerutil.ApplyDefault(s, defaultSpec); err != nil {
		panic(fmt.Sprintf("unable to apply defaults: %v", err))
	}

	if len(s.ContainerTemplate.Resources.Requests) == 0 &&
		len(s.ContainerTemplate.Resources.Limits) == 0 &&
		len(s.ContainerTemplate.Resources.Claims) == 0 {
		s.ContainerTemplate.Resources = corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(DefaultClickHouseCPURequest),
				corev1.ResourceMemory: resource.MustParse(DefaultClickHouseMemoryRequest),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(DefaultClickHouseCPULimit),
				corev1.ResourceMemory: resource.MustParse(DefaultClickHouseMemoryLimit),
			},
		}
	}

	if s.DataVolumeClaimSpec != nil && len(s.DataVolumeClaimSpec.AccessModes) == 0 {
		s.DataVolumeClaimSpec.AccessModes = []corev1.PersistentVolumeAccessMode{DefaultAccessMode}
	}

	for i, t := range s.AdditionalVolumeClaimTemplates {
		if len(t.Spec.AccessModes) == 0 {
			s.AdditionalVolumeClaimTemplates[i].Spec.AccessModes = []corev1.PersistentVolumeAccessMode{DefaultAccessMode}
		}
	}
}

// ClickHouseSettings defines ClickHouse server settings options.
// +kubebuilder:validation:XValidation:rule="!has(oldSelf.encryption) || has(self.encryption)",message="encryption cannot be disabled after it has been enabled"
type ClickHouseSettings struct {
	// Specifies source and type of the password for `default` ClickHouse user.
	// +optional
	DefaultUserPassword *DefaultPasswordSelector `json:"defaultUserPassword,omitempty"`

	// Configuration of ClickHouse server logging.
	// +optional
	Logger LoggerConfig `json:"logger,omitempty"`

	// Retention in days for the system log tables (`query_log`, `part_log`, `text_log`, `metric_log`,
	// `asynchronous_metric_log`), applied as a table TTL on the next server restart. Defaults to 30 days
	// on new clusters only; clusters created before this field existed keep unbounded tables until it is set.
	// 0 disables the TTL.
	// +optional
	// +kubebuilder:validation:Minimum=0
	SystemLogsTTLDays *int32 `json:"systemLogsTTLDays,omitempty"`

	// TLS settings, allows to configure secure endpoints and certificate verification for ClickHouse server.
	// +optional
	TLS ClusterTLSSpec `json:"tls,omitempty"`

	// Encryption, when set, enables at-rest encryption of table data through a dedicated storage policy.
	// Opt in per table with `SETTINGS storage_policy = '<policyName>'`.
	// +optional
	Encryption *EncryptionSettings `json:"encryption,omitempty"`

	// Enables synchronization of ClickHouse databases to the newly created replicas and cleanup of stale replicas
	// after scale down.
	// Supports only Replicated and integration databases.
	// +optional
	// +kubebuilder:default:=true
	EnableDatabaseSync *bool `json:"enableDatabaseSync,omitempty"`

	// Additional ClickHouse configuration that will be merged with the default one.
	// +nullable
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraConfig runtime.RawExtension `json:"extraConfig,omitempty"`

	// Additional ClickHouse configuration that will be merged with the default one and applied through a
	// configuration reload, without restarting pods. Placing a section here asserts it is reload-safe:
	// a restart-only setting placed here takes effect only at the next restart, without any error.
	// +nullable
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraReloadableConfig runtime.RawExtension `json:"extraReloadableConfig,omitempty"`

	// Additional ClickHouse users configuration that will be merged with the default one.
	// +nullable
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraUsersConfig runtime.RawExtension `json:"extraUsersConfig,omitempty"`
}

// DatabaseSyncEnabled reports whether database schema synchronization is enabled.
func (s *ClickHouseSettings) DatabaseSyncEnabled() bool {
	return s.EnableDatabaseSync == nil || *s.EnableDatabaseSync
}

// EncryptionSettings enables at-rest encryption of table data. When present, the operator generates an
// encrypted ClickHouse storage policy wrapping every data disk; tables opt in via `SETTINGS storage_policy`.
// Encryption cannot be disabled once enabled.
type EncryptionSettings struct {
	// PolicyName is the name of the generated encrypted storage policy.
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="policyName is immutable"
	// +kubebuilder:validation:XValidation:rule="self != 'default'",message="policyName 'default' is reserved; the encrypted policy must not replace the default storage policy"
	// +kubebuilder:default=encrypted
	// +optional
	PolicyName string `json:"policyName,omitempty"`
}

// ClickHouseClusterStatus defines the observed state of ClickHouseCluster.
type ClickHouseClusterStatus struct {
	// +listType=map
	// +listMapKey=type
	// +patchStrategy=merge
	// +patchMergeKey=type
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	Conditions []metav1.Condition `json:"conditions,omitempty"`
	// ReadyReplicas Total number of replicas ready to serve requests.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	ReadyReplicas int32 `json:"readyReplicas"`
	// ConfigurationRevision indicates target configuration revision for every replica.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	ConfigurationRevision string `json:"configurationRevision,omitempty"`
	// StatefulSetRevision indicates target StatefulSet revision for every replica.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	StatefulSetRevision string `json:"statefulSetRevision,omitempty"`

	// CurrentRevision indicates latest applied ClickHouseCluster spec revision.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	CurrentRevision string `json:"currentRevision,omitempty"`
	// UpdateRevision indicates latest requested ClickHouseCluster spec revision.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	UpdateRevision string `json:"updateRevision,omitempty"`
	// ObservedGeneration indicates latest generation observed by controller.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Version indicates the version reported by the container image.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	Version string `json:"version,omitempty"`
	// VersionProbeRevision is the image hash of the last successful version probe.
	// When this matches the current image hash, the cached Version is used directly.
	//
	// Deprecated: the version probe is replaced by spec.imageVersionCatalog in v1alpha2; still used by the v1alpha1 controller.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	VersionProbeRevision string `json:"versionProbeRevision,omitempty"`
}

// KeeperClusterReference identifies the KeeperCluster used by a ClickHouseCluster.
type KeeperClusterReference struct {
	// Name of the KeeperCluster resource.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +kubebuilder:validation:MaxLength=63
	Name string `json:"name"`
	// Namespace of the KeeperCluster resource.
	// When omitted, the ClickHouseCluster namespace is used.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:MaxLength=63
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// NamespacedName resolves the reference to a fully-qualified Kubernetes object key.
func (r *KeeperClusterReference) NamespacedName(defaultNamespace string) types.NamespacedName {
	if r == nil {
		return types.NamespacedName{}
	}

	namespace := r.Namespace
	if namespace == "" {
		namespace = defaultNamespace
	}

	return types.NamespacedName{
		Namespace: namespace,
		Name:      r.Name,
	}
}

// ExternalKeeperTLSPolicy controls how ClickHouse connects to an external Keeper ensemble.
// +kubebuilder:validation:Enum=Enabled;Disabled
type ExternalKeeperTLSPolicy string

const (
	// ExternalKeeperTLSEnabled makes ClickHouse connect to the ensemble over TLS.
	ExternalKeeperTLSEnabled ExternalKeeperTLSPolicy = "Enabled"
	// ExternalKeeperTLSDisabled is the default policy: connections are made in plain text.
	ExternalKeeperTLSDisabled ExternalKeeperTLSPolicy = "Disabled"
)

// ExternalKeeperSpec describes a Keeper ensemble managed outside of this operator.
type ExternalKeeperSpec struct {
	// Servers of the Keeper ensemble ClickHouse connects to for coordination.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=15
	// +kubebuilder:validation:XValidation:rule="self.all(n, self.exists_one(m, m.host.lowerAscii() == n.host.lowerAscii() && m.port == n.port))",message="nodes must not repeat the same host and port"
	// +listType=atomic
	Nodes []ExternalKeeperNode `json:"nodes"`

	// TLS controls whether ClickHouse connects to the ensemble over TLS.
	// The ports in nodes must match the chosen policy.
	// Server certificates are verified against the system trust store and `spec.settings.tls.caBundle`.
	// +optional
	// +kubebuilder:default:=Disabled
	TLS ExternalKeeperTLSPolicy `json:"tls,omitempty"`
}

// ExternalKeeperNode addresses a single server of an external Keeper ensemble.
type ExternalKeeperNode struct {
	// Host name or IP address of the Keeper server. IPv6 addresses must be enclosed in square brackets.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`
	// Port the Keeper server accepts client connections on.
	// +kubebuilder:default:=9181
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`
}

// ExternalReplicaTLSPolicy controls how `remote_servers` connects to an external ClickHouse replica.
// +kubebuilder:validation:Enum=Enabled;Disabled
type ExternalReplicaTLSPolicy string

const (
	// ExternalReplicaTLSEnabled makes `remote_servers` connect to the external replica over TLS.
	ExternalReplicaTLSEnabled ExternalReplicaTLSPolicy = "Enabled"
	// ExternalReplicaTLSDisabled is the default policy: connections are made in plain text.
	ExternalReplicaTLSDisabled ExternalReplicaTLSPolicy = "Disabled"
)

// ExternalClickHouseReplica addresses a single ClickHouse replica managed outside this Kubernetes cluster.
type ExternalClickHouseReplica struct {
	// Shard is the shard index this external replica belongs to.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	Shard int32 `json:"shard"`

	// Replica is the replica index within the shard.
	// Must not collide with any locally managed replica in the same shard.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	Replica int32 `json:"replica"`

	// Host is the DNS name or IP address of the external ClickHouse replica reachable from this cluster.
	// IPv6 addresses must be enclosed in square brackets.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`

	// Port is the native TCP port used for `remote_servers` communication.
	// Defaults to 9001 (the operator internal management TCP port).
	// +optional
	// +kubebuilder:default:=9001
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// TLS controls whether `remote_servers` connects to this external replica over TLS.
	// Server certificates are verified against the system trust store and `spec.settings.tls.caBundle`.
	// +optional
	// +kubebuilder:default:=Disabled
	TLS ExternalReplicaTLSPolicy `json:"tls,omitempty"`
}

// ClickHouseCluster is the Schema for the `clickhouseclusters` API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=chc;clickhouse
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].message"
// +kubebuilder:printcolumn:name="ReadyReplicas",type="number",JSONPath=".status.readyReplicas"
// +kubebuilder:printcolumn:name="Replicas",type="number",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version"
// +kubebuilder:printcolumn:name="ExternalSecret",type="string",priority=1,JSONPath=".status.conditions[?(@.type==\"ExternalSecretValid\")].status"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +operator-sdk:csv:customresourcedefinitions:displayName="ClickHouse Cluster"
// +operator-sdk:csv:customresourcedefinitions:resources={{Pod,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{PersistentVolumeClaim,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{StatefulSet,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{ConfigMap,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{Secret,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{Service,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{PodDisruptionBudget,v1}}
// +kubebuilder:validation:XValidation:rule="has(self.spec)",message="spec is required"
type ClickHouseCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ClickHouseClusterSpec   `json:"spec,omitempty"`
	Status ClickHouseClusterStatus `json:"status,omitempty"`
}

// ClickHouseReplicaID identifies a ClickHouse replica within the cluster.
// +kubebuilder:object:generate=false
type ClickHouseReplicaID struct {
	ShardID int32
	Index   int32
}

// ClickHouseIDFromLabels extracts ClickHouseReplicaID from given labels map.
func ClickHouseIDFromLabels(labels map[string]string) (ClickHouseReplicaID, error) {
	replicaIDStr, ok := labels[controllerutil.LabelClickHouseReplicaID]
	if !ok {
		return ClickHouseReplicaID{}, fmt.Errorf("missing replica ID label: %w", ErrNotReplicaResource)
	}

	shardIDStr, ok := labels[controllerutil.LabelClickHouseShardID]
	if !ok {
		return ClickHouseReplicaID{}, errors.New("missing shard ID label")
	}

	shardID, err := strconv.ParseInt(shardIDStr, 10, 32)
	if err != nil {
		return ClickHouseReplicaID{}, fmt.Errorf("invalid shard ID %q: %w", shardIDStr, err)
	}

	index, err := strconv.ParseInt(replicaIDStr, 10, 32)
	if err != nil {
		return ClickHouseReplicaID{}, fmt.Errorf("invalid replica ID %q: %w", replicaIDStr, err)
	}

	return ClickHouseReplicaID{
		ShardID: int32(shardID),
		Index:   int32(index),
	}, nil
}

// Labels returns labels that should be set for every resource related to the specified replica.
func (id ClickHouseReplicaID) Labels() map[string]string {
	return map[string]string{
		controllerutil.LabelClickHouseShardID:   strconv.Itoa(int(id.ShardID)),
		controllerutil.LabelClickHouseReplicaID: strconv.Itoa(int(id.Index)),
	}
}

var _ logr.Marshaler = ClickHouseReplicaID{}

// MarshalLog implements logr.Marshaler interface for pretty printing in logs.
func (id ClickHouseReplicaID) MarshalLog() any {
	return id.String()
}

func (id ClickHouseReplicaID) String() string {
	return fmt.Sprintf("(%d:%d)", id.ShardID, id.Index)
}

// NamespacedName returns NamespacedName for the ClickHouseCluster.
func (v *ClickHouseCluster) NamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: v.Namespace,
		Name:      v.Name,
	}
}

// GetStatus returns pointer to ClickHouseClusterStatus.
func (v *ClickHouseCluster) GetStatus() *ClickHouseClusterStatus {
	return &v.Status
}

// GetConditions returns pointer to the conditions slice.
func (v *ClickHouseClusterStatus) GetConditions() *[]metav1.Condition {
	if v.Conditions == nil {
		v.Conditions = []metav1.Condition{}
	}

	return &v.Conditions
}

// SpecificName returns cluster name with role suffix.
func (v *ClickHouseCluster) SpecificName() string {
	return v.Name + "-clickhouse"
}

// SpecificResourceName returns owned resource name with suffix.
// Base name is truncated to fit in length limits.
func (v *ClickHouseCluster) SpecificResourceName(suffix string) string {
	return resourceName(v.SpecificName(), suffix)
}

// Shards returns requested number of shards in the ClickHouseCluster.
func (v *ClickHouseCluster) Shards() int32 {
	if v.Spec.Shards == nil {
		return DefaultClickHouseShardCount
	}

	return *v.Spec.Shards
}

// Replicas returns requested number of replicas in each shard of the ClickHouseCluster.
func (v *ClickHouseCluster) Replicas() int32 {
	if v.Spec.Replicas == nil {
		return DefaultClickHouseReplicaCount
	}

	return *v.Spec.Replicas
}

// ShardIDs returns sequence of locally managed shard IDs in the ClickHouseCluster.
func (v *ClickHouseCluster) ShardIDs() iter.Seq[int32] {
	return func(yield func(int32) bool) {
		for i := range v.Shards() {
			if !yield(v.Spec.ShardIDOffset + i) {
				return
			}
		}
	}
}

// ReplicaIndexes returns sequence of locally managed replica indexes within each shard.
func (v *ClickHouseCluster) ReplicaIndexes() iter.Seq[int32] {
	return func(yield func(int32) bool) {
		for i := range v.Replicas() {
			if !yield(v.Spec.ReplicaIDOffset + i) {
				return
			}
		}
	}
}

// ReplicaIDs returns sequence of ClickHouseReplicaID for every locally managed replica in the ClickHouseCluster.
func (v *ClickHouseCluster) ReplicaIDs() iter.Seq[ClickHouseReplicaID] {
	return func(yield func(ClickHouseReplicaID) bool) {
		for shard := range v.ShardIDs() {
			for index := range v.ReplicaIndexes() {
				if !yield(ClickHouseReplicaID{ShardID: shard, Index: index}) {
					return
				}
			}
		}
	}
}

// ShardObsolete reports whether the shard ID is outside the desired local shard range.
func (v *ClickHouseCluster) ShardObsolete(shardID int32) bool {
	return shardID < v.Spec.ShardIDOffset || shardID >= v.Spec.ShardIDOffset+v.Shards()
}

// ReplicaObsolete reports whether the replica is outside the desired local shard and replica ranges and is due for removal.
func (v *ClickHouseCluster) ReplicaObsolete(id ClickHouseReplicaID) bool {
	return v.ShardObsolete(id.ShardID) || id.Index < v.Spec.ReplicaIDOffset || id.Index >= v.Spec.ReplicaIDOffset+v.Replicas()
}

// IsExternalReplica reports whether the replica ID matches a configured external replica.
func (v *ClickHouseCluster) IsExternalReplica(id ClickHouseReplicaID) bool {
	for _, ext := range v.Spec.ExternalReplicas {
		if ext.Shard == id.ShardID && ext.Replica == id.Index {
			return true
		}
	}

	return false
}

// HeadlessServiceName returns name of the headless service for the ClickHouseCluster.
func (v *ClickHouseCluster) HeadlessServiceName() string {
	return v.SpecificResourceName("headless")
}

// InternalServiceNameByReplicaID returns name of the internal headless Service for a replica.
func (v *ClickHouseCluster) InternalServiceNameByReplicaID(id ClickHouseReplicaID) string {
	return v.SpecificResourceName(fmt.Sprintf("internal-%d-%d", id.ShardID, id.Index))
}

// PodDisruptionBudgetNameByShard returns name of the PodDisruptionBudget for the specific shard.
func (v *ClickHouseCluster) PodDisruptionBudgetNameByShard(shard int32) string {
	return v.SpecificResourceName(strconv.FormatInt(int64(shard), 10))
}

// SecretName returns name of the Secret with cluster secret values.
// When ExternalSecret is configured, returns the external secret name instead of the operator-generated one.
func (v *ClickHouseCluster) SecretName() string {
	if v.Spec.ExternalSecret != nil {
		return v.Spec.ExternalSecret.Name
	}

	return v.SpecificResourceName("")
}

// ConfigMapNameByReplicaID returns name of the ConfigMap for the specific replica.
func (v *ClickHouseCluster) ConfigMapNameByReplicaID(id ClickHouseReplicaID) string {
	return v.SpecificResourceName(fmt.Sprintf("%d-%d", id.ShardID, id.Index))
}

// StatefulSetNameByReplicaID returns name of the StatefulSet for the specific replica.
func (v *ClickHouseCluster) StatefulSetNameByReplicaID(id ClickHouseReplicaID) string {
	return v.SpecificResourceName(fmt.Sprintf("%d-%d", id.ShardID, id.Index))
}

// KeeperClusterNamespacedName returns the fully-qualified KeeperCluster reference.
func (v *ClickHouseCluster) KeeperClusterNamespacedName() types.NamespacedName {
	return v.Spec.KeeperClusterRef.NamespacedName(v.Namespace)
}

// HostnameByID returns domain name for the specific replica to access within Kubernetes cluster.
func (v *ClickHouseCluster) HostnameByID(id ClickHouseReplicaID) string {
	return formatPodHostname(v.StatefulSetNameByReplicaID(id), v.HeadlessServiceName(), v.Namespace, v.Spec.ClusterDomain)
}

// InternalHostnameByID returns the internal domain name for the specific replica.
func (v *ClickHouseCluster) InternalHostnameByID(id ClickHouseReplicaID) string {
	return formatServiceHostname(v.InternalServiceNameByReplicaID(id), v.Namespace, v.Spec.ClusterDomain)
}

// +kubebuilder:object:root=true

// ClickHouseClusterList contains a list of ClickHouseCluster.
type ClickHouseClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []ClickHouseCluster `json:"items"`
}
