package v1alpha1

import (
	"fmt"
	"iter"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// KeeperNetworkPolicySpec configures the NetworkPolicy managed for the Keeper cluster.
// The managed policy covers cluster-internal traffic:
// - Inter replica connectivity
// - Access from the operator to the cluster
// - Access from ClickHouse clusters referencing this Keeper cluster
// Any other ingress, including metrics scraping, requires user-defined NetworkPolicies.
type KeeperNetworkPolicySpec struct {
	// Policy controls whether the operator manages a NetworkPolicy restricting ingress to the Keeper Pods.
	// Defaults to "Disabled" when unset.
	// +optional
	// +kubebuilder:default:=Disabled
	Policy NetworkPolicyPolicy `json:"policy,omitempty"`
}

// Enabled returns true if the operator should manage the Keeper cluster NetworkPolicy.
func (s *KeeperNetworkPolicySpec) Enabled() bool {
	return s != nil && s.Policy == NetworkPolicyEnabled
}

// KeeperClusterSpec defines the desired state of KeeperCluster.
// +kubebuilder:validation:XValidation:rule="(has(self.externalPeers) && size(self.externalPeers) > 0) || !has(self.replicas) || self.replicas == 0 || self.replicas % 2 == 1",message="replicas must be odd (or 0) unless externalPeers is configured"
// +kubebuilder:validation:XValidation:rule="!has(self.externalPeers) || (has(self.replicas) ? self.replicas : 3) + size(self.externalPeers) <= 15",message="total Keeper ensemble size (replicas + externalPeers) must not exceed 15"
// +kubebuilder:validation:XValidation:rule="!has(self.externalPeers) || self.externalPeers.all(p, p.id < (has(self.replicaIDOffset) ? self.replicaIDOffset : 0) || p.id >= (has(self.replicaIDOffset) ? self.replicaIDOffset : 0) + (has(self.replicas) ? self.replicas : 3))",message="externalPeers must not collide with locally managed replica IDs"
// +kubebuilder:validation:XValidation:rule="(has(self.replicaIDOffset) ? self.replicaIDOffset : 0) == (has(oldSelf.replicaIDOffset) ? oldSelf.replicaIDOffset : 0)",message="replicaIDOffset is immutable"
type KeeperClusterSpec struct {
	// Number of locally managed replicas in the cluster.
	// Must be odd (or 0) when `externalPeers` is empty; may be any value from 0 to 15 when `externalPeers` is set,
	// as long as `replicas + len(externalPeers) <= 15`.
	// +optional
	// +kubebuilder:default:=3
	// +kubebuilder:validation:Enum=0;1;2;3;4;5;6;7;8;9;10;11;12;13;14;15
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Replica count"
	Replicas *int32 `json:"replicas"`

	// ReplicaIDOffset is the starting Raft server ID for locally managed replicas.
	// Set distinct non-overlapping offsets across Kubernetes clusters participating in the same Keeper ensemble
	// (for example 0, 10, 20 to leave room for independent scaling in each cluster).
	// Defaults to 0. Cannot be changed after cluster creation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	ReplicaIDOffset int32 `json:"replicaIDOffset,omitempty"`

	// ExternalPeers lists Raft peers of the same Keeper ensemble managed outside this Kubernetes cluster
	// (for example, by another clickhouse-operator instance in a different cluster or region).
	// The operator includes them in `raft_configuration` without creating Kubernetes workloads for them.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=14
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q.id == p.id))",message="externalPeers must not repeat the same id"
	// +kubebuilder:validation:XValidation:rule="self.all(p, self.exists_one(q, q.host.lowerAscii() == p.host.lowerAscii() && q.port == p.port))",message="externalPeers must not repeat the same host and port"
	ExternalPeers []ExternalKeeperPeer `json:"externalPeers,omitempty"`

	// Parameters passed to the Keeper pod spec.
	// +optional
	PodTemplate PodTemplateSpec `json:"podTemplate,omitempty"`

	// Parameters passed to the Keeper container spec.
	// +optional
	ContainerTemplate ContainerTemplateSpec `json:"containerTemplate,omitempty"`

	// Specification of persistent storage for ClickHouse Keeper data.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=spec,displayName="Data Volume Claim Spec"
	DataVolumeClaimSpec *corev1.PersistentVolumeClaimSpec `json:"dataVolumeClaimSpec,omitempty"`

	// Additional labels that are added to resources.
	// +optional
	Labels map[string]string `json:"labels,omitempty"`

	// Additional annotations that are added to resources.
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// PodDisruptionBudget configures the PDB created for the Keeper cluster.
	// When unset, the operator defaults to maxUnavailable=replicas/2
	// (preserving quorum for a 2F+1 cluster); single-replica clusters use maxUnavailable=1.
	// +optional
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`

	// NetworkPolicy configures the NetworkPolicy managed for the Keeper cluster.
	// +optional
	NetworkPolicy *KeeperNetworkPolicySpec `json:"networkPolicy,omitempty"`

	// Configuration parameters for ClickHouse Keeper server.
	// +optional
	Settings KeeperSettings `json:"settings,omitempty"`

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
	// Deprecated: Keeper version probe Jobs are not used; this field is retained for backward compatibility.
	// +optional
	VersionProbeTemplate *VersionProbeTemplate `json:"versionProbeTemplate,omitempty"`
}

// WithDefaults sets default values for KeeperClusterSpec fields.
func (s *KeeperClusterSpec) WithDefaults() {
	defaultSpec := KeeperClusterSpec{
		Replicas: new(int32(DefaultKeeperReplicaCount)),
		ContainerTemplate: ContainerTemplateSpec{
			Image: ContainerImage{
				Repository: DefaultKeeperContainerRepository,
				Tag:        DefaultKeeperContainerTag,
			},
			ImagePullPolicy: DefaultKeeperContainerPolicy,
		},
		Settings: KeeperSettings{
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
				corev1.ResourceCPU:    resource.MustParse(DefaultKeeperCPURequest),
				corev1.ResourceMemory: resource.MustParse(DefaultKeeperMemoryRequest),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(DefaultKeeperCPULimit),
				corev1.ResourceMemory: resource.MustParse(DefaultKeeperMemoryLimit),
			},
		}
	}

	if s.DataVolumeClaimSpec != nil && len(s.DataVolumeClaimSpec.AccessModes) == 0 {
		s.DataVolumeClaimSpec.AccessModes = []corev1.PersistentVolumeAccessMode{DefaultAccessMode}
	}
}

// ExternalKeeperPeer addresses a single Raft peer of a Keeper ensemble managed outside this Kubernetes cluster.
type ExternalKeeperPeer struct {
	// ID is the unique Raft server ID of the external peer.
	// Must not collide with any locally managed replica ID or another external peer ID.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	ID int32 `json:"id"`

	// Host is the DNS name or IP address of the external peer reachable from this cluster.
	// IPv6 addresses must be enclosed in square brackets.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Host string `json:"host"`

	// Port is the Raft inter-server communication port of the external peer.
	// Defaults to 9234.
	// +optional
	// +kubebuilder:default:=9234
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port,omitempty"`

	// ClientPort is the Keeper client port of the external peer, used when a ClickHouseCluster
	// references this KeeperCluster via keeperClusterRef.
	// When omitted, defaults to 2181 (or 2281 when TLS is enabled on this KeeperCluster).
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	ClientPort int32 `json:"clientPort,omitempty"`
}

// KeeperSettings defines ClickHouse Keeper server configuration.
type KeeperSettings struct {
	// Configuration of ClickHouse Keeper server logging.
	// +optional
	Logger LoggerConfig `json:"logger,omitempty"`

	// TLS settings, allows to configure secure endpoints and certificate verification for ClickHouse Keeper server.
	// +optional
	TLS ClusterTLSSpec `json:"tls,omitempty"`

	// Additional ClickHouse Keeper configuration that will be merged with the default one.
	// +nullable
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	ExtraConfig runtime.RawExtension `json:"extraConfig,omitempty"`
}

// KeeperClusterStatus defines the observed state of KeeperCluster.
type KeeperClusterStatus struct {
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

	// CurrentRevision indicates latest applied KeeperCluster spec revision.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	CurrentRevision string `json:"currentRevision,omitempty"`
	// UpdateRevision indicates latest requested KeeperCluster spec revision.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	UpdateRevision string `json:"updateRevision,omitempty"`
	// ObservedGeneration indicates latest generation observed by controller.
	// +operator-sdk:csv:customresourcedefinitions:type=status
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// Version indicates the version reported by the Keeper server.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	Version string `json:"version,omitempty"`
	// VersionProbeRevision is the image hash of the last successful version probe.
	//
	// Deprecated: Keeper version probe Jobs are not used; this field is retained for backward compatibility.
	// +optional
	// +operator-sdk:csv:customresourcedefinitions:type=status
	VersionProbeRevision string `json:"versionProbeRevision,omitempty"`
}

// KeeperCluster is the Schema for the `keeperclusters` API.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=chk;keeper
// +kubebuilder:storageversion
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].status"
// +kubebuilder:printcolumn:name="Status",type="string",JSONPath=".status.conditions[?(@.type==\"Ready\")].message"
// +kubebuilder:printcolumn:name="ReadyReplicas",type="number",JSONPath=".status.readyReplicas"
// +kubebuilder:printcolumn:name="Replicas",type="number",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
// +operator-sdk:csv:customresourcedefinitions:resources={{Pod,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{PersistentVolumeClaim,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{StatefulSet,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{ConfigMap,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{Service,v1}}
// +operator-sdk:csv:customresourcedefinitions:resources={{PodDisruptionBudget,v1}}
type KeeperCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   KeeperClusterSpec   `json:"spec,omitempty"`
	Status KeeperClusterStatus `json:"status,omitempty"`
}

// KeeperReplicaID represents ClickHouse Keeper replica ID. Used for naming resources and RAFT configuration.
type KeeperReplicaID int32

// KeeperReplicaIDFromLabels extracts KeeperReplicaID from given labels map.
func KeeperReplicaIDFromLabels(labels map[string]string) (KeeperReplicaID, error) {
	idStr, ok := labels[controllerutil.LabelKeeperReplicaID]
	if !ok {
		return 0, fmt.Errorf("missing replica ID label: %w", ErrNotReplicaResource)
	}

	if idStr == controllerutil.LabelKeeperAllReplicas {
		return 0, fmt.Errorf("replica ID label %q: %w", idStr, ErrNotReplicaResource)
	}

	id, err := strconv.ParseInt(idStr, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("invalid replica ID %q: %w", idStr, err)
	}

	return KeeperReplicaID(id), nil
}

// Labels returns labels that should be set for every resource related to the specified replica.
func (id KeeperReplicaID) Labels() map[string]string {
	return map[string]string{
		controllerutil.LabelKeeperReplicaID: strconv.FormatInt(int64(id), 10),
	}
}

// NamespacedName returns NamespacedName for the KeeperCluster.
func (v *KeeperCluster) NamespacedName() types.NamespacedName {
	return types.NamespacedName{
		Namespace: v.Namespace,
		Name:      v.Name,
	}
}

// GetStatus returns pointer to the KeeperClusterStatus.
func (v *KeeperCluster) GetStatus() *KeeperClusterStatus {
	return &v.Status
}

// GetConditions returns pointer to the conditions slice.
func (v *KeeperClusterStatus) GetConditions() *[]metav1.Condition {
	if v.Conditions == nil {
		v.Conditions = []metav1.Condition{}
	}

	return &v.Conditions
}

// SpecificName returns cluster name with role suffix.
func (v *KeeperCluster) SpecificName() string {
	return v.Name + "-keeper"
}

// SpecificResourceName returns owned resource name with suffix.
// Base name is truncated to fit in length limits.
func (v *KeeperCluster) SpecificResourceName(suffix string) string {
	return resourceName(v.SpecificName(), suffix)
}

// Replicas returns requested number of replicas in the cluster.
func (v *KeeperCluster) Replicas() int32 {
	if v.Spec.Replicas == nil {
		return DefaultKeeperReplicaCount
	}

	return *v.Spec.Replicas
}

const (
	KeeperConfigMapNameSuffix          = "configmap"
	latestKeeperConfigMapVersion       = 1
	latestKeeperQuorumConfigMapVersion = 1
)

// HeadlessServiceName returns headless service name for the Keeper cluster.
func (v *KeeperCluster) HeadlessServiceName() string {
	return v.SpecificResourceName("headless")
}

// PodDisruptionBudgetName returns PodDisruptionBudget name for the Keeper cluster.
func (v *KeeperCluster) PodDisruptionBudgetName() string {
	return v.SpecificResourceName("")
}

// QuorumConfigMapName returns ConfigMap name mounted in every replica.
func (v *KeeperCluster) QuorumConfigMapName() string {
	return v.SpecificResourceName(fmt.Sprintf("quorum-%s-%d", KeeperConfigMapNameSuffix, latestKeeperQuorumConfigMapVersion))
}

// ConfigMapNameByReplicaID returns ConfigMap name for given replica ID.
func (v *KeeperCluster) ConfigMapNameByReplicaID(replicaID KeeperReplicaID) string {
	return v.SpecificResourceName(fmt.Sprintf("%d-%s-v%d", replicaID, KeeperConfigMapNameSuffix, latestKeeperConfigMapVersion))
}

// StatefulSetNameByReplicaID returns StatefulSet name for given replica ID.
func (v *KeeperCluster) StatefulSetNameByReplicaID(replicaID KeeperReplicaID) string {
	return v.SpecificResourceName(fmt.Sprintf("%d", replicaID))
}

// ReplicaIDs returns sequence of KeeperReplicaID for every locally managed replica in the KeeperCluster.
func (v *KeeperCluster) ReplicaIDs() iter.Seq[KeeperReplicaID] {
	return func(yield func(KeeperReplicaID) bool) {
		for i := range v.Replicas() {
			if !yield(KeeperReplicaID(v.Spec.ReplicaIDOffset + i)) {
				return
			}
		}
	}
}

// IsExternalPeer reports whether the given Raft server ID belongs to a configured external peer.
func (v *KeeperCluster) IsExternalPeer(id KeeperReplicaID) bool {
	for _, peer := range v.Spec.ExternalPeers {
		if KeeperReplicaID(peer.ID) == id {
			return true
		}
	}

	return false
}

// HostnameByID returns domain name for the specific replica to access within Kubernetes cluster.
func (v *KeeperCluster) HostnameByID(id KeeperReplicaID) string {
	return formatPodHostname(v.StatefulSetNameByReplicaID(id), v.HeadlessServiceName(), v.Namespace, v.Spec.ClusterDomain)
}

// Hostnames returns list of domain names for all locally managed replicas to access within Kubernetes cluster.
func (v *KeeperCluster) Hostnames() []string {
	hostnames := make([]string, 0, v.Replicas())
	for id := range v.ReplicaIDs() {
		hostnames = append(hostnames, v.HostnameByID(id))
	}

	return hostnames
}

// +kubebuilder:object:root=true

// KeeperClusterList contains a list of KeeperCluster.
type KeeperClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`

	Items []KeeperCluster `json:"items"`
}
