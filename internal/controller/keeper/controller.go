package keeper

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
	webhookv1 "github.com/ClickHouse/clickhouse-operator/internal/webhook/v1alpha1"
)

// ClusterController reconciles a KeeperCluster object.
type ClusterController struct {
	client.Client
	chctrl.Dependencies
	chctrl.Settings

	Scheme   *runtime.Scheme
	Recorder events.EventRecorder
	Webhook  webhookv1.KeeperClusterWebhook

	// APIReader reads directly from the API server, bypassing the label-filtered cache.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=clickhouse.com,resources=keeperclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=clickhouse.com,resources=keeperclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=clickhouse.com,resources=keeperclusters/finalizers,verbs=update

// +kubebuilder:rbac:groups="",resources=configmaps;services;pods,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets/status,verbs=get
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=clickhouse.com,resources=clickhouseclusters,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (cc *ClusterController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cluster := &v1.KeeperCluster{}

	err := cc.Get(ctx, req.NamespacedName, cluster)
	if err != nil {
		if errors.IsNotFound(err) {
			cc.Logger.Info("keeper cluster not found")
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get KeeperCluster %s: %w", req.String(), err)
	}

	logger := cc.Logger.WithContext(ctx, cluster)

	if !cluster.DeletionTimestamp.IsZero() {
		logger.Info("keeper cluster is being deleted, skipping reconcile")

		return ctrl.Result{}, nil
	}

	if err := cc.Webhook.Default(ctx, cluster); err != nil {
		return ctrl.Result{}, fmt.Errorf("fill defaults before reconcile: %w", err)
	}

	if _, err := cc.Webhook.ValidateCreate(ctx, cluster); err != nil {
		chctrl.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               v1.ConditionTypeSpecValid,
			Status:             metav1.ConditionFalse,
			Reason:             v1.ConditionReasonSpecInvalid,
			Message:            err.Error(),
			ObservedGeneration: cluster.GetGeneration(),
		})
		chctrl.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
			Type:               v1.ConditionTypeReconcileSucceeded,
			Status:             metav1.ConditionFalse,
			Reason:             v1.ConditionReasonSpecInvalid,
			Message:            "Reconcile skipped: spec validation failed",
			ObservedGeneration: cluster.GetGeneration(),
		})

		if err := cc.Status().Update(ctx, cluster); err != nil {
			return ctrl.Result{}, fmt.Errorf("update keeper cluster status: %w", err)
		}

		return ctrl.Result{}, nil
	}

	chctrl.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               v1.ConditionTypeSpecValid,
		Status:             metav1.ConditionTrue,
		Reason:             v1.ConditionReasonSpecValid,
		ObservedGeneration: cluster.GetGeneration(),
	})

	reconciler := keeperReconciler{
		Controller:      cc,
		statusManager:   chctrl.NewStatusManager(cc, cluster),
		ResourceManager: chctrl.NewResourceManager(cc, cluster),
		Dependencies:    cc.Dependencies,
		Settings:        cc.Settings,

		Cluster:      cluster,
		ReplicaState: map[v1.KeeperReplicaID]replicaState{},
	}

	return reconciler.sync(ctx, logger)
}

// GetClient returns the K8S Client.
func (cc *ClusterController) GetClient() client.Client {
	return cc.Client
}

// GetAPIReader returns a reader that bypasses the cache, defaulting to the Client when unset.
func (cc *ClusterController) GetAPIReader() client.Reader {
	if cc.APIReader == nil {
		return cc.Client
	}

	return cc.APIReader
}

// GetScheme returns initialized with the Cluster Scheme.
func (cc *ClusterController) GetScheme() *runtime.Scheme {
	return cc.Scheme
}

// GetRecorder returns the KeeperCluster EventRecorder.
func (cc *ClusterController) GetRecorder() events.EventRecorder {
	return cc.Recorder
}

// GetVersionChecker returns the version upgrade Checker.
func (cc *ClusterController) GetVersionChecker() *upgrade.Checker {
	return cc.Checker
}

// GetDialer returns the custom dialer, or nil.
func (cc *ClusterController) GetDialer() controllerutil.DialContextFunc {
	return cc.Dialer
}

func keeperClustersForClickHouse(_ context.Context, obj client.Object) []reconcile.Request {
	cluster, ok := obj.(*v1.ClickHouseCluster)
	if !ok {
		return nil
	}

	keeperKey := cluster.KeeperClusterNamespacedName()
	if keeperKey.Name == "" {
		return nil
	}

	return []reconcile.Request{{NamespacedName: keeperKey}}
}

// SetupWithManager sets up the controller with the Manager.
func SetupWithManager(mgr ctrl.Manager, deps chctrl.Dependencies, settings chctrl.Settings) error {
	namedLogger := deps.Logger.Named("keeper")
	deps.Logger = namedLogger

	keeperController := &ClusterController{
		Client:       mgr.GetClient(),
		APIReader:    mgr.GetAPIReader(),
		Dependencies: deps,
		Settings:     settings,
		Scheme:       mgr.GetScheme(),
		Recorder:     mgr.GetEventRecorder("keeper-controller"),
		Webhook:      webhookv1.KeeperClusterWebhook{Log: namedLogger},
	}

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: settings.MaxConcurrentReconciles}).
		For(&v1.KeeperCluster{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Service{})

	if settings.EnableNetworkPolicy {
		controllerBuilder = controllerBuilder.
			Owns(&networkingv1.NetworkPolicy{}).
			Watches(
				&v1.ClickHouseCluster{},
				handler.EnqueueRequestsFromMapFunc(keeperClustersForClickHouse),
				builder.WithPredicates(predicate.GenerationChangedPredicate{}),
			)
	}

	if settings.EnablePDB {
		controllerBuilder = controllerBuilder.Owns(&policyv1.PodDisruptionBudget{})
	}

	if settings.ObserveInterval > 0 {
		observer := chctrl.NewObserver("keeper-observer", deps.Logger, settings.ObserveInterval,
			listClusters(mgr), keeperController.observeDigest)
		if err := mgr.Add(observer); err != nil {
			return fmt.Errorf("add keeper observer to manager: %w", err)
		}

		controllerBuilder = controllerBuilder.WatchesRawSource(observer.Source())
	}

	err := controllerBuilder.
		WithEventFilter(predicate.ResourceVersionChangedPredicate{}).
		Complete(keeperController)
	if err != nil {
		return fmt.Errorf("setup Keeper controller: %w", err)
	}

	return nil
}

func listClusters(mgr ctrl.Manager) func(ctx context.Context) ([]*v1.KeeperCluster, error) {
	return func(ctx context.Context) ([]*v1.KeeperCluster, error) {
		var list v1.KeeperClusterList
		if err := mgr.GetClient().List(ctx, &list); err != nil {
			return nil, fmt.Errorf("list KeeperClusters: %w", err)
		}

		clusters := make([]*v1.KeeperCluster, 0, len(list.Items))
		for i := range list.Items {
			clusters = append(clusters, &list.Items[i])
		}

		return clusters, nil
	}
}

// observeDigest summarizes the externally observable quorum state of the cluster.
func (cc *ClusterController) observeDigest(ctx context.Context, cluster *v1.KeeperCluster) string {
	var pods corev1.PodList
	if err := cc.List(ctx, &pods, controllerutil.AppRequirements(cluster.Namespace, cluster.SpecificName())); err != nil {
		return "pods-unavailable"
	}

	podIPs := map[v1.KeeperReplicaID]string{}
	for _, pod := range pods.Items {
		if !pod.DeletionTimestamp.IsZero() {
			continue
		}

		if id, err := v1.KeeperReplicaIDFromLabels(pod.Labels); err == nil {
			podIPs[id] = pod.Status.PodIP
		}
	}

	ids := make([]v1.KeeperReplicaID, 0, cluster.Replicas())
	for i := range cluster.Replicas() {
		ids = append(ids, v1.KeeperReplicaID(i))
	}

	states := controllerutil.ExecuteParallel(ctx, ids, func(ctx context.Context, id v1.KeeperReplicaID) (string, error) {
		if podIPs[id] == "" {
			return "unreachable", nil
		}

		status := getServerStatus(ctx, cc.Logger.With("replica_id", id), cc.Dialer,
			podIPs[id], cluster.Spec.Settings.TLS.Required)

		return cmp.Or(status.ServerState, "unreachable"), nil
	}, controllerutil.WithTaskTimeout(chctrl.LoadReplicaStateTimeout))

	var sb strings.Builder
	for _, id := range ids {
		_, _ = fmt.Fprintf(&sb, "%d=%s;", id, states[id].Result)
	}

	return sb.String()
}
