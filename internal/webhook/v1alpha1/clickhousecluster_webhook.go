package v1alpha1

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	chv1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// SetupClickHouseWebhookWithManager registers the webhook for ClickHouseCluster in the manager.
func SetupClickHouseWebhookWithManager(mgr ctrl.Manager, log controllerutil.Logger) error {
	wh := &ClickHouseClusterWebhook{
		Log: log.Named("clickhouse-webhook"),
	}

	err := ctrl.NewWebhookManagedBy(mgr, &chv1.ClickHouseCluster{}).
		WithValidator(wh).
		WithDefaulter(wh).
		Complete()
	if err != nil {
		return fmt.Errorf("setup ClickHouseCluster webhook: %w", err)
	}

	return nil
}

// ClickHouseClusterWebhook implements a validating and mutating webhook for ClickHouseCluster.
// +kubebuilder:webhook:path=/mutate-clickhouse-com-v1alpha1-clickhousecluster,mutating=true,failurePolicy=ignore,sideEffects=None,groups=clickhouse.com,resources=clickhouseclusters,verbs=create;update,versions=v1alpha1,name=mclickhousecluster-v1alpha1.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-clickhouse-com-v1alpha1-clickhousecluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=clickhouse.com,resources=clickhouseclusters,verbs=create;update,versions=v1alpha1,name=vclickhousecluster-v1alpha1.kb.io,admissionReviewVersions=v1
type ClickHouseClusterWebhook struct {
	Log controllerutil.Logger
}

var _ admission.Defaulter[*chv1.ClickHouseCluster] = &ClickHouseClusterWebhook{}
var _ admission.Validator[*chv1.ClickHouseCluster] = &ClickHouseClusterWebhook{}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the Kind ClickHouseCluster.
func (w *ClickHouseClusterWebhook) Default(_ context.Context, cluster *chv1.ClickHouseCluster) error {
	w.Log.Debug("Fill defaults", "name", cluster.Name, "namespace", cluster.Namespace)
	cluster.Spec.WithDefaults()

	// Only on create: existing clusters keep their system log tables unbounded.
	if cluster.CreationTimestamp.IsZero() && cluster.Spec.Settings.SystemLogsTTLDays == nil {
		cluster.Spec.Settings.SystemLogsTTLDays = new(int32(chv1.DefaultSystemLogsTTLDays))
	}

	return nil
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type ClickHouseCluster.
func (w *ClickHouseClusterWebhook) ValidateCreate(_ context.Context, cluster *chv1.ClickHouseCluster) (admission.Warnings, error) {
	warns, errs := w.validateImpl(cluster)

	return warns, errors.Join(errs...)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type ClickHouseCluster.
func (w *ClickHouseClusterWebhook) ValidateUpdate(_ context.Context, oldCluster, newCluster *chv1.ClickHouseCluster) (admission.Warnings, error) {
	w.Log.Debug("Validate update spec", "name", newCluster.Name, "namespace", newCluster.Namespace)

	warns, errs := w.validateImpl(newCluster)
	if oldCluster.Spec.Shards != nil && newCluster.Spec.Shards != nil &&
		*oldCluster.Spec.Shards > *newCluster.Spec.Shards {
		warns = append(warns, "Decreasing the number of shards is a destructive operation. It removes shards with all their data.")
	}

	if oldCluster.KeeperClusterNamespacedName() != newCluster.KeeperClusterNamespacedName() {
		warns = append(warns, "Changing the Keeper source (keeperClusterRef or externalKeeper) of a running cluster points ClickHouse at a different Keeper. "+
			"Replicated tables become read-only if it lacks their metadata.")
	}

	if err := validateDataVolumeSpecChanges(
		oldCluster.Spec.DataVolumeClaimSpec,
		newCluster.Spec.DataVolumeClaimSpec,
	); err != nil {
		errs = append(errs, err)
	}

	if err := validateAdditionalVolumeClaimTemplatesChanges(
		oldCluster.Spec.AdditionalVolumeClaimTemplates,
		newCluster.Spec.AdditionalVolumeClaimTemplates,
	); err != nil {
		errs = append(errs, err)
	}

	if oldCluster.Spec.ShardIDOffset != newCluster.Spec.ShardIDOffset {
		errs = append(errs, errors.New("spec.shardIDOffset is immutable"))
	}

	if oldCluster.Spec.ReplicaIDOffset != newCluster.Spec.ReplicaIDOffset {
		errs = append(errs, errors.New("spec.replicaIDOffset is immutable"))
	}

	return warns, errors.Join(errs...)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type ClickHouseCluster.
func (w *ClickHouseClusterWebhook) ValidateDelete(context.Context, *chv1.ClickHouseCluster) (admission.Warnings, error) {
	return nil, nil
}

func (w *ClickHouseClusterWebhook) validateImpl(obj *chv1.ClickHouseCluster) (admission.Warnings, []error) {
	w.Log.Debug("Validating spec", "name", obj.Name, "namespace", obj.Namespace)

	var (
		warns admission.Warnings
		errs  []error
	)

	if err := obj.Spec.Settings.TLS.Validate(); err != nil {
		errs = append(errs, err)
	}

	if err := obj.Spec.PodDisruptionBudget.Validate(); err != nil {
		errs = append(errs, err)
	}

	warns = append(warns, warnServerSectionsInUsersConfig(obj.Spec.Settings.ExtraUsersConfig.Raw)...)
	warns = append(warns, warnExtraConfigOverlap(obj.Spec.Settings.ExtraConfig.Raw, obj.Spec.Settings.ExtraReloadableConfig.Raw)...)

	additionalVolumeErrs := validateAdditionalVolumeClaimTemplates(obj.Spec.DataVolumeClaimSpec, obj.Spec.AdditionalVolumeClaimTemplates)
	errs = append(errs, additionalVolumeErrs...)

	reservedNames := slices.Clone(internal.ReservedClickHouseVolumeNames)
	for _, addl := range obj.Spec.AdditionalVolumeClaimTemplates {
		reservedNames = append(reservedNames, addl.Name)
	}

	volumeWarns, volumeErrs := validateVolumes(
		obj.Spec.PodTemplate.Volumes,
		obj.Spec.ContainerTemplate.VolumeMounts,
		reservedNames,
		internal.ClickHouseDataPath,
		obj.Spec.DataVolumeClaimSpec != nil,
	)
	warns = append(warns, volumeWarns...)
	errs = append(errs, volumeErrs...)

	if obj.Spec.Settings.DefaultUserPassword == nil {
		warns = append(warns, ".spec.settings.defaultUserPassword is empty, 'default' user will be without password ")
	} else {
		if err := obj.Spec.Settings.DefaultUserPassword.Validate(); err != nil {
			errs = append(errs, err)
		}

		if obj.Spec.Settings.DefaultUserPassword.ConfigMap != nil { //nolint:staticcheck // warn on deprecated field
			warns = append(warns, ".spec.settings.defaultUserPassword.configMap is deprecated and will be removed in v1alpha2: "+
				"ConfigMaps are not suitable for credentials, use .spec.settings.defaultUserPassword.secret instead")
		}
	}

	if obj.Spec.VersionProbeTemplate != nil { //nolint:staticcheck // warn on deprecated field
		warns = append(warns, ".spec.versionProbeTemplate is deprecated and will be removed in v1alpha2: "+
			"the version probe is replaced by .spec.imageVersionCatalog")
	}

	seenPorts := make(map[int32]int, len(obj.Spec.AdditionalPorts))
	for i, p := range obj.Spec.AdditionalPorts {
		if prev, ok := seenPorts[p.Port]; ok {
			errs = append(errs, fmt.Errorf("spec.additionalPorts[%d].port: %d duplicates spec.additionalPorts[%d].port", i, p.Port, prev))
		} else {
			seenPorts[p.Port] = i
		}
	}

	// Reject additionalPorts that collide with ports the operator may bind on its own.
	// All TLS-related ports are reserved unconditionally so flipping settings.tls.enabled
	// later cannot break a previously valid cluster.
	reservedPorts := map[int32]string{
		internal.ClickHousePortHTTP:             "HTTP",
		internal.ClickHousePortHTTPSecure:       "HTTPS",
		internal.ClickHousePortNative:           "native TCP",
		internal.ClickHousePortNativeSecure:     "native TLS",
		internal.ClickHousePortInterserver:      "interserver",
		internal.ClickHousePortPrometheusScrape: "Prometheus metrics",
		internal.ClickHousePortManagement:       "management",
		internal.ClickHousePortManagementHTTP:   "management HTTP",
	}

	reservedPortNames := map[string]struct{}{
		internal.ClickHousePortNameHTTP:           {},
		internal.ClickHousePortNameHTTPSecure:     {},
		internal.ClickHousePortNameTCP:            {},
		internal.ClickHousePortNameTCPSecure:      {},
		internal.ClickHousePortNameInterserver:    {},
		internal.ClickHousePortNamePrometheus:     {},
		internal.ClickHousePortNameManagement:     {},
		internal.ClickHousePortNameManagementHTTP: {},
	}

	for i, p := range obj.Spec.AdditionalPorts {
		if purpose, taken := reservedPorts[p.Port]; taken {
			errs = append(errs, fmt.Errorf(
				"spec.additionalPorts[%d].port: %d is reserved for the operator-managed %s port",
				i, p.Port, purpose,
			))
		}

		if _, taken := reservedPortNames[p.Name]; taken {
			errs = append(errs, fmt.Errorf(
				"spec.additionalPorts[%d].name: %q is reserved by the operator",
				i, p.Name,
			))
		}
	}

	extWarns, extErrs := validateClickHouseExternalReplicas(obj)
	warns = append(warns, extWarns...)
	errs = append(errs, extErrs...)

	return warns, errs
}

func validateClickHouseExternalReplicas(obj *chv1.ClickHouseCluster) (admission.Warnings, []error) {
	var (
		warns admission.Warnings
		errs  []error
	)

	if len(obj.Spec.ExternalReplicas) == 0 {
		return warns, errs
	}

	if obj.Spec.ExternalSecret == nil {
		warns = append(warns, ".spec.externalReplicas is set without .spec.externalSecret; "+
			"ensure cluster secrets (interserver-password, cluster-secret, keeper-identity, named-collections-key) match across all Kubernetes clusters")
	}

	type hostPort struct {
		host string
		port int32
	}

	seenIDs := make(map[chv1.ClickHouseReplicaID]int, len(obj.Spec.ExternalReplicas))
	seenEndpoints := make(map[hostPort]int, len(obj.Spec.ExternalReplicas))

	for i, ext := range obj.Spec.ExternalReplicas {
		id := chv1.ClickHouseReplicaID{ShardID: ext.Shard, Index: ext.Replica}
		if prev, ok := seenIDs[id]; ok {
			errs = append(errs, fmt.Errorf(
				"spec.externalReplicas[%d]: shard %d replica %d duplicates spec.externalReplicas[%d]",
				i, ext.Shard, ext.Replica, prev,
			))
		} else {
			seenIDs[id] = i
		}

		if !obj.ReplicaObsolete(id) {
			errs = append(errs, fmt.Errorf(
				"spec.externalReplicas[%d]: shard %d replica %d collides with locally managed replicas",
				i, ext.Shard, ext.Replica,
			))
		}

		port := ext.Port
		if port == 0 {
			port = internal.ClickHousePortManagement
		}

		ep := hostPort{host: strings.ToLower(ext.Host), port: port}
		if prev, ok := seenEndpoints[ep]; ok {
			errs = append(errs, fmt.Errorf(
				"spec.externalReplicas[%d]: %s:%d duplicates spec.externalReplicas[%d]",
				i, ext.Host, port, prev,
			))
		} else {
			seenEndpoints[ep] = i
		}
	}

	return warns, errs
}
