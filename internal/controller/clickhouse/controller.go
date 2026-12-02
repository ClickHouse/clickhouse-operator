package clickhouse

import (
	"context"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	"github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
	webhookv1 "github.com/ClickHouse/clickhouse-operator/internal/webhook/v1alpha1"
)

// ClusterController reconciles a ClickHouseCluster object.
type ClusterController struct {
	client.Client
	chctrl.Dependencies
	chctrl.Settings

	// APIReader reads directly from the API server, bypassing the label-filtered cache.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	Recorder  events.EventRecorder
	Webhook   webhookv1.ClickHouseClusterWebhook
	connCache *connCache
}

func keeperReferenceFieldValue(cluster *v1.ClickHouseCluster) []string {
	keeperKey := cluster.KeeperClusterNamespacedName()
	if keeperKey.Name == "" {
		return nil
	}

	return []string{keeperKey.String()}
}

// +kubebuilder:rbac:groups=clickhouse.com,resources=clickhouseclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=clickhouse.com,resources=clickhouseclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=clickhouse.com,resources=clickhouseclusters/finalizers,verbs=update

// +kubebuilder:rbac:groups="",resources=configmaps;services;pods,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets;persistentvolumeclaims,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=apps,resources=statefulsets/status,verbs=get
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;delete
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=networking.k8s.io,resources=networkpolicies,verbs=get;list;watch;create;update;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (cc *ClusterController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	cluster := &v1.ClickHouseCluster{}

	err := cc.Get(ctx, req.NamespacedName, cluster)
	if err != nil {
		if errors.IsNotFound(err) {
			cc.Logger.Info("clickhouse cluster not found")
			cc.connCache.Evict(req.NamespacedName, cc.Logger)

			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get ClickHouseCluster %s: %w", req.String(), err)
	}

	logger := cc.Logger.WithContext(ctx, cluster)

	if !cluster.DeletionTimestamp.IsZero() {
		logger.Info("clickhouse cluster is being deleted, skipping reconcile")
		cc.connCache.Evict(req.NamespacedName, cc.Logger)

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
			return ctrl.Result{}, fmt.Errorf("update clickhouse cluster status: %w", err)
		}

		return ctrl.Result{}, nil
	}

	chctrl.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               v1.ConditionTypeSpecValid,
		Status:             metav1.ConditionTrue,
		Reason:             v1.ConditionReasonSpecValid,
		ObservedGeneration: cluster.GetGeneration(),
	})

	reconciler := clickhouseReconciler{
		Controller:      cc,
		statusManager:   chctrl.NewStatusManager(cc, cluster),
		ResourceManager: chctrl.NewResourceManager(cc, cluster),
		Dependencies:    cc.Dependencies,
		Settings:        cc.Settings,
		connCache:       cc.connCache,

		Cluster:      cluster,
		ReplicaState: map[v1.ClickHouseReplicaID]replicaState{},

		unsyncedShards: map[int32]bool{},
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

// GetRecorder returns the ClickHouseCluster EventRecorder.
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

// SetupWithManager sets up the controller with the Manager.
func SetupWithManager(mgr ctrl.Manager, deps chctrl.Dependencies, settings chctrl.Settings) error {
	namedLogger := deps.Logger.Named("clickhouse")
	deps.Logger = namedLogger

	clickhouseController := &ClusterController{
		Client:       mgr.GetClient(),
		APIReader:    mgr.GetAPIReader(),
		Dependencies: deps,
		Settings:     settings,
		Scheme:       mgr.GetScheme(),
		Recorder:     mgr.GetEventRecorder("clickhouse-controller"),
		Webhook:      webhookv1.ClickHouseClusterWebhook{Log: namedLogger},
		connCache:    newConnCache(),
	}

	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &v1.ClickHouseCluster{}, chctrl.KeeperClusterReferenceField, func(obj client.Object) []string {
		cluster, ok := obj.(*v1.ClickHouseCluster)
		if !ok {
			return nil
		}

		return keeperReferenceFieldValue(cluster)
	}); err != nil {
		return fmt.Errorf("index ClickHouseCluster keeper reference: %w", err)
	}

	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		WithOptions(controller.Options{MaxConcurrentReconciles: settings.MaxConcurrentReconciles}).
		For(&v1.ClickHouseCluster{}, builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Watches(
			&v1.KeeperCluster{},
			handler.EnqueueRequestsFromMapFunc(clickhouseController.clickHouseClustersForKeeper),
		).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(clickhouseController.clickHouseClustersForPod),
		).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.ConfigMap{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.Service{}).
		Owns(&batchv1.Job{})

	if settings.EnableNetworkPolicy {
		controllerBuilder = controllerBuilder.Owns(&networkingv1.NetworkPolicy{})
	}

	if settings.EnablePDB {
		controllerBuilder = controllerBuilder.Owns(&policyv1.PodDisruptionBudget{})
	}

	if settings.ObserveInterval > 0 {
		observer := chctrl.NewObserver("observer", namedLogger, settings.ObserveInterval,
			listClusters(mgr), clickhouseController.observeDigest)
		if err := mgr.Add(observer); err != nil {
			return fmt.Errorf("add clickhouse observer to manager: %w", err)
		}

		controllerBuilder = controllerBuilder.WatchesRawSource(observer.Source())
	}

	err := controllerBuilder.
		WithEventFilter(predicate.ResourceVersionChangedPredicate{}).
		Complete(clickhouseController)
	if err != nil {
		return fmt.Errorf("setup ClickHouse controller: %w", err)
	}

	// Close pooled connections on manager stop so ClickHouse sees a graceful close.
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		<-ctx.Done()
		clickhouseController.connCache.Close(namedLogger)

		return nil
	})); err != nil {
		return fmt.Errorf("close cached ClickHouse connections: %w", err)
	}

	return nil
}

func (cc *ClusterController) clickHouseClustersForKeeper(ctx context.Context, obj client.Object) []reconcile.Request {
	zk, ok := obj.(*v1.KeeperCluster)
	if !ok {
		panic(fmt.Errorf("expected v1.KeeperCluster but got a %T", obj))
	}

	// List all ClickHouseClusters that reference this KeeperCluster
	var chList v1.ClickHouseClusterList
	if err := cc.List(ctx, &chList, client.MatchingFields{
		chctrl.KeeperClusterReferenceField: zk.NamespacedName().String(),
	}); err != nil {
		return nil
	}

	var requests []reconcile.Request
	for _, ch := range chList.Items {
		requests = append(requests, reconcile.Request{
			Name:      ch.Name,
			Namespace: ch.Namespace,
		})
	}

	return requests
}

func (cc *ClusterController) clickHouseClustersForPod(_ context.Context, obj client.Object) []reconcile.Request {
	cluster := obj.GetLabels()[controllerutil.LabelClusterKey]
	if cluster == "" || obj.GetLabels()[controllerutil.LabelRoleKey] != controllerutil.LabelClickHouseValue {
		return nil
	}

	return []reconcile.Request{{
		Namespace: obj.GetNamespace(),
		Name:      cluster}}
}

func listClusters(mgr ctrl.Manager) func(ctx context.Context) ([]*v1.ClickHouseCluster, error) {
	return func(ctx context.Context) ([]*v1.ClickHouseCluster, error) {
		var list v1.ClickHouseClusterList
		if err := mgr.GetClient().List(ctx, &list); err != nil {
			return nil, fmt.Errorf("list ClickHouseClusters: %w", err)
		}

		clusters := make([]*v1.ClickHouseCluster, 0, len(list.Items))
		for i := range list.Items {
			clusters = append(clusters, &list.Items[i])
		}

		return clusters, nil
	}
}

// observeDigest summarizes reachability, applied reload revisions, and system.warnings of all replicas.
func (cc *ClusterController) observeDigest(ctx context.Context, cluster *v1.ClickHouseCluster) string {
	var secret corev1.Secret
	if err := cc.Get(ctx, types.NamespacedName{Namespace: cluster.Namespace, Name: cluster.SecretName()}, &secret); err != nil {
		return "secret-unavailable"
	}

	cmd, ok := newObservingCommander(cc.Logger, cluster, &secret, cc.Dialer, cc.connCache)
	if !ok {
		return "connections-pending"
	}

	ids := slices.Collect(cluster.ReplicaIDs())

	results := controllerutil.ExecuteParallel(ctx, ids, func(ctx context.Context, id v1.ClickHouseReplicaID) (string, error) {
		probe, err := cmd.Probe(ctx, id)
		if err != nil {
			return "", fmt.Errorf("probe replica: %w", err)
		}

		warnings, err := cmd.Warnings(ctx, id)
		if err != nil {
			return "", fmt.Errorf("fetch warnings: %w", err)
		}

		slices.Sort(warnings)

		return fmt.Sprintf("%s/%s:%s", probe.ReloadConfigRevision, probe.UsersReloadConfigRevision, strings.Join(warnings, ",")), nil
	}, controllerutil.WithTaskTimeout(chctrl.LoadReplicaStateTimeout))

	var sb strings.Builder

	for _, id := range ids {
		res := results[id]
		if res.Err != nil {
			_, _ = fmt.Fprintf(&sb, "%s=unreachable;", id)
			continue
		}

		_, _ = fmt.Fprintf(&sb, "%s=%s;", id, res.Result)
	}

	return sb.String()
}
