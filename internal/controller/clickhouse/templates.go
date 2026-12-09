package clickhouse

import (
	"fmt"
	"maps"
	"path"
	"strconv"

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

func templateHeadlessService(cr *v1.ClickHouseCluster) *corev1.Service {
	return templateService(cr, cr.HeadlessServiceName(), false)
}

func templateInternalService(cr *v1.ClickHouseCluster, id v1.ClickHouseReplicaID) *corev1.Service {
	service := templateService(cr, cr.InternalServiceNameByReplicaID(id), true)
	maps.Copy(service.Labels, id.Labels())
	maps.Copy(service.Spec.Selector, id.Labels())

	return service
}

func templateService(cr *v1.ClickHouseCluster, name string, isInternal bool) *corev1.Service {
	protocols := buildProtocols(cr)

	ports := make([]corev1.ServicePort, 0, len(protocols))
	for name, proto := range protocols {
		if proto.Port == 0 || proto.Internal != isInternal {
			continue
		}

		ports = append(ports, corev1.ServicePort{
			Protocol:    corev1.ProtocolTCP,
			Name:        name,
			Port:        proto.Port,
			TargetPort:  intstr.FromInt32(proto.Port),
			AppProtocol: proto.AppProtocol,
		})
	}

	if !isInternal {
		for _, p := range cr.Spec.AdditionalPorts {
			ports = append(ports, corev1.ServicePort{
				Protocol:   corev1.ProtocolTCP,
				Name:       p.Name,
				Port:       p.Port,
				TargetPort: intstr.FromInt32(p.Port),
			})
		}
	}

	controllerutil.SortKey(ports, func(port corev1.ServicePort) string {
		return port.Name
	})

	return &corev1.Service{
		Kind:       "Service",
		APIVersion: "v1",
		Name:       name,
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:     cr.SpecificName(),
			controllerutil.LabelClusterKey: cr.Name,
		}),
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations),
		Spec: corev1.ServiceSpec{
			Ports:     ports,
			ClusterIP: corev1.ClusterIPNone,
			// Internal Services publish not-yet-ready addresses so replicas and the operator can
			// reach peers before they report Ready; the public Service gates client traffic on readiness.
			PublishNotReadyAddresses: isInternal,
			Selector: map[string]string{
				controllerutil.LabelAppKey:  cr.SpecificName(),
				controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue,
			},
		},
	}
}

func templatePodDisruptionBudget(cr *v1.ClickHouseCluster, shardID int32) *policyv1.PodDisruptionBudget {
	pdb := &policyv1.PodDisruptionBudget{
		Kind:       "PodDisruptionBudget",
		APIVersion: "v1",
		Name:       cr.PodDisruptionBudgetNameByShard(shardID),
		Namespace:  cr.Namespace,
		Labels: controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
			controllerutil.LabelAppKey:            cr.SpecificName(),
			controllerutil.LabelClusterKey:        cr.Name,
			controllerutil.LabelClickHouseShardID: strconv.Itoa(int(shardID)),
		}),
		Annotations: controllerutil.MergeMaps(cr.Spec.Annotations),
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					controllerutil.LabelAppKey:            cr.SpecificName(),
					controllerutil.LabelClickHouseShardID: strconv.Itoa(int(shardID)),
				},
			},
		},
	}

	// Smart default: single-replica shards use maxUnavailable=1 to avoid
	// drain deadlocks; multi-replica shards use minAvailable=1 for HA.
	if cr.Replicas() <= 1 {
		pdb.Spec.MaxUnavailable = new(intstr.FromInt32(1))
	} else {
		pdb.Spec.MinAvailable = new(intstr.FromInt32(1))
	}

	cr.Spec.PodDisruptionBudget.ApplyOverrides(&pdb.Spec)

	return pdb
}

func templateClusterSecrets(cr *v1.ClickHouseCluster, existing corev1.Secret) (corev1.Secret, bool) {
	secret := corev1.Secret{
		ObjectMeta: *existing.ObjectMeta.DeepCopy(),
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{},
	}

	secret.Name = cr.SecretName()
	secret.Namespace = cr.Namespace
	secret.Labels = controllerutil.MergeMaps(cr.Spec.Labels, map[string]string{
		controllerutil.LabelAppKey:     cr.SpecificName(),
		controllerutil.LabelClusterKey: cr.Name,
	})
	secret.Annotations = controllerutil.MergeMaps(cr.Spec.Annotations)
	changed := !maps.Equal(secret.Labels, existing.Labels) || !maps.Equal(secret.Annotations, existing.Annotations)

	existingData := map[string][]byte{}
	if existing.Data != nil {
		existingData = existing.Data
	}

	for _, spec := range clusterSecrets {
		if !spec.enabled(cr) {
			continue
		}

		if data, ok := existingData[spec.Key]; ok {
			secret.Data[spec.Key] = data
		} else {
			changed = true
			secret.Data[spec.Key] = spec.generate()
		}
	}

	// Preserve unknown keys from the existing secret
	for key, value := range existingData {
		if _, ok := secret.Data[key]; !ok {
			secret.Data[key] = value
		}
	}

	return secret, changed
}

type configRevisions struct {
	Restart string
	Reload  string
	Config  string
}

func getConfigurationRevisions(r *clickhouseReconciler) (configRevisions, error) {
	reloadable := map[string]string{}
	restartable := map[string]string{}
	templateID := v1.ClickHouseReplicaID{ShardID: r.Cluster.Spec.ShardIDOffset, Index: r.Cluster.Spec.ReplicaIDOffset}

	for _, generator := range generators {
		if !generator.Enabled(r) {
			continue
		}

		data, err := generator.Generate(r, templateID)
		if err != nil {
			return configRevisions{}, fmt.Errorf("generate config file %s: %w", generator.Path(), err)
		}

		if generator.RequiresRestart() {
			restartable[generator.ConfigKey()] = data
		} else {
			reloadable[generator.ConfigKey()] = data
		}
	}

	reloadableRev, err := controllerutil.DeepHashObject(reloadable)
	if err != nil {
		return configRevisions{}, fmt.Errorf("hash reloadable configuration: %w", err)
	}

	restartableRev, err := controllerutil.DeepHashObject(restartable)
	if err != nil {
		return configRevisions{}, fmt.Errorf("hash restartable configuration: %w", err)
	}

	return configRevisions{
		Restart: restartableRev,
		Reload:  reloadableRev,
		Config:  fmt.Sprintf("%s:%s", reloadableRev, restartableRev),
	}, nil
}

func getStatefulSetRevision(r *clickhouseReconciler, cfgRestartRevision string) (string, error) {
	templateID := v1.ClickHouseReplicaID{ShardID: r.Cluster.Spec.ShardIDOffset, Index: r.Cluster.Spec.ReplicaIDOffset}

	sts, err := templateStatefulSet(r, templateID, cfgRestartRevision)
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

func templateConfigMap(r *clickhouseReconciler, id v1.ClickHouseReplicaID) (*corev1.ConfigMap, error) {
	configData, err := generateConfigForSingleReplica(r, id)
	if err != nil {
		return nil, fmt.Errorf("generate config for replica %v: %w", id, err)
	}

	return &corev1.ConfigMap{
		Kind:       "ConfigMap",
		APIVersion: "v1",
		Name:       r.Cluster.ConfigMapNameByReplicaID(id),
		Namespace:  r.Cluster.Namespace,
		Labels: controllerutil.MergeMaps(r.Cluster.Spec.Labels, id.Labels(), map[string]string{
			controllerutil.LabelAppKey:     r.Cluster.SpecificName(),
			controllerutil.LabelClusterKey: r.Cluster.Name,
		}),
		Annotations: r.Cluster.Spec.Annotations,
		Data:        configData,
	}, nil
}

func templateStatefulSet(r *clickhouseReconciler, id v1.ClickHouseReplicaID, cfgRestartRevision string) (*appsv1.StatefulSet, error) {
	podSpec, err := templatePodSpec(r, id)
	if err != nil {
		return nil, fmt.Errorf("template pod spec: %w", err)
	}

	resourceLabels := controllerutil.MergeMaps(r.Cluster.Spec.Labels, id.Labels(), map[string]string{
		controllerutil.LabelAppKey:         r.Cluster.SpecificName(),
		controllerutil.LabelClusterKey:     r.Cluster.Name,
		controllerutil.LabelInstanceK8sKey: r.Cluster.SpecificName(),
		controllerutil.LabelRoleKey:        controllerutil.LabelClickHouseValue,
		controllerutil.LabelAppK8sKey:      controllerutil.LabelClickHouseValue,
	})

	spec := appsv1.StatefulSetSpec{
		Selector: &metav1.LabelSelector{
			MatchLabels: controllerutil.MergeMaps(id.Labels(), map[string]string{
				controllerutil.LabelAppKey: r.Cluster.SpecificName(),
			}),
		},
		ServiceName:         r.Cluster.HeadlessServiceName(),
		PodManagementPolicy: appsv1.ParallelPodManagement,
		Replicas:            new(int32(1)),
		UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
			Type:          appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{},
		},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: r.Cluster.SpecificName(),
				Labels:       resourceLabels,
				Annotations: controllerutil.MergeMaps(r.Cluster.Spec.Annotations, map[string]string{
					controllerutil.AnnotationConfigHash:       cfgRestartRevision,
					controllerutil.AnnotationDefaultContainer: ContainerName,
				}),
			},
			Spec: podSpec,
		},
		RevisionHistoryLimit: new(int32(controller.DefaultRevisionHistory)),
	}

	if r.Cluster.Spec.DataVolumeClaimSpec != nil {
		spec.VolumeClaimTemplates = []corev1.PersistentVolumeClaim{{
			Name:        internal.PersistentVolumeName,
			Labels:      resourceLabels,
			Annotations: r.Cluster.Spec.Annotations,
			Spec:        *r.Cluster.Spec.DataVolumeClaimSpec.DeepCopy(),
		}}
	}

	for _, addl := range r.Cluster.Spec.AdditionalVolumeClaimTemplates {
		spec.VolumeClaimTemplates = append(spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{
			Name:        addl.Name,
			Labels:      controllerutil.MergeMaps(addl.Labels, resourceLabels),
			Annotations: controllerutil.MergeMaps(addl.Annotations, r.Cluster.Spec.Annotations),
			Spec:        *addl.Spec.DeepCopy(),
		})
	}

	return &appsv1.StatefulSet{
		Kind:       "StatefulSet",
		APIVersion: "apps/v1",
		Name:       r.Cluster.StatefulSetNameByReplicaID(id),
		Namespace:  r.Cluster.Namespace,
		Labels:     resourceLabels,
		Annotations: controllerutil.MergeMaps(r.Cluster.Spec.Annotations, map[string]string{
			controllerutil.AnnotationStatefulSetVersion: breakingStatefulSetVersion.String(),
		}),
		Spec: spec,
	}, nil
}

func generateConfigForSingleReplica(r *clickhouseReconciler, id v1.ClickHouseReplicaID) (map[string]string, error) {
	configFiles := map[string]string{}
	for _, generator := range generators {
		if !generator.Enabled(r) {
			continue
		}

		data, err := generator.Generate(r, id)
		if err != nil {
			return nil, fmt.Errorf("generate config file %s: %w", generator.Path(), err)
		}

		configFiles[generator.ConfigKey()] = data
	}

	return configFiles, nil
}

func templatePodSpec(r *clickhouseReconciler, id v1.ClickHouseReplicaID) (corev1.PodSpec, error) {
	cr := r.Cluster

	container, err := templateContainer(r)
	if err != nil {
		return corev1.PodSpec{}, fmt.Errorf("template container: %w", err)
	}

	volumes := buildVolumes(r, id)
	controllerutil.SortKey(volumes, func(v corev1.Volume) string { return v.Name })

	podSpec := corev1.PodSpec{
		RestartPolicy:   corev1.RestartPolicyAlways,
		DNSPolicy:       corev1.DNSClusterFirst,
		Volumes:         volumes,
		Containers:      []corev1.Container{container},
		SecurityContext: controller.DefaultPodSecurityContext(),
		ReadinessGates: []corev1.PodReadinessGate{{
			ConditionType: v1.ReplicaInitializedCondition,
		}},
		TerminationGracePeriodSeconds: new(int64(terminationGracePeriod.Seconds())),
	}

	if cr.Spec.PodTemplate.TopologyZoneKey != nil && *cr.Spec.PodTemplate.TopologyZoneKey != "" {
		zoneKey := *cr.Spec.PodTemplate.TopologyZoneKey

		shardID := strconv.Itoa(int(id.ShardID))
		podSpec.Affinity = &corev1.Affinity{
			PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: controller.MaximalAffinityWeight,
					PodAffinityTerm: corev1.PodAffinityTerm{
						TopologyKey: zoneKey,
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								controllerutil.LabelAppKey:            cr.SpecificName(),
								controllerutil.LabelRoleKey:           controllerutil.LabelClickHouseValue,
								controllerutil.LabelClickHouseShardID: shardID,
							},
						},
					},
				}},
			},
		}

		if cr.Spec.ExternalKeeper == nil {
			podSpec.Affinity.PodAffinity = &corev1.PodAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					PodAffinityTerm: corev1.PodAffinityTerm{
						TopologyKey: zoneKey,
						LabelSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{
								controllerutil.LabelAppKey:  r.keeper.SpecificName(),
								controllerutil.LabelRoleKey: controllerutil.LabelKeeperValue,
							},
						},
					},
					Weight: 1,
				}},
			}
		}

		podSpec.TopologySpreadConstraints = []corev1.TopologySpreadConstraint{{
			MaxSkew:           1,
			TopologyKey:       zoneKey,
			WhenUnsatisfiable: corev1.DoNotSchedule,
			MinDomains:        cr.Spec.PodTemplate.TopologyMinDomains,
			LabelSelector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					controllerutil.LabelAppKey:            cr.SpecificName(),
					controllerutil.LabelRoleKey:           controllerutil.LabelClickHouseValue,
					controllerutil.LabelClickHouseShardID: shardID,
				},
			},
		}}
	}

	if cr.Spec.PodTemplate.NodeHostnameKey != nil && *cr.Spec.PodTemplate.NodeHostnameKey != "" {
		if podSpec.Affinity == nil {
			podSpec.Affinity = &corev1.Affinity{}
		}

		if podSpec.Affinity.PodAntiAffinity == nil {
			podSpec.Affinity.PodAntiAffinity = &corev1.PodAntiAffinity{}
		}

		podSpec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution = append(
			podSpec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution,
			corev1.PodAffinityTerm{
				TopologyKey: *cr.Spec.PodTemplate.NodeHostnameKey,
				LabelSelector: &metav1.LabelSelector{
					MatchLabels: map[string]string{
						controllerutil.LabelAppKey:  cr.SpecificName(),
						controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue,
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

func templateContainer(r *clickhouseReconciler) (corev1.Container, error) {
	cr := r.Cluster
	protocols := buildProtocols(cr)

	// Interserver listener opens before table loading, client listeners after:
	// liveness survives slow synchronous loads, readiness implies serving queries.
	livenessProbe := controller.DefaultLivenessProbeSettings
	livenessProbe.ProbeHandler = corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path:   "/ping",
			Port:   intstr.FromInt32(PortInterserver),
			Scheme: corev1.URISchemeHTTP,
		},
	}

	readinessProbe := controller.DefaultReadinessProbeSettings
	readinessProbe.ProbeHandler = corev1.ProbeHandler{
		HTTPGet: &corev1.HTTPGetAction{
			Path:   "/ping",
			Port:   intstr.FromInt32(PortManagementHTTP),
			Scheme: corev1.URISchemeHTTP,
		},
	}

	container := corev1.Container{
		Name: ContainerName,
		Env: []corev1.EnvVar{
			{
				Name:  EnvConfig,
				Value: path.Join(ConfigPath, ConfigFileName),
			},
			{
				Name:  EnvSkipUserSetup,
				Value: "1",
			},
		},
		VolumeMounts:             buildMounts(r),
		LivenessProbe:            &livenessProbe,
		ReadinessProbe:           &readinessProbe,
		TerminationMessagePath:   corev1.TerminationMessagePathDefault,
		TerminationMessagePolicy: corev1.TerminationMessageReadFile,
		SecurityContext:          controller.DefaultContainerSecurityContext(),
	}

	for i := range clusterSecrets {
		spec := &clusterSecrets[i]
		if spec.Env == "" || !spec.enabled(cr) {
			continue
		}

		container.Env = append(container.Env, corev1.EnvVar{
			Name: spec.Env,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					Name: cr.SecretName(),
					Key:  spec.Key,
				},
			},
		})
	}

	container.Ports = make([]corev1.ContainerPort, 0, len(protocols))
	for name, proto := range protocols {
		if proto.Port == 0 {
			continue
		}

		container.Ports = append(container.Ports, corev1.ContainerPort{
			Protocol:      corev1.ProtocolTCP,
			Name:          name,
			ContainerPort: proto.Port,
		})
	}

	for _, p := range cr.Spec.AdditionalPorts {
		container.Ports = append(container.Ports, corev1.ContainerPort{
			Protocol:      corev1.ProtocolTCP,
			Name:          p.Name,
			ContainerPort: p.Port,
		})
	}

	controllerutil.SortKey(container.Ports, func(port corev1.ContainerPort) string {
		return port.Name
	})

	if cr.Spec.Settings.DefaultUserPassword != nil {
		var (
			secretRef    *corev1.SecretKeySelector
			configMapRef *corev1.ConfigMapKeySelector
		)

		if cr.Spec.Settings.DefaultUserPassword.Secret != nil {
			secretRef = &corev1.SecretKeySelector{
				Name: cr.Spec.Settings.DefaultUserPassword.Secret.Name,
				Key:  cr.Spec.Settings.DefaultUserPassword.Secret.Key,
			}
		}

		// Deprecated source, still supported in v1alpha1.
		if cm := cr.Spec.Settings.DefaultUserPassword.ConfigMap; cm != nil { //nolint:staticcheck // see comment above
			configMapRef = &corev1.ConfigMapKeySelector{
				Name: cm.Name,
				Key:  cm.Key,
			}
		}

		container.Env = append(container.Env, corev1.EnvVar{
			Name: EnvDefaultUserPassword,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef:    secretRef,
				ConfigMapKeyRef: configMapRef,
			},
		})
	}

	container, err := controller.ApplyContainerTemplateOverrides(&container, &cr.Spec.ContainerTemplate)
	if err != nil {
		return corev1.Container{}, fmt.Errorf("apply container template overrides: %w", err)
	}

	return container, nil
}

type protocolType = string

const (
	protocolTypeInterserver    protocolType = internal.ClickHousePortNameInterserver
	protocolTypePrometheus     protocolType = internal.ClickHousePortNamePrometheus
	protocolTypeManagement     protocolType = internal.ClickHousePortNameManagement
	protocolTypeManagementHTTP protocolType = internal.ClickHousePortNameManagementHTTP
	protocolTypeTCP            protocolType = internal.ClickHousePortNameTCP
	protocolTypeTCPSecure      protocolType = internal.ClickHousePortNameTCPSecure
	protocolTypeHTTP           protocolType = internal.ClickHousePortNameHTTP
	protocolTypeHTTPSecure     protocolType = internal.ClickHousePortNameHTTPSecure
)

type protocol struct {
	Type        string  `yaml:"type"`
	Port        int32   `yaml:"port,omitempty"`
	Impl        string  `yaml:"impl,omitempty"`
	Description string  `yaml:"description,omitempty"`
	Internal    bool    `yaml:"-"`
	AppProtocol *string `yaml:"-"`
}

func buildProtocols(cr *v1.ClickHouseCluster) map[protocolType]protocol {
	protocols := map[protocolType]protocol{
		protocolTypeInterserver: {
			Type:        protocolTypeInterserver,
			Port:        PortInterserver,
			Description: protocolTypeInterserver,
			Internal:    true,
			AppProtocol: new(controller.AppProtocolHTTP),
		},
		protocolTypePrometheus: {
			Type:        protocolTypePrometheus,
			Port:        PortPrometheusScrape,
			Description: protocolTypePrometheus,
			AppProtocol: new(controller.AppProtocolHTTP),
		},
		protocolTypeManagement: {
			Type:        protocolTypeTCP,
			Port:        PortManagement,
			Description: "tcp-management",
			Internal:    true,
			AppProtocol: new(controller.AppProtocolTCP),
		},
		protocolTypeManagementHTTP: {
			Type:        protocolTypeHTTP,
			Port:        PortManagementHTTP,
			Description: "http-management",
			Internal:    true,
			AppProtocol: new(controller.AppProtocolHTTP),
		},
		protocolTypeTCP: {
			Type: protocolTypeTCP,
		},
		protocolTypeHTTP: {
			Type: protocolTypeHTTP,
		},
	}

	if !cr.Spec.Settings.TLS.Enabled || !cr.Spec.Settings.TLS.Required {
		protocols[protocolTypeHTTP] = protocol{
			Type:        protocolTypeHTTP,
			Port:        PortHTTP,
			Description: protocolTypeHTTP,
			AppProtocol: new(controller.AppProtocolHTTP),
		}
		protocols[protocolTypeTCP] = protocol{
			Type:        protocolTypeTCP,
			Port:        PortNative,
			Description: "native protocol",
			AppProtocol: new(controller.AppProtocolTCP),
		}
	}

	if cr.Spec.Settings.TLS.Enabled {
		protocols[protocolTypeTCPSecure] = protocol{
			Type:        "tls",
			Port:        PortNativeSecure,
			Impl:        protocolTypeTCP,
			Description: "secure native protocol",
			AppProtocol: new(controller.AppProtocolTCP),
		}
		protocols[protocolTypeHTTPSecure] = protocol{
			Type:        "tls",
			Port:        PortHTTPSecure,
			Impl:        protocolTypeHTTP,
			Description: "https",
			AppProtocol: new(controller.AppProtocolHTTPS),
		}
	}

	return protocols
}

func buildVolumes(r *clickhouseReconciler, id v1.ClickHouseReplicaID) []corev1.Volume {
	defaultConfigMapMode := corev1.ConfigMapVolumeSourceDefaultMode

	configVolumes := map[string]corev1.Volume{}
	for _, generator := range generators {
		if !generator.Enabled(r) {
			continue
		}

		volume, ok := configVolumes[generator.Path()]
		if !ok {
			volume = corev1.Volume{
				Name: controllerutil.PathToName(generator.Path()),
				ConfigMap: &corev1.ConfigMapVolumeSource{
					DefaultMode: &defaultConfigMapMode,
					Name:        r.Cluster.ConfigMapNameByReplicaID(id),
				},
			}
		}

		volume.ConfigMap.Items = append(volume.ConfigMap.Items, corev1.KeyToPath{
			Key:  generator.ConfigKey(),
			Path: generator.Filename(),
		})
		configVolumes[generator.Path()] = volume
	}

	var volumes []corev1.Volume
	for _, volume := range configVolumes {
		controllerutil.SortKey(volume.ConfigMap.Items, func(item corev1.KeyToPath) string {
			return item.Key
		})
		volumes = append(volumes, volume)
	}

	if r.Cluster.Spec.Settings.TLS.Enabled {
		volumes = append(volumes, corev1.Volume{
			Name: internal.TLSVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName:  r.Cluster.Spec.Settings.TLS.ServerCertSecret.Name,
				DefaultMode: new(controller.TLSFileMode),
				Items: []corev1.KeyToPath{
					{Key: "tls.crt", Path: CertificateFilename},
					{Key: "tls.key", Path: KeyFilename},
				},
			},
		})
	}

	if r.Cluster.Spec.Settings.TLS.CABundle != nil {
		volumes = append(volumes, corev1.Volume{
			Name: internal.CustomCAVolumeName,
			Secret: &corev1.SecretVolumeSource{
				SecretName:  r.Cluster.Spec.Settings.TLS.CABundle.Name,
				DefaultMode: new(controller.TLSFileMode),
				Items: []corev1.KeyToPath{
					{Key: r.Cluster.Spec.Settings.TLS.CABundle.Key, Path: CustomCAFilename},
				},
			},
		})
	}

	if r.Cluster.Spec.DataVolumeClaimSpec == nil && !controller.UserMountsAt(r.Cluster.Spec.ContainerTemplate.VolumeMounts, internal.ClickHouseDataPath) {
		volumes = append(volumes, corev1.Volume{
			Name:     internal.PersistentVolumeName,
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		})
	}

	return volumes
}

func buildMounts(r *clickhouseReconciler) []corev1.VolumeMount {
	var volumeMounts []corev1.VolumeMount

	if r.Cluster.Spec.DataVolumeClaimSpec != nil {
		volumeMounts = append(volumeMounts,
			corev1.VolumeMount{
				Name:      internal.PersistentVolumeName,
				MountPath: internal.ClickHouseDataPath,
				SubPath:   controller.PersistentVolumeDataSubPath,
			},
			corev1.VolumeMount{
				Name:      internal.PersistentVolumeName,
				MountPath: "/var/log/clickhouse-server",
				SubPath:   controller.PersistentVolumeLogSubPath,
			},
		)
	} else if !controller.UserMountsAt(r.Cluster.Spec.ContainerTemplate.VolumeMounts, internal.ClickHouseDataPath) {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      internal.PersistentVolumeName,
			MountPath: internal.ClickHouseDataPath,
		})
	}

	for _, addl := range r.Cluster.Spec.AdditionalVolumeClaimTemplates {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      addl.Name,
			MountPath: AdditionalDiskBasePath + addl.Name,
		})
	}

	seenPaths := map[string]struct{}{}
	for _, generator := range generators {
		if !generator.Enabled(r) {
			continue
		}

		if _, ok := seenPaths[generator.Path()]; !ok {
			seenPaths[generator.Path()] = struct{}{}
			volumeMounts = append(volumeMounts, corev1.VolumeMount{
				Name:      controllerutil.PathToName(generator.Path()),
				MountPath: generator.Path(),
				ReadOnly:  true,
			})
		}
	}

	if r.Cluster.Spec.Settings.TLS.Enabled {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      internal.TLSVolumeName,
			MountPath: TLSConfigPath,
			ReadOnly:  true,
		})
	}

	if r.Cluster.Spec.Settings.TLS.CABundle != nil {
		volumeMounts = append(volumeMounts, corev1.VolumeMount{
			Name:      internal.CustomCAVolumeName,
			MountPath: TLSConfigPath,
			ReadOnly:  true,
		})
	}

	return volumeMounts
}

const networkPolicyKind = "NetworkPolicy"

func templateNetworkPolicy(cr *v1.ClickHouseCluster) *networkingv1.NetworkPolicy {
	app := cr.SpecificName()

	podLabels := map[string]string{
		controllerutil.LabelAppKey:  app,
		controllerutil.LabelRoleKey: controllerutil.LabelClickHouseValue,
	}

	self := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{MatchLabels: podLabels},
	}

	ingress := []networkingv1.NetworkPolicyIngressRule{
		{
			From:  []networkingv1.NetworkPolicyPeer{self},
			Ports: controller.TCPPorts(PortInterserver, PortManagement),
		},
		{
			// The management ports serve the operator, which may run in any namespace.
			From:  []networkingv1.NetworkPolicyPeer{controller.RolePeer(controllerutil.LabelOperatorValue)},
			Ports: controller.TCPPorts(PortManagement, PortManagementHTTP),
		},
	}

	return &networkingv1.NetworkPolicy{
		Kind:       networkPolicyKind,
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
