package keeper

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v2"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	chctrl "github.com/ClickHouse/clickhouse-operator/internal/controller"
	ctrlutil "github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
	"github.com/ClickHouse/clickhouse-operator/internal/upgrade"
)

type replicaState struct {
	chctrl.ReplicaState

	Status serverStatus
}

func (r replicaState) Ready(replicaCount int) bool {
	if r.STS == nil {
		return false
	}

	stsReady := r.STS.Status.ReadyReplicas == 1 // Not reliable, but allows to wait until pod is `green`
	if replicaCount == 1 {
		return stsReady && r.Status.ServerState == ModeStandalone
	}

	return stsReady && slices.Contains(clusterModes, r.Status.ServerState)
}

func (r replicaState) HasDiff(rev chctrl.RevisionState) bool {
	return rev.ReplicaHasDiff(r.ReplicaResources)
}

func (r replicaState) UpdateStage(rev chctrl.RevisionState, replicaCount int) chctrl.ReplicaUpdateStage {
	if r.STS == nil {
		return chctrl.StageNotExists
	}

	if r.StartupError != nil {
		return chctrl.StageError
	}

	if !r.StatefulSetUpdated() {
		return chctrl.StageUpdating
	}

	// Checked before HasDiff: an outdated leader must also block restarting the next replica.
	if r.Status.SyncedFollowers < r.Status.Followers {
		return chctrl.StageNotReadyUpToDate
	}

	if r.HasDiff(rev) {
		return chctrl.StageHasDiff
	}

	if !r.Ready(replicaCount) {
		return chctrl.StageNotReadyUpToDate
	}

	return chctrl.StageUpToDate
}

type statusManager = chctrl.StatusManager[v1.KeeperClusterStatus, *v1.KeeperClusterStatus, *v1.KeeperCluster]

type keeperReconciler struct {
	chctrl.Controller
	statusManager
	chctrl.ResourceManager
	chctrl.Dependencies
	chctrl.Settings

	Cluster      *v1.KeeperCluster
	ReplicaState map[v1.KeeperReplicaID]replicaState

	revs chctrl.RevisionState
	// Computed by reconcileActiveReplicaStatus
	HorizontalScaleAllowed bool
}

func (r *keeperReconciler) totalEnsembleSize() int {
	return len(r.ReplicaState) + len(r.Cluster.Spec.ExternalPeers)
}

var keeperConditionTypes = []v1.ConditionType{
	v1.ConditionTypeReplicaStartupSucceeded,
	v1.ConditionTypeHealthy,
	v1.ConditionTypeClusterSizeAligned,
	v1.ConditionTypeConfigurationInSync,
	v1.ConditionTypeVersionInSync,
	v1.ConditionTypeVersionUpgraded,
	v1.ConditionTypeReady,
	v1.KeeperConditionTypeScaleAllowed,
}

func (r *keeperReconciler) sync(ctx context.Context, log ctrlutil.Logger) (ctrl.Result, error) {
	log.Debug("Enter Keeper Reconcile", "spec", r.Cluster.Spec, "status", r.Cluster.Status)

	if ctrlutil.PauseRequested(r.Cluster, log) {
		r.SetUnknownConditions(v1.ConditionReasonReconciliationPaused, "Reconciliation is paused", keeperConditionTypes)
		r.SetCondition(metav1.Condition{
			Type:    v1.ConditionTypeReconcileSucceeded,
			Status:  metav1.ConditionFalse,
			Reason:  v1.ConditionReasonReconciliationPaused,
			Message: "Reconciliation is paused by the " + ctrlutil.AnnotationPauseReconciliation + " annotation",
		})

		if err := r.UpsertStatus(ctx, log); err != nil {
			return ctrl.Result{}, fmt.Errorf("update status of the paused cluster: %w", err)
		}

		return ctrl.Result{}, nil
	}

	r.SetUnknownConditions(v1.ConditionReasonStepFailed, "Reconcile stopped before condition evaluation", keeperConditionTypes)

	steps := []chctrl.ReconcileStep{
		{Name: "ClusterRevisions", Fn: r.reconcileClusterRevisions, Always: true},
		{Name: "ActiveReplicaStatus", Fn: r.reconcileActiveReplicaStatus, Always: true},
		{Name: "QuorumMembership", Fn: r.reconcileQuorumMembership},
		{Name: "CommonResources", Fn: r.reconcileCommonResources},
	}
	if r.EnableNetworkPolicy {
		steps = append(steps, chctrl.ReconcileStep{Name: "NetworkPolicy", Fn: r.reconcileNetworkPolicy, Always: true})
	}

	if r.EnablePDB {
		steps = append(steps, chctrl.ReconcileStep{Name: "PodDisruptionBudget", Fn: r.reconcilePodDisruptionBudget})
	}

	steps = append(steps,
		chctrl.ReconcileStep{Name: "ReplicaResources", Fn: r.reconcileReplicaResources},
		chctrl.ReconcileStep{Name: "CleanUp", Fn: r.reconcileCleanUp},
	)

	result, err := chctrl.RunSteps(ctx, log, steps)
	if err != nil {
		r.SetCondition(metav1.Condition{Type: v1.ConditionTypeReconcileSucceeded, Status: metav1.ConditionFalse, Reason: v1.ConditionReasonStepFailed, Message: "Reconcile returned error"})

		if updateErr := r.UpsertStatus(ctx, log); updateErr != nil {
			log.Error(updateErr, "failed to update status")
		}

		return ctrl.Result{}, fmt.Errorf("reconcile steps: %w", err)
	}

	r.Cluster.Status.ObservedGeneration = r.Cluster.Generation

	r.SetCondition(metav1.Condition{Type: v1.ConditionTypeReconcileSucceeded, Status: metav1.ConditionTrue, Reason: v1.ConditionReasonReconcileFinished, Message: "Reconcile succeeded"})
	log.Debug("reconciliation loop end", "result", result)

	if err := r.UpsertStatus(ctx, log); err != nil {
		return ctrl.Result{}, fmt.Errorf("update status after reconciliation: %w", err)
	}

	if result.IsZero() {
		result.RequeueAfter = r.ResyncPeriod
	}

	return result, nil
}

func (r *keeperReconciler) reconcileClusterRevisions(_ context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	updateRevision, err := ctrlutil.DeepHashObject(r.Cluster.Spec)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("get current spec revision: %w", err)
	}

	if updateRevision != r.Cluster.Status.UpdateRevision {
		r.Cluster.Status.UpdateRevision = updateRevision
		log.Debug(fmt.Sprintf("observed new CR revision %q", updateRevision))
	}

	r.revs.ConfigurationRevision, err = getConfigurationRevision(r.Cluster)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("get configuration revision: %w", err)
	}

	// For now keeper restarts on every config change.
	r.revs.RestartConfigRevision = r.revs.ConfigurationRevision

	if r.revs.ConfigurationRevision != r.Cluster.Status.ConfigurationRevision {
		r.Cluster.Status.ConfigurationRevision = r.revs.ConfigurationRevision
		log.Debug(fmt.Sprintf("observed new configuration revision %q", r.revs.ConfigurationRevision))
	}

	r.revs.StatefulSetRevision, err = getStatefulSetRevision(r.Cluster, r.revs.ConfigurationRevision)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("get StatefulSet revision: %w", err)
	}

	if r.revs.StatefulSetRevision != r.Cluster.Status.StatefulSetRevision {
		r.Cluster.Status.StatefulSetRevision = r.revs.StatefulSetRevision
		log.Debug(fmt.Sprintf("observed new StatefulSet revision %q", r.revs.StatefulSetRevision))
	}

	r.revs.PVCRevisions, err = chctrl.PVCRevisions(chctrl.DesiredPVCs(r.Cluster.Spec.DataVolumeClaimSpec, nil))
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("compute PVC revisions: %w", err)
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) reconcileActiveReplicaStatus(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	if r.Cluster.Replicas() == 0 {
		log.Debug("keeper replicaState count is zero")
		return chctrl.StepContinue(), nil
	}

	statefulSets, err := r.ListReplicaResources[v1.KeeperReplicaID, *appsv1.StatefulSet, *appsv1.StatefulSetList](ctx, log, v1.KeeperReplicaIDFromLabels)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list StatefulSets: %w", err)
	}

	configMaps, err := r.ListReplicaResources[v1.KeeperReplicaID, *corev1.ConfigMap, *corev1.ConfigMapList](ctx, log, v1.KeeperReplicaIDFromLabels)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list ConfigMaps: %w", err)
	}

	pods, err := r.ListReplicaResources[v1.KeeperReplicaID, *corev1.Pod, *corev1.PodList](ctx, log, v1.KeeperReplicaIDFromLabels)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list Pods: %w", err)
	}

	execResults := ctrlutil.ExecuteParallel(ctx, slices.Collect(maps.Keys(statefulSets)), func(ctx context.Context, id v1.KeeperReplicaID) (replicaState, error) {
		sts := statefulSets[id]
		pod := pods[id]

		startupErr := chctrl.PodStartupError(pod)

		var status serverStatus
		if startupErr == nil && sts.Status.ReadyReplicas > 0 && pod != nil && pod.Status.PodIP != "" {
			ctx, cancel := context.WithTimeout(ctx, chctrl.LoadReplicaStateTimeout)
			defer cancel()

			status = getServerStatus(ctx, log.With("replica_id", id), r.Dialer, pod.Status.PodIP,
				r.Cluster.Spec.Settings.TLS.Required)
		}

		pvcs, err := r.GetReplicaPVCs(ctx, sts)
		if err != nil {
			log.Error(err, "failed to get PVCs for replica", "replica_id", id)
		}

		log.Debug("load replica state done", "replica_id", id, "statefulset", sts.Name)

		return replicaState{
			Status: status,

			STS:          sts,
			CFG:          configMaps[id],
			PVCs:         pvcs,
			Pod:          pod,
			StartupError: startupErr,
		}, nil
	})
	for id, res := range execResults {
		if res.Err != nil {
			return chctrl.StepResult{}, fmt.Errorf("load replica state %d: %w", id, res.Err)
		}

		r.ReplicaState[id] = res.Result
	}

	// If replica existed before we need to mark it active as quorum expects it.
	if len(r.ReplicaState) > 0 && len(r.ReplicaState) < int(r.Cluster.Replicas()) {
		quorumReplicas, err := r.loadQuorumReplicas(ctx)
		if err != nil {
			return chctrl.StepResult{}, fmt.Errorf("load quorum replicas: %w", err)
		}

		for id := range quorumReplicas {
			if _, exists := r.ReplicaState[id]; !exists {
				log.Info("adding missing replica from quorum config", "replica_id", id)
				r.ReplicaState[id] = replicaState{
					Status: serverStatus{},
				}
			}
		}
	}

	if err := r.checkHorizontalScalingAllowed(ctx, log); err != nil {
		return chctrl.StepResult{}, err
	}

	r.evaluateReplicaConditions()

	if !r.HorizontalScaleAllowed {
		return chctrl.StepRequeue(chctrl.RequeueProbePoll), nil
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) reconcileQuorumMembership(_ context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	requestedReplicas := int(r.Cluster.Replicas())
	activeReplicas := len(r.ReplicaState)

	if activeReplicas == requestedReplicas {
		r.SetCondition(
			metav1.Condition{Type: v1.ConditionTypeClusterSizeAligned, Status: metav1.ConditionTrue, Reason: v1.ConditionReasonUpToDate, Message: ""},
			chctrl.EventSpec{
				Type:    corev1.EventTypeNormal,
				Reason:  v1.EventReasonHorizontalScaleCompleted,
				Action:  v1.EventActionScaling,
				Message: fmt.Sprintf("Cluster is scaled to the requested size: %d replicas", requestedReplicas),
			},
		)

		return chctrl.StepContinue(), nil
	}

	// New cluster creation, creates all replicas.
	if requestedReplicas > 0 && activeReplicas == 0 {
		log.Debug("creating all replicas")
		r.GetRecorder().Eventf(r.Cluster, nil, corev1.EventTypeNormal, v1.EventReasonReplicaCreated, "InitialCreate",
			"Initial cluster creation, creating %d replicas", requestedReplicas)
		r.SetCondition(metav1.Condition{Type: v1.ConditionTypeClusterSizeAligned, Status: metav1.ConditionTrue, Reason: v1.ConditionReasonUpToDate, Message: ""})

		for id := range r.Cluster.ReplicaIDs() {
			log.Info("creating new replica", "replica_id", id)
			r.ReplicaState[id] = replicaState{}
		}

		return chctrl.StepContinue(), nil
	}

	// Scale to zero replica count could be applied without checks.
	if requestedReplicas == 0 && activeReplicas > 0 {
		log.Debug("deleting all replicas", "replicas", slices.Collect(maps.Keys(r.ReplicaState)))
		r.SetCondition(metav1.Condition{Type: v1.ConditionTypeClusterSizeAligned, Status: metav1.ConditionTrue, Reason: v1.ConditionReasonUpToDate, Message: ""})
		r.GetRecorder().Eventf(r.Cluster, nil, corev1.EventTypeNormal, v1.EventReasonReplicaDeleted, v1.EventActionScaling,
			"Cluster scaled to 0 nodes, removing all %d replicas", len(r.ReplicaState))
		r.ReplicaState = map[v1.KeeperReplicaID]replicaState{}

		return chctrl.StepContinue(), nil
	}

	if activeReplicas < requestedReplicas {
		r.SetCondition(
			metav1.Condition{Type: v1.ConditionTypeClusterSizeAligned, Status: metav1.ConditionFalse, Reason: v1.ConditionReasonScalingUp, Message: "Cluster has less replicas than requested"},
			chctrl.EventSpec{
				Type:    corev1.EventTypeNormal,
				Reason:  v1.EventReasonHorizontalScaleStarted,
				Action:  v1.EventActionScaling,
				Message: fmt.Sprintf("Cluster scale up is started: current replicas %d, requested %d", activeReplicas, requestedReplicas),
			},
		)
	} else {
		r.SetCondition(
			metav1.Condition{Type: v1.ConditionTypeClusterSizeAligned, Status: metav1.ConditionFalse, Reason: v1.ConditionReasonScalingDown, Message: "Cluster has more replicas than requested"},
			chctrl.EventSpec{
				Type:    corev1.EventTypeNormal,
				Reason:  v1.EventReasonHorizontalScaleStarted,
				Action:  v1.EventActionScaling,
				Message: fmt.Sprintf("Cluster scale down is started: current replicas %d, requested %d", activeReplicas, requestedReplicas),
			},
		)
	}

	// For running cluster, allow quorum membership changes only in stable state.
	if !r.HorizontalScaleAllowed {
		log.Info("Delaying horizontal scaling, cluster is not in stable state")
		return chctrl.StepRequeue(chctrl.RequeueProbePoll), nil
	}

	// Add single replica in quorum, allocating the first free id in the cluster's local range.
	if activeReplicas < requestedReplicas {
		for id := range r.Cluster.ReplicaIDs() {
			if _, ok := r.ReplicaState[id]; !ok && !r.Cluster.IsExternalPeer(id) {
				log.Info("creating new replica", "replica_id", id)
				r.GetRecorder().Eventf(r.Cluster, nil, corev1.EventTypeNormal, v1.EventReasonReplicaCreated,
					v1.EventActionScaling, "Adding new replica %q to the cluster", r.Cluster.HostnameByID(id))
				r.ReplicaState[id] = replicaState{}

				return chctrl.StepContinue(), nil
			}
		}

		for id := v1.KeeperReplicaID(r.Cluster.Spec.ReplicaIDOffset); ; id++ {
			if _, ok := r.ReplicaState[id]; !ok && !r.Cluster.IsExternalPeer(id) {
				log.Info("creating new replica", "replica_id", id)
				r.GetRecorder().Eventf(r.Cluster, nil, corev1.EventTypeNormal, v1.EventReasonReplicaCreated,
					v1.EventActionScaling, "Adding new replica %q to the cluster", r.Cluster.HostnameByID(id))
				r.ReplicaState[id] = replicaState{}

				return chctrl.StepContinue(), nil
			}
		}
	}

	// Remove single replica from the quorum. Prefer bigger id.
	if activeReplicas > requestedReplicas {
		chosenIndex := v1.KeeperReplicaID(-1)
		for id := range r.ReplicaState {
			if chosenIndex == -1 || chosenIndex < id {
				chosenIndex = id
			}
		}

		if chosenIndex == -1 {
			log.Warn(fmt.Sprintf("no replica in cluster, but requested scale down: %d < %d", requestedReplicas, activeReplicas))
		}

		log.Info("deleting replica", "replica_id", chosenIndex)
		r.GetRecorder().Eventf(r.Cluster, nil, corev1.EventTypeNormal, v1.EventReasonReplicaDeleted, v1.EventActionScaling,
			"Deleting replica %q from the cluster", r.Cluster.HostnameByID(chosenIndex))
		delete(r.ReplicaState, chosenIndex)

		return chctrl.StepContinue(), nil
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) reconcilePodDisruptionBudget(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	if !r.Cluster.Spec.PodDisruptionBudget.Ignored() {
		pdb := templatePodDisruptionBudget(r.Cluster)
		if r.Cluster.Spec.PodDisruptionBudget.Enabled() {
			if _, err := r.ReconcilePodDisruptionBudget(ctx, log, pdb, v1.EventActionReconciling); err != nil {
				return chctrl.StepResult{}, fmt.Errorf("reconcile PodDisruptionBudget resource: %w", err)
			}
		} else {
			if err := r.Delete(ctx, pdb, v1.EventActionReconciling); err != nil {
				return chctrl.StepResult{}, fmt.Errorf("delete disabled PodDisruptionBudget resource: %w", err)
			}
		}
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) reconcileCommonResources(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	service := templateHeadlessService(r.Cluster)
	if _, err := r.ReconcileService(ctx, log, service, v1.EventActionReconciling); err != nil {
		return chctrl.StepResult{}, fmt.Errorf("reconcile service resource: %w", err)
	}

	configMap, err := templateQuorumConfig(r)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("template quorum config: %w", err)
	}

	if _, err = r.ReconcileConfigMap(ctx, log, configMap, v1.EventActionReconciling); err != nil {
		return chctrl.StepResult{}, fmt.Errorf("reconcile quorum config: %w", err)
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) reconcileNetworkPolicy(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	if r.Cluster.Spec.NetworkPolicy.Enabled() {
		var clickhouseClusters v1.ClickHouseClusterList
		if err := r.GetClient().List(ctx, &clickhouseClusters,
			client.MatchingFields{chctrl.KeeperClusterReferenceField: r.Cluster.NamespacedName().String()}); err != nil {
			return chctrl.StepResult{}, fmt.Errorf("list referencing ClickHouseClusters: %w", err)
		}

		slices.SortFunc(clickhouseClusters.Items, func(a, b v1.ClickHouseCluster) int {
			return cmp.Or(strings.Compare(a.Namespace, b.Namespace), strings.Compare(a.Name, b.Name))
		})

		desired := templateNetworkPolicy(r.Cluster, clickhouseClusters.Items)
		if _, err := r.ReconcileResource(ctx, log, desired, []string{"Spec"}, v1.EventActionReconciling); err != nil {
			return chctrl.StepResult{}, fmt.Errorf("reconcile NetworkPolicy: %w", err)
		}

		return chctrl.StepContinue(), nil
	}

	var policies networkingv1.NetworkPolicyList
	if err := r.GetClient().List(ctx, &policies,
		ctrlutil.AppRequirements(r.Cluster.Namespace, r.Cluster.SpecificName())); err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list NetworkPolicies: %w", err)
	}

	for _, policy := range policies.Items {
		if err := r.Delete(ctx, &policy, v1.EventActionReconciling); err != nil {
			return chctrl.StepResult{}, fmt.Errorf("delete NetworkPolicy %s: %w", policy.Name, err)
		}
	}

	return chctrl.StepContinue(), nil
}

// reconcileReplicaResources performs update on replicas ConfigMap and StatefulSet.
// If there are replicas that has no created StatefulSet, creates immediately.
// If all replicas exists performs rolling upgrade, with the following order preferences:
// NotExists -> CrashLoop/ImagePullErr -> HasDiff -> Any.
func (r *keeperReconciler) reconcileReplicaResources(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	highestStage := chctrl.StageUpToDate

	var replicasInStatus []v1.KeeperReplicaID

	totalReplicas := r.totalEnsembleSize()

	for id, state := range r.ReplicaState {
		stage := state.UpdateStage(r.revs, totalReplicas)
		if stage == highestStage {
			replicasInStatus = append(replicasInStatus, id)
			continue
		}

		if stage > highestStage {
			highestStage = stage
			replicasInStatus = []v1.KeeperReplicaID{id}
		}
	}

	var requeueAfter time.Duration

	switch highestStage {
	case chctrl.StageUpToDate:
		log.Info("all replicas are up to date")
		return chctrl.StepContinue(), nil
	case chctrl.StageNotReadyUpToDate:
		// A leader waiting for its followers to sync may have pending changes that must not apply yet.
		log.Info("waiting for updated replicas to become ready", "replicas", replicasInStatus, "priority", highestStage.String())
		return chctrl.StepRequeue(chctrl.RequeueProbePoll), nil
	case chctrl.StageUpdating:
		log.Info("waiting for updated replicas to become ready", "replicas", replicasInStatus, "priority", highestStage.String())

		requeueAfter = chctrl.RequeueProbePoll
	case chctrl.StageHasDiff:
		// Leave one replica to rolling update. replicasInStatus must not be empty.
		// Prefer replicas with higher id.
		chosenReplica := replicasInStatus[0]
		for _, id := range replicasInStatus {
			if id > chosenReplica {
				chosenReplica = id
			}
		}

		log.Info("updating chosen replica", "replica_id", chosenReplica, "replicas", replicasInStatus, "priority", highestStage.String())

		requeueAfter = chctrl.RequeueProbePoll
		replicasInStatus = []v1.KeeperReplicaID{chosenReplica}

	case chctrl.StageNotExists, chctrl.StageError:
		log.Info("updating replicas", "replicas", replicasInStatus, "priority", highestStage.String())
	}

	for _, id := range replicasInStatus {
		replicaResult, err := r.updateReplica(ctx, log, id)
		if err != nil {
			return chctrl.StepResult{}, fmt.Errorf("update replica %q: %w", id, err)
		}

		if replicaResult != nil && replicaResult.RequeueAfter > 0 {
			if requeueAfter == 0 || replicaResult.RequeueAfter < requeueAfter {
				requeueAfter = replicaResult.RequeueAfter
			}
		}
	}

	return chctrl.StepRequeue(requeueAfter), nil
}

func (r *keeperReconciler) reconcileCleanUp(ctx context.Context, log ctrlutil.Logger) (chctrl.StepResult, error) {
	configMaps, err := r.ListReplicaResources[v1.KeeperReplicaID, *corev1.ConfigMap, *corev1.ConfigMapList](ctx, log, v1.KeeperReplicaIDFromLabels)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list ConfigMaps: %w", err)
	}

	for id, configMap := range configMaps {
		if _, ok := r.ReplicaState[id]; ok {
			continue
		}

		log.Info("deleting stale ConfigMap", "replica_id", id, "configmap", configMap.Name)

		if err := r.Delete(ctx, configMap, v1.EventActionReconciling); err != nil {
			log.Error(err, "delete stale replica", "replica_id", id, "configmap", configMap.Name)
		}
	}

	statefulSets, err := r.ListReplicaResources[v1.KeeperReplicaID, *appsv1.StatefulSet, *appsv1.StatefulSetList](ctx, log, v1.KeeperReplicaIDFromLabels)
	if err != nil {
		return chctrl.StepResult{}, fmt.Errorf("list StatefulSets: %w", err)
	}

	for id, sts := range statefulSets {
		if _, ok := r.ReplicaState[id]; ok {
			continue
		}

		log.Info("deleting stale StatefulSet", "replica_id", id, "statefulset", sts.Name)

		if err := r.Delete(ctx, sts, v1.EventActionReconciling); err != nil {
			log.Error(err, "delete stale replica", "replica_id", id, "statefulset", sts.Name)
		}
	}

	return chctrl.StepContinue(), nil
}

func (r *keeperReconciler) evaluateReplicaConditions() {
	var (
		notReadyIDs, notUpdatedIDs []string
		startupErrors              = map[string]string{}
		replicasByMode             = map[string][]v1.KeeperReplicaID{}
	)

	totalReplicas := r.totalEnsembleSize()

	r.Cluster.Status.ReadyReplicas = 0
	for id, replica := range r.ReplicaState {
		idStr := fmt.Sprintf("%d", id)

		if replica.StartupError != nil {
			startupErrors[idStr] = *replica.StartupError
		}

		if !replica.Ready(totalReplicas) {
			notReadyIDs = append(notReadyIDs, idStr)
		} else {
			r.Cluster.Status.ReadyReplicas++
			replicasByMode[replica.Status.ServerState] = append(replicasByMode[replica.Status.ServerState], id)
		}

		if replica.HasDiff(r.revs) || !replica.StatefulSetUpdated() {
			notUpdatedIDs = append(notUpdatedIDs, idStr)
		}
	}

	r.SetCondition(chctrl.ReplicaStartupCondition(startupErrors))

	if len(r.ReplicaState) < int(r.Cluster.Replicas()) {
		r.SetCondition(metav1.Condition{
			Type:    v1.ConditionTypeHealthy,
			Status:  metav1.ConditionFalse,
			Reason:  v1.ConditionReasonReplicasNotReady,
			Message: fmt.Sprintf("Cluster has %d of %d replicas", len(r.ReplicaState), r.Cluster.Replicas()),
		})
	} else {
		r.SetCondition(chctrl.HealthyCondition(notReadyIDs))
	}

	r.SetCondition(chctrl.ConfigSyncCondition(nil, notUpdatedIDs, nil))
	r.evaluateVersionConditions(len(notUpdatedIDs) > 0)

	// Ready condition — keeper-specific logic.
	exists := len(r.ReplicaState)

	if len(notUpdatedIDs) == 0 && exists == int(r.Cluster.Replicas()) {
		r.Cluster.Status.CurrentRevision = r.Cluster.Status.UpdateRevision
	}

	var (
		status  metav1.ConditionStatus
		reason  v1.ConditionReason
		message string
	)

	eventType := corev1.EventTypeWarning
	eventReason := v1.EventReasonClusterNotReady
	eventAction := v1.EventActionBecameNotReady

	switch {
	case exists == 0:
		status = metav1.ConditionFalse
		reason = v1.KeeperConditionReasonNoLeader
		message = "No replicas"
	case totalReplicas == 1:
		if len(replicasByMode[ModeStandalone]) == 1 {
			status = metav1.ConditionTrue
			reason = v1.KeeperConditionReasonStandaloneReady
			eventType = corev1.EventTypeNormal
			eventReason = v1.EventReasonClusterReady
			message = "Standalone Keeper is ready"
		} else {
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonNoLeader
			message = "No replicas in standalone mode"
		}

	case len(r.Cluster.Spec.ExternalPeers) > 0:
		// Raft strict majority is totalReplicas/2 + 1, so excluding the leader quorum requires totalReplicas/2 followers.
		requiredFollowersForQuorum := totalReplicas / 2

		switch {
		case len(replicasByMode[ModeStandalone]) > 0:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonInconsistentState

			slices.Sort(replicasByMode[ModeStandalone])
			message = fmt.Sprintf("Standalone replica in cluster: %v", replicasByMode[ModeStandalone])

		case len(replicasByMode[ModeLeader]) > 1:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonInconsistentState

			slices.Sort(replicasByMode[ModeLeader])
			message = fmt.Sprintf("Multiple leaders in cluster: %v", replicasByMode[ModeLeader])

		case len(replicasByMode[ModeLeader]) == 1:
			leaderFollowers := r.ReplicaState[replicasByMode[ModeLeader][0]].Status.Followers
			if leaderFollowers < requiredFollowersForQuorum {
				status = metav1.ConditionFalse
				reason = v1.KeeperConditionReasonNotEnoughFollowers
				message = fmt.Sprintf("Not enough followers in cluster: %d/%d", leaderFollowers, requiredFollowersForQuorum)
			} else {
				status = metav1.ConditionTrue
				reason = v1.KeeperConditionReasonClusterReady
				eventType = corev1.EventTypeNormal
				eventReason = v1.EventReasonClusterReady
				eventAction = v1.EventActionBecameReady
				message = "Cluster is ready"
			}

		case len(replicasByMode[ModeFollower]) > 0:
			// The Raft leader is hosted on an external peer; local followers passing /ready confirm an active leader.
			status = metav1.ConditionTrue
			reason = v1.KeeperConditionReasonClusterReady
			eventType = corev1.EventTypeNormal
			eventReason = v1.EventReasonClusterReady
			eventAction = v1.EventActionBecameReady
			message = "Cluster is ready"

		default:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonNoLeader
			message = "No ready leader or follower in the cluster"
		}

	default:
		requiredFollowersForQuorum := exists / 2

		switch {
		case len(replicasByMode[ModeStandalone]) > 0:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonInconsistentState

			slices.Sort(replicasByMode[ModeStandalone])
			message = fmt.Sprintf("Standalone replica in cluster: %v", replicasByMode[ModeStandalone])

		case len(replicasByMode[ModeLeader]) > 1:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonInconsistentState

			slices.Sort(replicasByMode[ModeLeader])
			message = fmt.Sprintf("Multiple leaders in cluster: %v", replicasByMode[ModeLeader])

		case len(replicasByMode[ModeLeader]) == 0:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonNoLeader
			message = "No leader in the cluster"
		case len(replicasByMode[ModeFollower]) < requiredFollowersForQuorum:
			status = metav1.ConditionFalse
			reason = v1.KeeperConditionReasonNotEnoughFollowers
			message = fmt.Sprintf("Not enough followers in cluster: %d/%d", len(replicasByMode[ModeFollower]), requiredFollowersForQuorum)
		default:
			status = metav1.ConditionTrue
			reason = v1.KeeperConditionReasonClusterReady
			eventType = corev1.EventTypeNormal
			eventReason = v1.EventReasonClusterReady
			eventAction = v1.EventActionBecameReady
			message = "Cluster is ready"
		}
	}

	r.SetCondition(
		metav1.Condition{Type: v1.ConditionTypeReady, Status: status, Reason: reason, Message: message},
		chctrl.EventSpec{Type: eventType, Reason: eventReason, Action: eventAction, Message: message},
	)
}

func (r *keeperReconciler) evaluateVersionConditions(isUpdating bool) {
	versionByReplica := map[string]string{}
	observedVersion := ""

	for id, s := range r.ReplicaState {
		if s.Status.Version != "" {
			versionByReplica[strconv.FormatInt(int64(id), 10)] = s.Status.Version

			if observedVersion == "" || newerVersion(s.Status.Version, observedVersion) {
				observedVersion = s.Status.Version
			}
		}
	}

	if observedVersion == "" {
		r.SetCondition(metav1.Condition{
			Type:    v1.ConditionTypeVersionInSync,
			Status:  metav1.ConditionUnknown,
			Reason:  v1.ConditionReasonVersionPending,
			Message: "No Keeper replica has reported a version yet",
		})
		meta.RemoveStatusCondition(r.Cluster.GetStatus().GetConditions(), v1.ConditionTypeVersionUpgraded)

		return
	}

	r.Cluster.Status.Version = observedVersion

	cond, event := chctrl.GetVersionSyncCondition(observedVersion, versionByReplica, isUpdating)
	r.SetCondition(cond, event...)

	if r.Checker != nil {
		cond, event = chctrl.GetUpgradeCondition(*r.Checker, observedVersion, r.Cluster.Spec.UpgradeChannel)
		r.SetCondition(cond, event...)
	} else {
		meta.RemoveStatusCondition(r.Cluster.GetStatus().GetConditions(), v1.ConditionTypeVersionUpgraded)
	}
}

func newerVersion(a, b string) bool {
	parsedA, errA := upgrade.ParseBareVersion(a)
	parsedB, errB := upgrade.ParseBareVersion(b)

	if errA != nil || errB != nil {
		return b < a
	}

	return upgrade.CompareVersions(parsedA, parsedB) > 0
}

func (r *keeperReconciler) updateReplica(ctx context.Context, log ctrlutil.Logger, replicaID v1.KeeperReplicaID) (*ctrl.Result, error) {
	log = log.With("replica_id", replicaID)
	log.Info("updating replica")

	configMap, err := templateConfigMap(r.Cluster, replicaID)
	if err != nil {
		return nil, fmt.Errorf("template replica %q ConfigMap: %w", replicaID, err)
	}

	statefulSet, err := templateStatefulSet(r.Cluster, replicaID, r.revs.RestartConfigRevision)
	if err != nil {
		return nil, fmt.Errorf("template replica %q StatefulSet: %w", replicaID, err)
	}

	replica := r.ReplicaState[replicaID]

	result, err := r.ReconcileReplicaResources(ctx, log, chctrl.ReplicaUpdateInput{
		Revisions: r.revs,
		Existing:  replica.ReplicaState,
		Desired: chctrl.ReplicaResources{
			CFG:  configMap,
			STS:  statefulSet,
			PVCs: chctrl.DesiredPVCs(r.Cluster.Spec.DataVolumeClaimSpec, nil),
		},
	})
	if err != nil {
		return nil, fmt.Errorf("reconcile replica %q resources: %w", replicaID, err)
	}

	return result, nil
}

func (r *keeperReconciler) loadQuorumReplicas(ctx context.Context) (map[v1.KeeperReplicaID]struct{}, error) {
	configMap := corev1.ConfigMap{}

	err := r.GetClient().Get(
		ctx,
		types.NamespacedName{Namespace: r.Cluster.Namespace, Name: r.Cluster.QuorumConfigMapName()},
		&configMap,
	)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return map[v1.KeeperReplicaID]struct{}{}, nil
		}
		return nil, fmt.Errorf("get quorum configmap: %w", err)
	}

	var config struct {
		KeeperServer struct {
			RaftConfiguration struct {
				Server quorumConfig `yaml:"server"`
			} `yaml:"raft_configuration"`
		} `yaml:"keeper_server"`
	}
	if err := yaml.Unmarshal([]byte(configMap.Data[QuorumConfigFileName]), &config); err != nil {
		return nil, fmt.Errorf("unmarshal quorum config: %w", err)
	}

	replicas := map[v1.KeeperReplicaID]struct{}{}
	for _, member := range config.KeeperServer.RaftConfiguration.Server {
		id, err := strconv.ParseInt(member.ID, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("parse replica ID %q: %w", member.ID, err)
		}

		replicaID := v1.KeeperReplicaID(id)
		if r.Cluster.IsExternalPeer(replicaID) || member.Hostname != r.Cluster.HostnameByID(replicaID) {
			continue
		}

		replicas[replicaID] = struct{}{}
	}

	return replicas, nil
}

func (r *keeperReconciler) checkHorizontalScalingAllowed(_ context.Context, _ ctrlutil.Logger) error {
	var leader v1.KeeperReplicaID = -1

	activeReplicas := len(r.ReplicaState)
	totalReplicas := r.totalEnsembleSize()

	leaderMode := ModeLeader
	if totalReplicas == 1 {
		leaderMode = ModeStandalone
	}

	// Allow any scaling from 0 replicas
	if activeReplicas == 0 {
		r.HorizontalScaleAllowed = true
		r.SetCondition(metav1.Condition{
			Type:    v1.KeeperConditionTypeScaleAllowed,
			Status:  metav1.ConditionTrue,
			Reason:  v1.KeeperConditionReasonReadyToScale,
			Message: "",
		})

		return nil
	}

	scaleBlocked := func(conditionReason v1.ConditionReason, format string, formatArgs ...any) error {
		r.HorizontalScaleAllowed = false

		r.SetCondition(
			metav1.Condition{
				Type:    v1.KeeperConditionTypeScaleAllowed,
				Status:  metav1.ConditionFalse,
				Reason:  conditionReason,
				Message: fmt.Sprintf(format, formatArgs...),
			},
			chctrl.EventSpec{
				Type:    corev1.EventTypeWarning,
				Reason:  v1.EventReasonHorizontalScaleBlocked,
				Action:  v1.EventActionScaling,
				Message: fmt.Sprintf(format, formatArgs...),
			},
		)

		return nil
	}

	updatedReplicas := 0

	readyReplicas := 0
	for id, replica := range r.ReplicaState {
		if !replica.HasDiff(r.revs) {
			updatedReplicas++
		}

		if replica.Ready(totalReplicas) {
			readyReplicas++
		}

		if replica.Status.ServerState == leaderMode {
			if leader != -1 {
				return scaleBlocked(v1.KeeperConditionReasonNoQuorum,
					"Multiple leaders in the cluster: %q, %q", leader, id)
			}

			leader = id
			// Wait for deleted replicas to leave the quorum.
			if replica.Status.Followers > totalReplicas-1 {
				return scaleBlocked(v1.KeeperConditionReasonWaitingFollowers,
					"Leader has more followers than expected: %d/%d. "+
						"Obsolete replica has not left the quorum yet", replica.Status.Followers, totalReplicas-1,
				)
			} else if replica.Status.Followers < totalReplicas-1 {
				return scaleBlocked(v1.KeeperConditionReasonWaitingFollowers,
					"Leader has less followers than expected: %d/%d. "+
						"Some replicas unavailable or not joined the quorum yet",
					replica.Status.Followers, totalReplicas-1,
				)
			}
		}
	}

	if leader == -1 && len(r.Cluster.Spec.ExternalPeers) == 0 {
		return scaleBlocked(v1.KeeperConditionReasonNoQuorum, "No leader in the cluster")
	}

	if updatedReplicas != activeReplicas {
		return scaleBlocked(v1.KeeperConditionReasonReplicaHasPendingChanges,
			"Waiting for %d/%d to be updated", updatedReplicas, activeReplicas)
	}

	if readyReplicas != activeReplicas {
		return scaleBlocked(v1.KeeperConditionReasonReplicaNotReady,
			"Waiting for %d/%d to be Ready", readyReplicas, activeReplicas)
	}

	r.HorizontalScaleAllowed = true
	r.SetCondition(metav1.Condition{
		Type:    v1.KeeperConditionTypeScaleAllowed,
		Status:  metav1.ConditionTrue,
		Reason:  v1.KeeperConditionReasonReadyToScale,
		Message: "",
	})

	return nil
}
