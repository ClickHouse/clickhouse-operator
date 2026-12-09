package v1alpha1

import (
	"context"
	"errors"
	"fmt"
	"strings"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	chv1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	"github.com/ClickHouse/clickhouse-operator/internal"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// KeeperClusterWebhook implements a validating and mutating webhook for KeeperCluster.
// +kubebuilder:webhook:path=/mutate-clickhouse-com-v1alpha1-keepercluster,mutating=true,failurePolicy=ignore,sideEffects=None,groups=clickhouse.com,resources=keeperclusters,verbs=create;update,versions=v1alpha1,name=mkeepercluster.kb.io,admissionReviewVersions=v1
// +kubebuilder:webhook:path=/validate-clickhouse-com-v1alpha1-keepercluster,mutating=false,failurePolicy=ignore,sideEffects=None,groups=clickhouse.com,resources=keeperclusters,verbs=create;update,versions=v1alpha1,name=vkeepercluster.kb.io,admissionReviewVersions=v1
type KeeperClusterWebhook struct {
	Log controllerutil.Logger
}

var _ admission.Defaulter[*chv1.KeeperCluster] = &KeeperClusterWebhook{}
var _ admission.Validator[*chv1.KeeperCluster] = &KeeperClusterWebhook{}

// SetupKeeperWebhookWithManager registers the webhook for KeeperCluster in the manager.
func SetupKeeperWebhookWithManager(mgr ctrl.Manager, log controllerutil.Logger) error {
	wh := &KeeperClusterWebhook{
		Log: log.Named("keeper-webhook"),
	}

	err := ctrl.NewWebhookManagedBy(mgr, &chv1.KeeperCluster{}).
		WithDefaulter(wh).
		WithValidator(wh).
		Complete()
	if err != nil {
		return fmt.Errorf("setup KeeperCluster webhook: %w", err)
	}

	return nil
}

// Default implements webhook.CustomDefaulter so a webhook will be registered for the type.
func (w *KeeperClusterWebhook) Default(_ context.Context, cluster *chv1.KeeperCluster) error {
	w.Log.Debug("Filling defaults", "name", cluster.Name, "namespace", cluster.Namespace)
	cluster.Spec.WithDefaults()

	return nil
}

// ValidateCreate implements webhook.CustomValidator so a webhook will be registered for the type.
func (w *KeeperClusterWebhook) ValidateCreate(_ context.Context, cluster *chv1.KeeperCluster) (warnings admission.Warnings, err error) {
	warns, errs := w.validateImpl(cluster)

	return warns, errors.Join(errs...)
}

// ValidateUpdate implements webhook.CustomValidator so a webhook will be registered for the type.
func (w *KeeperClusterWebhook) ValidateUpdate(_ context.Context, oldCluster, newCluster *chv1.KeeperCluster) (warnings admission.Warnings, err error) {
	warns, errs := w.validateImpl(newCluster)

	if err := validateDataVolumeSpecChanges(
		oldCluster.Spec.DataVolumeClaimSpec,
		newCluster.Spec.DataVolumeClaimSpec,
	); err != nil {
		errs = append(errs, err)
	}

	if oldCluster.Spec.ReplicaIDOffset != newCluster.Spec.ReplicaIDOffset {
		errs = append(errs, errors.New("spec.replicaIDOffset is immutable"))
	}

	return warns, errors.Join(errs...)
}

// ValidateDelete implements webhook.CustomValidator so a webhook will be registered for the type.
func (w *KeeperClusterWebhook) ValidateDelete(context.Context, *chv1.KeeperCluster) (warnings admission.Warnings, err error) {
	return nil, nil
}

func (w *KeeperClusterWebhook) validateImpl(obj *chv1.KeeperCluster) (admission.Warnings, []error) {
	w.Log.Debug("Validating spec", "name", obj.Name, "namespace", obj.Namespace)

	var (
		errs []error
	)

	if err := obj.Spec.PodDisruptionBudget.Validate(); err != nil {
		errs = append(errs, err)
	}

	warns, volumeErrs := validateVolumes(
		obj.Spec.PodTemplate.Volumes,
		obj.Spec.ContainerTemplate.VolumeMounts,
		internal.ReservedKeeperVolumeNames,
		internal.KeeperDataPath,
		obj.Spec.DataVolumeClaimSpec != nil,
	)
	errs = append(errs, volumeErrs...)

	if err := obj.Spec.Settings.TLS.Validate(); err != nil {
		errs = append(errs, err)
	}

	peerWarns, peerErrs := validateKeeperExternalPeers(obj)
	warns = append(warns, peerWarns...)
	errs = append(errs, peerErrs...)

	return warns, errs
}

func validateKeeperExternalPeers(obj *chv1.KeeperCluster) (admission.Warnings, []error) {
	var (
		warns admission.Warnings
		errs  []error
	)

	replicas := obj.Replicas()
	peers := obj.Spec.ExternalPeers
	offset := obj.Spec.ReplicaIDOffset

	if len(peers) == 0 {
		if replicas > 0 && replicas%2 == 0 {
			errs = append(errs, fmt.Errorf("spec.replicas: %d must be odd (or 0) unless spec.externalPeers is configured", replicas))
		}

		return warns, errs
	}

	total := int(replicas) + len(peers)
	if total > internal.KeeperMaxReplicas {
		errs = append(errs, fmt.Errorf(
			"total Keeper ensemble size (%d local + %d external = %d) must not exceed %d",
			replicas, len(peers), total, internal.KeeperMaxReplicas,
		))
	} else if replicas > 0 && total%2 == 0 {
		warns = append(warns, fmt.Sprintf(
			"total Keeper ensemble size (%d local + %d external = %d) is even; an odd number of Raft voting members is recommended for fault tolerance",
			replicas, len(peers), total,
		))
	}

	type hostPort struct {
		host string
		port int32
	}

	seenIDs := make(map[int32]int, len(peers))
	seenEndpoints := make(map[hostPort]int, len(peers))

	for i, peer := range peers {
		if prev, ok := seenIDs[peer.ID]; ok {
			errs = append(errs, fmt.Errorf("spec.externalPeers[%d].id: %d duplicates spec.externalPeers[%d].id", i, peer.ID, prev))
		} else {
			seenIDs[peer.ID] = i
		}

		if replicas > 0 && peer.ID >= offset && peer.ID < offset+replicas {
			errs = append(errs, fmt.Errorf(
				"spec.externalPeers[%d].id: %d collides with locally managed replica IDs [%d..%d]",
				i, peer.ID, offset, offset+replicas-1,
			))
		}

		port := peer.Port
		if port == 0 {
			port = internal.KeeperPortInterserver
		}

		ep := hostPort{host: strings.ToLower(peer.Host), port: port}
		if prev, ok := seenEndpoints[ep]; ok {
			errs = append(errs, fmt.Errorf("spec.externalPeers[%d]: %s:%d duplicates spec.externalPeers[%d]", i, peer.Host, port, prev))
		} else {
			seenEndpoints[ep] = i
		}
	}

	return warns, errs
}
