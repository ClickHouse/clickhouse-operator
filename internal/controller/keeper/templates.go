package keeper

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal"
	"github.com/ClickHouse/clickhouse-operator/internal/controller"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

func templateHeadlessService(cr *v1.KeeperCluster) *corev1.Service {
	ports := []corev1.ServicePort{
		{
			Protocol:    corev1.ProtocolTCP,
			Name:        PortNameInterserver,
			Port:        PortInterserver,
			TargetPort:  intstr.FromInt32(PortInterserver),
			AppProtocol: new(controller.AppProtocolTCP),
		},
		{
			Protocol:    corev1.ProtocolTCP,
			Name:        PortNamePrometheusScrape,
			Port:        PortPrometheusScrape,
			TargetPort:  intstr.FromInt32(PortPrometheusScrape),
			AppProtocol: new(controller.AppProtocolHTTP),
		},
	}

	if !cr.Spec.Settings.TLS.Enabled || !cr.Spec.Settings.TLS.Required {
		ports = append(ports, corev1.ServicePort{
			Protocol:    corev1.ProtocolTCP,
			Name:        PortNameNative,
			Port:        PortNative,
			TargetPort:  intstr.FromInt32(PortNative),
			AppProtocol: new(controller.AppProtocolTCP),
		})
	}

	if cr.Spec.Settings.TLS.Enabled {
		ports = append(ports, corev1.ServicePort{
			Protocol:    corev1.ProtocolTCP,
			Name:        PortNameNativeSecure,
			Port:        PortNativeSecure,
			TargetPort:  intstr.FromInt32(PortNativeSecure),
			AppProtocol: new(controller.AppProtocolTCP),
		})
	}

	return &corev1.Service{
		Kind:       "Service",
		APIVersion: "v1",
		Name:       cr.HeadlessServiceName(),
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:     cr.SpecificName(),
			controllerutil.LabelClusterKey: cr.Name,
		}),
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations),
		Spec: corev1.ServiceSpec{
			Ports:     ports,
			ClusterIP: "None",
			// This has to be true to acquire quorum
			PublishNotReadyAddresses: true,
			Selector: map[string]string{
				controllerutil.LabelAppKey: cr.SpecificName(),
			},
		},
	}
}

func templatePodDisruptionBudget(cr *v1.KeeperCluster) *policyv1.PodDisruptionBudget {
	// Smart default: single-replica clusters use maxUnavailable=1 to avoid
	// drain deadlocks; multi-replica clusters use maxUnavailable=replicas/2
	// to preserve Raft quorum.
	maxUnavailable := cr.Replicas() / 2
	if cr.Replicas() <= 1 {
		maxUnavailable = 1
	}

	pdb := &policyv1.PodDisruptionBudget{
		Kind:       "PodDisruptionBudget",
		APIVersion: "v1",
		Name:       cr.SpecificName(),
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:     cr.SpecificName(),
			controllerutil.LabelClusterKey: cr.Name,
		}),
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations),
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					controllerutil.LabelAppKey: cr.SpecificName(),
				},
			},
			MaxUnavailable: new(intstr.FromInt32(maxUnavailable)),
		},
	}

	cr.Spec.PodDisruptionBudget.ApplyOverrides(&pdb.Spec)

	return pdb
}

type quorumConfig []serverConfig

type serverConfig struct {
	ID       string `yaml:"id"`
	Hostname string `yaml:"hostname"`
	Port     uint16 `yaml:"port"`
}

func templateQuorumConfig(r *keeperReconciler) (*corev1.ConfigMap, error) {
	quorumConfig := generateQuorumConfig(r)
	cr := r.Cluster

	revision, err := controllerutil.DeepHashObject(quorumConfig)
	if err != nil {
		return nil, fmt.Errorf("hash quorum config: %w", err)
	}

	config := yaml.MapSlice{
		yaml.MapItem{Key: "keeper_server", Value: yaml.MapSlice{
			yaml.MapItem{Key: "raft_configuration", Value: yaml.MapSlice{
				yaml.MapItem{Key: "server", Value: quorumConfig},
			}},
		}},
	}

	rawConfig, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal quorum config: %w", err)
	}

	configmap := &corev1.ConfigMap{
		Kind:       "ConfigMap",
		APIVersion: "v1",
		Name:       cr.QuorumConfigMapName(),
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:          cr.SpecificName(),
			controllerutil.LabelClusterKey:      cr.Name,
			controllerutil.LabelKeeperReplicaID: controllerutil.LabelKeeperAllReplicas,
		}),
		Annotations: cr.Spec.Annotations,
		Data: map[string]string{
			QuorumConfigFileName: string(rawConfig),
		},
	}

	controllerutil.AddObjectConfigHash(configmap, revision)

	return configmap, nil
}

func generateQuorumConfig(r *keeperReconciler) quorumConfig {
	quorumConfig := make(quorumConfig, 0, len(r.ReplicaState)+len(r.Cluster.Spec.ExternalPeers))
	for id := range r.ReplicaState {
		quorumConfig = append(quorumConfig, serverConfig{
			ID:       strconv.FormatInt(int64(id), 10),
			Hostname: r.Cluster.HostnameByID(id),
			Port:     PortInterserver,
		})
	}

	for _, peer := range r.Cluster.Spec.ExternalPeers {
		port := uint16(PortInterserver)
		if peer.Port > 0 {
			port = uint16(peer.Port) //nolint:gosec // Port is validated to [1, 65535].
		}

		quorumConfig = append(quorumConfig, serverConfig{
			ID:       strconv.FormatInt(int64(peer.ID), 10),
			Hostname: peer.Host,
			Port:     port,
		})
	}

	slices.SortFunc(quorumConfig, func(a, b serverConfig) int {
		return strings.Compare(a.ID, b.ID)
	})

	return quorumConfig
}

type config struct {
	ListenHost   []string                    `yaml:"listen_host"`
	ListenTry    bool                        `yaml:"listen_try"`
	Path         string                      `yaml:"path"`
	Logger       controller.LoggerConfig     `yaml:"logger"`
	Prometheus   controller.PrometheusConfig `yaml:"prometheus"`
	KeeperServer keeperServer                `yaml:"keeper_server"`
	OpenSSL      controller.OpenSSLConfig    `yaml:"openSSL"`
}

type httpControl struct {
	Port uint16 `yaml:"port"`
}

type keeperServer struct {
	TCPPort              uint16         `yaml:"tcp_port,omitempty"`
	TCPPortSecure        uint16         `yaml:"tcp_port_secure,omitempty"`
	ServerID             string         `yaml:"server_id"`
	StoragePath          string         `yaml:"storage_path"`
	DigestEnabled        bool           `yaml:"digest_enabled"`
	LogStoragePath       string         `yaml:"log_storage_path"`
	SnapshotStoragePath  string         `yaml:"snapshot_storage_path"`
	CoordinationSettings map[string]any `yaml:"coordination_settings"`
	HTTPControl          httpControl    `yaml:"http_control"`
}

func getConfigurationRevision(cr *v1.KeeperCluster) (string, error) {
	cfg, err := generateConfigForSingleReplica(cr, v1.KeeperReplicaID(cr.Spec.ReplicaIDOffset))
	if err != nil {
		return "", fmt.Errorf("generate template configuration: %w", err)
	}

	hash, err := controllerutil.DeepHashObject(cfg)
	if err != nil {
		return "", fmt.Errorf("hash template configuration: %w", err)
	}

	return hash, nil
}

func getStatefulSetRevision(cr *v1.KeeperCluster, cfgRestartRevision string) (string, error) {
	sts, err := templateStatefulSet(cr, v1.KeeperReplicaID(cr.Spec.ReplicaIDOffset), cfgRestartRevision)
	if err != nil {
		return "", fmt.Errorf("generate template StatefulSet: %w", err)
	}

	sts.Spec.VolumeClaimTemplates = nil

	hash, err := controllerutil.DeepHashObject(sts)
	if err != nil {
		return "", fmt.Errorf("hash template StatefulSet: %w", err)
	}

	return hash, nil
}

func templateConfigMap(cr *v1.KeeperCluster, id v1.KeeperReplicaID) (*corev1.ConfigMap, error) {
	cfg, err := generateConfigForSingleReplica(cr, id)
	if err != nil {
		return nil, fmt.Errorf("generate configmap for replica %q: %w", id, err)
	}

	return &corev1.ConfigMap{
		Kind:        "ConfigMap",
		APIVersion:  "v1",
		Name:        cr.ConfigMapNameByReplicaID(id),
		Namespace:   cr.Namespace,
		Labels:      controllerutil.MergeMaps(cr.Spec.Labels, replicaLabels(cr, id)),
		Annotations: cr.Spec.Annotations,
		Data:        cfg,
	}, nil
}

func templateStatefulSet(cr *v1.KeeperCluster, id v1.KeeperReplicaID, cfgRestartRevision string) (*appsv1.StatefulSet, error) {
	podSpec, err := templatePodSpec(cr, id)
	if err != nil {
		return nil, fmt.Errorf("template pod spec: %w", err)
	}

	resourceLabels := controllerutil.MergeMaps(cr.Spec.Labels, replicaLabels(cr, id), map[string]string{
		controllerutil.LabelRoleKey:        controllerutil.LabelKeeperValue,
		controllerutil.LabelAppK8sKey:      controllerutil.LabelKeeperValue,
		controllerutil.LabelInstanceK8sKey: cr.SpecificName(),
	})

	spec := appsv1.StatefulSetSpec{
		Selector: &metav1.LabelSelector{
			MatchLabels: controllerutil.MergeMaps(id.Labels(), map[string]string{
				controllerutil.LabelAppKey: cr.SpecificName(),
			}),
		},
		ServiceName:         cr.HeadlessServiceName(),
		PodManagementPolicy: appsv1.ParallelPodManagement,
		Replicas:            new(int32(1)),
		UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{},
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: cr.SpecificName(),
				Labels:       resourceLabels,
				Annotations: controllerutil.MergeMaps(cr.Spec.Annotations, map[string]string{
					controllerutil.AnnotationConfigHash:       cfgRestartRevision,
					controllerutil.AnnotationDefaultContainer: ContainerName,
				}),
			},
			Spec: podSpec,
		},
		RevisionHistoryLimit: new(int32(controller.DefaultRevisionHistory)),
	}

	if cr.Spec.DataVolumeClaimSpec != nil {
		spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{
			Name:        internal.PersistentVolumeName,
			Labels:      resourceLabels,
			Annotations: cr.Spec.Annotations,
			Spec:        *cr.Spec.DataVolumeClaimSpec.DeepCopy(),
		}}
	}

	return &appsv1.StatefulSet{
		Kind:       "StatefulSet",
		APIVersion: "apps/v1",
		Name:       cr.StatefulSetNameByReplicaID(id),
		Namespace:  cr.Namespace,
		Labels:     resourceLabels,
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations, map[string]string{
			controllerutil.AnnotationStatefulSetVersion: breakingStatefulSetVersion.String(),
		}),
		Spec: spec,
	}, nil
}

func replicaLabels(cr *v1.KeeperCluster, id v1.KeeperReplicaID) map[string]string {
	labels := id.Labels()
	labels[controllerutil.LabelAppKey] = cr.SpecificName()
	labels[controllerutil.LabelClusterKey] = cr.Name

	return labels
}

func generateConfigForSingleReplica(cr *v1.KeeperCluster, id v1.KeeperReplicaID) (map[string]string, error) {
	config := config{
		ListenHost: []string{"::", "0.0.0.0"},
		ListenTry:  true,
		Path:       internal.KeeperDataPath,
		Prometheus: controller.DefaultPrometheusConfig(PortPrometheusScrape),
		Logger:     controller.GenerateLoggerConfig(cr.Spec.Settings.Logger, LogPath, "clickhouse-keeper"),
		KeeperServer: keeperServer{
			TCPPort:             PortNative,
			ServerID:            strconv.FormatInt(int64(id), 10),
			StoragePath:         internal.KeeperDataPath,
			DigestEnabled:       true,
			LogStoragePath:      StorageLogPath,
			SnapshotStoragePath: StorageSnapshotPath,
			CoordinationSettings: map[string]any{
				// The Raft logger is pinned by raft_logs_level independently of logger.level; keep them in sync.
				"raft_logs_level": cmp.Or(cr.Spec.Settings.Logger.Level, v1.DefaultLogLevel),
				"compress_logs":   false,
			},
			HTTPControl: httpControl{
				Port: PortHTTPControl,
			},
		},
	}

	if cr.Spec.Settings.TLS.Enabled {
		if cr.Spec.Settings.TLS.Required {
			config.KeeperServer.TCPPort = 0
		}

		config.KeeperServer.TCPPortSecure = PortNativeSecure
		config.OpenSSL = controller.OpenSSLConfig{
			Server: controller.OpenSSLParams{
				CertificateFile:     path.Join(TLSConfigPath, CertificateFilename),
				PrivateKeyFile:      path.Join(TLSConfigPath, KeyFilename),
				VerificationMode:    controller.OpenSSLVerificationModeRelaxed,
				DisableProtocols:    controller.OpenSSLDisabledProtocols,
				PreferServerCiphers: true,
			},
		}
	}

	yamlConfig, err := yaml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("error marshalling config to yaml: %w", err)
	}

	data := map[string]string{
		ConfigFileName: string(yamlConfig),
	}

	if len(cr.Spec.Settings.ExtraConfig.Raw) > 0 {
		data[ExtraConfigFileName] = string(cr.Spec.Settings.ExtraConfig.Raw)
	}

	return data, nil
}

func templatePodSpec(cr *v1.KeeperCluster, id v1.KeeperReplicaID) (corev1.PodSpec, error) {
	container, err := templateContainer(cr)
	if err != nil {
		return corev1.PodSpec{}, fmt.Errorf("template container: %w", err)
	}

	volumes := buildVolumes(cr, id)
	controllerutil.SortKey(volumes, func(v corev1.Volume) string { return v.Name })

	podSpec := corev1.PodSpec{
		RestartPolicy:   corev1.RestartPolicyAlways,
		DNSPolicy:       corev1.DNSClusterFirst,
		Volumes:         volumes,
		Containers:      []corev1.Container{container},
		SecurityContext: controller.DefaultPodSecurityContext(),
	}

	podTemplate := cr.Spec.PodTemplate

	if podTemplate.TopologyZoneKey != nil && *podTemplate.TopologyZoneKey != "" {
		if podSpec.Affinity == nil {
			podSpec.Affinity = &corev1.Affinity{}
		}

		if podSpec.Affinity.PodAntiAffinity == nil {
			podSpec.Affinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
		}

		podSpec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution = append(
			podSpec.Affinity.PodAntiAffinity.PreferredDuringSchedulingIgnoredDuringExecution,
			corev1.WeightedPodAffinityTerm{
				Weight: controller.MaximalAffinityWeight,
				PodAffinityTerm: corev1.PodAffinityTerm{
					TopologyKey: *podTemplate.TopologyZoneKey,
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{
							controllerutil.LabelAppKey:  cr.SpecificName(),
							controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
						},
					},
				},
			})

		podSpec.TopologySpreadConstraints = append(
			podSpec.TopologySpreadConstraints,
			corev1.TopologySpreadConstraint{
				MaxSkew:           1,
				TopologyKey:       *podTemplate.TopologyZoneKey,
				WhenUnsatisfiable: corev1.DoNotSchedule,
				MinDomains:        podTemplate.TopologyMinDomains,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						controllerutil.LabelAppKey:  cr.SpecificName(),
						controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
					},
				},
			})
	}

	if podTemplate.NodeHostnameKey != nil && *podTemplate.NodeHostnameKey != "" {
		if podSpec.Affinity == nil {
			podSpec.Affinity = &corev1.Affinity{}
		}

		if podSpec.Affinity.PodAntiAffinity == nil {
			podSpec.Affinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
		}

		podSpec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
			podSpec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			corev1.PodAffinityTerm{
				TopologyKey: *podTemplate.NodeHostnameKey,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						controllerutil.LabelAppKey:  cr.SpecificName(),
						controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
					},
				},
			})
	}

	podSpec, err = controller.ApplyPodTemplateOverrides(&podSpec, &cr.Spec.PodTemplate)
	if err != nil {
		return corev1.PodSpec{}, fmt.Errorf("apply pod template overrides: %w", err)
	}

	podSpec.Volumes, podSpec.Containers[0].VolumeMounts, err = controller.ProjectVolumes(
		podSpec.Volumes, podSpec.Containers[0].VolumeMounts)
	if err != nil {
		return corev1.PodSpec{}, fmt.Errorf("project volumes: %w", err)
	}

	return podSpec, nil
}

func templateContainer(cr *v1.KeeperCluster) (corev1.Container, error) {
	livenessProbe := controller.DefaultLivenessProbeSettings
	livenessProbe.ProbeHandler = corev1.ProbeHandler{
		TCPSocket: &corev1.TCPSocketAction{
			Port: intstr.FromInt32(PortNative),
		},
	}

	if cr.Spec.Settings.TLS.Enabled && cr.Spec.Settings.TLS.Required {
		livenessProbe.TCPSocket.Port.IntVal = PortNativeSecure
	}

	readinessProbe := controller.DefaultReadinessProbeSettings
	readinessProbe.ProbeHandler = corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path:   "/ready",
			Port:   intstr.FromInt32(PortHTTPControl),
			Scheme: corev1.URISchemeHTTP,
		},
	}

	container := corev1.Container{
		Name: ContainerName,
		Env: []corev1.EnvVar{
			{
				Name:  EnvConfig,
				Value: QuorumConfigPath + QuorumConfigFileName,
			},
		},
		Ports: []corev1.ContainerPort{
			{
				Protocol:      corev1.ProtocolTCP,
				Name:          PortNameInterserver,
				ContainerPort: PortInterserver,
			},
			{
				Protocol:      corev1.ProtocolTCP,
				Name:          PortNamePrometheusScrape,
				ContainerPort: PortPrometheusScrape,
			},
			{
				Protocol:      corev1.ProtocolTCP,
				Name:          PortNameHTTPControl,
				ContainerPort: PortHTTPControl,
			},
		},
		VolumeMounts:             buildMounts(cr),
		LivenessProbe:            &livenessProbe,
		ReadinessProbe:           &readinessProbe,
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          controller.DefaultContainerSecurityContext(),
		Lifecycle: &corev1.Lifecycle{
			PreStop: &corev1.LifecycleHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/bash", "-c", buildPreStopScript()},
				},
			},
		},
	}

	if !cr.Spec.Settings.TLS.Enabled || !cr.Spec.Settings.TLS.Required {
		container.Ports = append(container.Ports, corev1.ContainerPort{
			Protocol:      corev1.ProtocolTCP,
			Name:          PortNameNative,
			ContainerPort: PortNative,
		})
	}

	if cr.Spec.Settings.TLS.Enabled {
		container.Ports = append(container.Ports, corev1.ContainerPort{
			Protocol:      corev1.ProtocolTCP,
			Name:          PortNameNativeSecure,
			ContainerPort: PortNativeSecure,
		})
	}

	container, err := controller.ApplyContainerTemplateOverrides(&container, &cr.Spec.ContainerTemplate)
	if err != nil {
		return corev1.Container{}, fmt.Errorf("apply container template overrides: %w", err)
	}

	return container, nil
}

// buildVolumes returns the operator-generated volumes for the pod.
// User volumes from PodTemplate are NOT included here; they are merged
// by ApplyPodTemplateOverrides in templatePodSpec.
func buildVolumes(cr *v1.KeeperCluster, id v1.KeeperReplicaID) []corev1.Volume {
	defaultConfigMapMode := corev1.ConfigMapVolumeSourceDefaultMode
	volumes := []corev1.Volume{
		{
			Name: internal.QuorumConfigVolumeName,
			ConfigMap: &corev1.ConfigMapVolumeSource{
				DefaultMode: &defaultConfigMapMode,
				Name:        cr.QuorumConfigMapName(),
				Items: []corev1.KeyToPath{
					{
						Key:  QuorumConfigFileName,
						Path: QuorumConfigFileName,
					},
				},
			},
		},
		{
			Name: internal.ConfigVolumeName,
			ConfigMap: &corev1.ConfigMapVolumeSource{
				DefaultMode: &defaultConfigMapMode,
				Name:        cr.ConfigMapNameByReplicaID(id),
			},
		},
	}

	if cr.Spec.Settings.TLS.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: internal.TLSVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName:  cr.Spec.Settings.TLS.ServerCertSecret.Name,
				DefaultMode: new(controller.TLSFileMode),
				Items: []corev1.KeyToPath{
					{Key: "tls.crt", Path: CertificateFilename},
					{Key: "tls.key", Path: KeyFilename},
				},
			},
		})
	}

	if cr.Spec.DataVolumeClaimSpec == nil && !controller.UserMountsAt(cr.Spec.ContainerTemplate.VolumeMounts, internal.KeeperDataPath) {
		volumes = append(volumes, corev1.Volume{
			Name:     internal.PersistentVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})
	}

	return volumes
}

// buildMounts returns the operator-generated volume mounts for the main container.
// User mounts from ContainerTemplate are NOT included here; they are merged
// by ApplyContainerTemplateOverrides in templatePodSpec.
func buildMounts(cr *v1.KeeperCluster) []corev1.VolumeMount {
	volumeMounts := []corev1.VolumeMount{
		{
			Name:      internal.QuorumConfigVolumeName,
			MountPath: QuorumConfigPath,
			ReadOnly:  true,
		},
		{
			Name:      internal.ConfigVolumeName,
			MountPath: ConfigPath,
			ReadOnly:  true,
		},
	}

	if cr.Spec.DataVolumeClaimSpec != nil {
		volumeMounts = append(volumeMounts,
			corev1.VolumeMount{
				Name:      internal.PersistentVolumeName,
				MountPath: internal.KeeperDataPath,
				SubPath:   controller.PersistentVolumeDataSubPath,
			},
			corev1.VolumeMount{
				Name:      internal.PersistentVolumeName,
				MountPath: "/var/log/clickhouse-keeper",
				SubPath:   controller.PersistentVolumeLogSubPath,
			})
	} else if !controller.UserMountsAt(cr.Spec.ContainerTemplate.VolumeMounts, internal.KeeperDataPath) {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      internal.PersistentVolumeName,
			MountPath: internal.KeeperDataPath,
		})
	}

	if cr.Spec.Settings.TLS.Enabled {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      internal.TLSVolumeName,
			MountPath: TLSConfigPath,
			ReadOnly:  true,
		})
	}

	return volumeMounts
}

func templateNetworkPolicy(cr *v1.KeeperCluster, clickhouseClusters []v1.ClickHouseCluster) *networkingv1.NetworkPolicy {
	app := cr.SpecificName()

	podLabels := map[string]string{
		controllerutil.LabelAppKey:  app,
		controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
	}

	self := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: podLabels},
	}

	clients := make([]networkingv1.NetworkPolicyPeer, 0, 1+len(clickhouseClusters))
	clients = append(clients, controller.RolePeer(controllerutil.LabelOperatorValue))

	for _, clickhouse := range clickhouseClusters {
		clients = append(clients, networkingv1.NetworkPolicyPeer{
			NamespaceSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{corev1.LabelMetadataName: clickhouse.Namespace},
			},
			PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{
				controllerutil.LabelAppKey:  clickhouse.SpecificName(),
				controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue,
			}},
		})
	}

	ingress := []networkingv1.NetworkPolicyIngressRule{
		{
			From:  []networkingv1.NetworkPolicyPeer{self},
			Ports: controller.TCPPorts(PortInterserver),
		},
		{
			From:  clients,
			Ports: controller.TCPPorts(PortNative, PortNativeSecure, PortHTTPControl),
		},
	}

	return &networkingv1.NetworkPolicy{
		Kind:       "NetworkPolicy",
		APIVersion: "networking.k8s.io/v1",
		Name:       app,
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:     app,
			controllerutil.LabelClusterKey: cr.Name,
		}),
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations),
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: podLabels},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress:     ingress,
		},
	}
}
