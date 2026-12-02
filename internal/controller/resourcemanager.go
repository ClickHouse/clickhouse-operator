package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/blang/semver/v4"
	gcmp "github.com/google/go-cmp/cmp"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrlruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1 "github.com/ClickHouse/clickhouse-operator/api/v1alpha1"
	util "github.com/ClickHouse/clickhouse-operator/internal/controllerutil"
)

// Controller provides access to shared Kubernetes dependencies.
type Controller interface {
	GetClient() client.Client
	// GetAPIReader returns a reader that bypasses the label-filtered cache.
	GetAPIReader() client.Reader
	GetScheme() *runtime.Scheme
	GetRecorder() events.EventRecorder
}

type clusterOwner interface {
	client.Object
	SpecificName() string
	SpecificResourceName(suffix string) string
}

// ResourceManager provides Kubernetes resource modification helpers.
type ResourceManager struct {
	ctrl  Controller
	owner clusterOwner
}

// NewResourceManager creates a new ResourceManager instance.
func NewResourceManager(ctrl Controller, owner clusterOwner) ResourceManager {
	return ResourceManager{
		ctrl:  ctrl,
		owner: owner,
	}
}

// ReconcileResource reconciles a Kubernetes resource by comparing spec hashes.
func (rm *ResourceManager) ReconcileResource(
	ctx context.Context,
	log util.Logger,
	resource client.Object,
	specFields []string,
	action v1.EventAction,
) (bool, error) {
	kind := resource.GetObjectKind().GroupVersionKind().Kind
	log = log.With("kind", kind, "resource", resource.GetName())

	if err := ctrlruntime.SetControllerReference(rm.owner, resource, rm.ctrl.GetScheme()); err != nil {
		return false, fmt.Errorf("set %s/%s Ctrl reference: %w", kind, resource.GetName(), err)
	}

	if len(specFields) == 0 {
		return false, fmt.Errorf("%s specFields is empty", kind)
	}

	resourceHash, err := util.DeepHashResource(resource, specFields)
	if err != nil {
		return false, fmt.Errorf("deep hash %s/%s: %w", kind, resource.GetName(), err)
	}

	util.AddSpecHashToObject(resource, resourceHash)

	foundResource := resource.DeepCopyObject().(client.Object) //nolint:forcetypeassert // safe cast

	key := types.NamespacedName{Namespace: resource.GetNamespace(), Name: resource.GetName()}

	// The cache only holds objects carrying the operator's selector labels. An object created without
	// them (e.g. by an older operator version) is invisible to it, so confirm with the API before creating.
	uncached := false

	err = rm.ctrl.GetClient().Get(ctx, key, foundResource)
	if k8serrors.IsNotFound(err) {
		uncached = true
		err = rm.ctrl.GetAPIReader().Get(ctx, key, foundResource)
	}

	if err != nil {
		if !k8serrors.IsNotFound(err) {
			return false, fmt.Errorf("get %s/%s: %w", kind, resource.GetName(), err)
		}

		log.Info("resource not found, creating")

		return true, rm.Create(ctx, resource, action)
	}

	if util.GetSpecHashFromObject(foundResource) == resourceHash {
		if !uncached || hasLabels(foundResource, resource.GetLabels()) {
			log.Debug("resource is up to date")
			return false, nil
		}

		// Spec is current; only add the missing labels so the object becomes visible to the cache.
		log.Info("resource is missing labels, relabeling")
		foundResource.SetLabels(util.MergeMaps(foundResource.GetLabels(), resource.GetLabels()))

		return false, rm.Update(ctx, foundResource, action)
	}

	log.Debug("resource changed, diff: " + gcmp.Diff(foundResource, resource, diffFilter(specFields)))

	foundResource.SetAnnotations(util.MergeMaps(foundResource.GetAnnotations(), resource.GetAnnotations()))
	foundResource.SetLabels(util.MergeMaps(foundResource.GetLabels(), resource.GetLabels()))

	for _, fieldName := range specFields {
		field := reflect.ValueOf(foundResource).Elem().FieldByName(fieldName)
		if !field.IsValid() || !field.CanSet() {
			panic("invalid data field  " + fieldName)
		}

		field.Set(reflect.ValueOf(resource).Elem().FieldByName(fieldName))
	}

	return true, rm.Update(ctx, foundResource, action)
}

func hasLabels(obj client.Object, want map[string]string) bool {
	have := obj.GetLabels()
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}

	return true
}

// ReconcileService reconciles a Kubernetes Service resource.
func (rm *ResourceManager) ReconcileService(
	ctx context.Context,
	log util.Logger,
	service *corev1.Service,
	action v1.EventAction,
) (bool, error) {
	return rm.ReconcileResource(ctx, log, service, []string{"Spec"}, action)
}

// ReconcilePodDisruptionBudget reconciles a Kubernetes PodDisruptionBudget resource.
func (rm *ResourceManager) ReconcilePodDisruptionBudget(
	ctx context.Context,
	log util.Logger,
	pdb *policyv1.PodDisruptionBudget,
	action v1.EventAction,
) (bool, error) {
	return rm.ReconcileResource(ctx, log, pdb, []string{"Spec"}, action)
}

// ReconcileConfigMap reconciles a Kubernetes ConfigMap resource.
func (rm *ResourceManager) ReconcileConfigMap(
	ctx context.Context,
	log util.Logger,
	configMap *corev1.ConfigMap,
	action v1.EventAction,
) (bool, error) {
	return rm.ReconcileResource(ctx, log, configMap, []string{"Data", "BinaryData"}, action)
}

// Create creates the given Kubernetes resource and emits events on failure.
func (rm *ResourceManager) Create(ctx context.Context, resource client.Object, action v1.EventAction) error {
	kind := resource.GetObjectKind().GroupVersionKind().Kind

	if err := rm.ctrl.GetClient().Create(ctx, resource); err != nil {
		if util.ShouldEmitEvent(err) {
			rm.ctrl.GetRecorder().Eventf(rm.owner, resource, corev1.EventTypeWarning, v1.EventReasonFailedCreate, action,
				"Create %s %s failed: %s", kind, resource.GetName(), err.Error())
		}

		return fmt.Errorf("create %s/%s: %w", kind, resource.GetName(), err)
	}

	return nil
}

// Update updates the given Kubernetes resource and emits events on failure.
func (rm *ResourceManager) Update(ctx context.Context, resource client.Object, action v1.EventAction) error {
	kind := resource.GetObjectKind().GroupVersionKind().Kind
	fetched := resource.DeepCopyObject().(client.Object) //nolint:forcetypeassert
	first := true

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if !first {
			// Read from the API: the cache may be stale on conflict, and objects found through the
			// ReconcileResource fallback (missing the cache's selector labels) aren't in it at all.
			if err := rm.ctrl.GetAPIReader().Get(ctx, client.ObjectKeyFromObject(fetched), fetched); err != nil {
				return fmt.Errorf("get %s/%s: %w", kind, resource.GetName(), err)
			}

			resource.SetResourceVersion(fetched.GetResourceVersion())
		}

		first = false

		return rm.ctrl.GetClient().Update(ctx, resource)
	})
	if err != nil {
		if util.ShouldEmitEvent(err) {
			rm.ctrl.GetRecorder().Eventf(rm.owner, resource, corev1.EventTypeWarning, v1.EventReasonFailedUpdate, action,
				"Update %s %s failed: %s", kind, resource.GetName(), err.Error())
		}

		return fmt.Errorf("update %s/%s: %w", kind, resource.GetName(), err)
	}

	return nil
}

// Delete deletes the given Kubernetes resource and emits events on failure.
func (rm *ResourceManager) Delete(ctx context.Context, resource client.Object, action v1.EventAction, opts ...client.DeleteOption) error {
	kind := resource.GetObjectKind().GroupVersionKind().Kind

	if err := rm.ctrl.GetClient().Delete(ctx, resource, opts...); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}

		if util.ShouldEmitEvent(err) {
			rm.ctrl.GetRecorder().Eventf(rm.owner, resource, corev1.EventTypeWarning, v1.EventReasonFailedDelete, action,
				"Delete %s %s failed: %s", kind, resource.GetName(), err.Error())
		}

		return fmt.Errorf("delete %s/%s: %w", kind, resource.GetName(), err)
	}

	return nil
}

// UpdatePodCondition patches a condition in the Pod status.
func (rm *ResourceManager) UpdatePodCondition(ctx context.Context, pod *corev1.Pod, cond corev1.PodCondition) error {
	cli := rm.ctrl.GetClient()
	key := client.ObjectKeyFromObject(pod)
	uid := pod.GetUID()
	first := true

	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		if !first {
			if err := cli.Get(ctx, key, pod); err != nil {
				if k8serrors.IsNotFound(err) {
					return nil
				}

				return fmt.Errorf("get pod %q: %w", key, err)
			}

			// Pod is changed or terminating, canceling
			if uid != pod.UID || !pod.DeletionTimestamp.IsZero() {
				return nil
			}
		}

		before := pod.DeepCopy()
		first = false
		found := false

		for i := range pod.Status.Conditions {
			if pod.Status.Conditions[i].Type != cond.Type {
				continue
			}

			if pod.Status.Conditions[i].Status == cond.Status {
				return nil
			}

			pod.Status.Conditions[i] = cond
			found = true

			break
		}

		if !found {
			pod.Status.Conditions = append(pod.Status.Conditions, cond)
		}

		return cli.Status().Patch(ctx, pod, client.StrategicMergeFrom(before, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return fmt.Errorf("update pod %q condition: %w", key, err)
	}

	return nil
}

// ReplicaUpdateInput contains the parameters needed to reconcile a StatefulSet for a replica.
type ReplicaUpdateInput struct {
	Revisions RevisionState
	Existing  ReplicaState
	Desired   ReplicaResources
}

// ReconcileReplicaResources reconciles a replica's ConfigMap, StatefulSet and PVC.
// Handling Pod restarts on config changes.
func (rm *ResourceManager) ReconcileReplicaResources(
	ctx context.Context,
	log util.Logger,
	input ReplicaUpdateInput,
) (*ctrlruntime.Result, error) {
	util.AddObjectConfigHash(input.Desired.CFG, input.Revisions.ConfigurationRevision)
	util.AddHashWithKeyToAnnotations(input.Desired.CFG, util.AnnotationReloadableConfigHash, input.Revisions.ReloadConfigRevision)

	configChanged, err := rm.ReconcileConfigMap(ctx, log, input.Desired.CFG, v1.EventActionReconciling)
	if err != nil {
		return nil, fmt.Errorf("update replica ConfigMap: %w", err)
	}

	// PVC update failures are non-fatal: the next reconciliation will detect the mismatch
	// via HasDiff and retry. This avoids blocking the STS update on transient PVC conflicts.
	for name, revision := range input.Revisions.PVCRevisions {
		if err := rm.updatePVC(ctx, log, input.Existing.PVCs[name], input.Desired.PVCs[name], revision); err != nil {
			log.Warn("failed to update replica PVC", "disk", name, "error", err)
		}
	}

	statefulSet := input.Desired.STS

	if err = ctrlruntime.SetControllerReference(rm.owner, statefulSet, rm.ctrl.GetScheme()); err != nil {
		return nil, fmt.Errorf("set replica StatefulSet controller reference: %w", err)
	}

	if input.Existing.STS == nil {
		log.Info("replica StatefulSet not found, creating", "statefulset", statefulSet.Name)
		util.AddSpecHashToObject(statefulSet, input.Revisions.StatefulSetRevision)

		for i := range statefulSet.Spec.VolumeClaimTemplates {
			vct := &statefulSet.Spec.VolumeClaimTemplates[i]
			if revision, ok := input.Revisions.PVCRevisions[vct.Name]; ok {
				vct.Labels = util.MergeMaps(vct.Labels, util.DiskLabel(vct.Name))
				util.AddSpecHashToObject(vct, revision)
			}
		}

		if err := rm.Create(ctx, statefulSet, v1.EventActionReconciling); err != nil {
			return nil, fmt.Errorf("create replica: %w", err)
		}

		return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
	}

	statefulSet.Spec.VolumeClaimTemplates = input.Existing.STS.Spec.VolumeClaimTemplates

	{
		desiredVer, err := semver.Parse(input.Desired.STS.Annotations[util.AnnotationStatefulSetVersion])
		if err != nil {
			return nil, fmt.Errorf("unexpected desired STS version: %w", err)
		}

		existingVer, err := semver.Parse(input.Existing.STS.Annotations[util.AnnotationStatefulSetVersion])
		if err != nil || desiredVer.GT(existingVer) {
			log.Warn("removing StatefulSet because of a breaking change",
				"found_version", input.Existing.STS.Annotations[util.AnnotationStatefulSetVersion],
				"expected_version", input.Desired.STS.Annotations[util.AnnotationStatefulSetVersion],
			)

			if err := rm.Delete(ctx, input.Existing.STS, v1.EventActionReconciling); err != nil {
				return nil, fmt.Errorf("recreate replica: %w", err)
			}

			return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
		}
	}

	if util.GetSpecHashFromObject(input.Existing.STS) == input.Revisions.StatefulSetRevision {
		log.Debug("StatefulSet is up to date", "statefulset", statefulSet.Name)

		if configChanged {
			return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
		}

		// Delete stuck pod if in error state so the StatefulSet controller can recreate it.
		if input.Existing.StartupError != nil {
			pod := input.Existing.Pod
			if pod == nil {
				return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
			}

			if pod.Labels[appsv1.ControllerRevisionHashLabelKey] != input.Existing.STS.Status.UpdateRevision {
				log.Info("deleting pod stuck in error state", "pod", pod.Name)

				if err = rm.Delete(ctx, pod, v1.EventActionReconciling, client.Preconditions{UID: &pod.UID}); err != nil {
					log.Warn("failed to delete stuck pod", "pod", pod.Name, "error", err)
				}

				return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
			}
		}

		return nil, nil
	}

	log.Info("updating replica StatefulSet", "statefulset", statefulSet.Name)

	updatedSTS := input.Existing.STS.DeepCopy()
	updatedSTS.Spec = statefulSet.Spec
	updatedSTS.Annotations = util.MergeMaps(updatedSTS.Annotations, statefulSet.Annotations)
	updatedSTS.Labels = util.MergeMaps(updatedSTS.Labels, statefulSet.Labels)
	util.AddSpecHashToObject(updatedSTS, input.Revisions.StatefulSetRevision)
	log.Debug("replica StatefulSet diff", "diff", gcmp.Diff(input.Existing.STS, updatedSTS))

	if err = rm.Update(ctx, updatedSTS, v1.EventActionReconciling); err != nil {
		return nil, fmt.Errorf("update replica: %w", err)
	}

	return &ctrlruntime.Result{RequeueAfter: RequeueProbePoll}, nil
}

func diffFilter(specFields []string) gcmp.Option {
	return gcmp.FilterPath(func(path gcmp.Path) bool {
		inMeta := false
		for _, s := range path {
			if f, ok := s.(gcmp.StructField); ok {
				switch {
				case inMeta:
					return !slices.Contains([]string{"Labels", "Annotations"}, f.Name())
				case f.Name() == "ObjectMeta":
					inMeta = true
				default:
					return !slices.Contains(specFields, f.Name())
				}
			}
		}

		return false
	}, gcmp.Ignore())
}

// ListReplicaOption configures ListReplicaResources.
type ListReplicaOption func(*listReplicaOptions)

type listReplicaOptions struct {
	includeTerminating bool
}

// IncludeTerminating makes ListReplicaResources keep the resources that are being deleted.
func IncludeTerminating() ListReplicaOption {
	return func(o *listReplicaOptions) {
		o.includeTerminating = true
	}
}

// ListReplicaResources lists the resources for replicas and maps them to replica IDs using the provided labelToID function.
// Resources without replica labels are skipped silently, resources with invalid replica labels are skipped with a warning.
// Resources that are being deleted are skipped unless IncludeTerminating is passed.
func (rm *ResourceManager) ListReplicaResources[
	ID comparable,
	Res client.Object,
	RList client.ObjectList,
](ctx context.Context, log util.Logger, labelToID func(map[string]string) (ID, error), opts ...ListReplicaOption) (map[ID]Res, error) {
	var options listReplicaOptions
	for _, opt := range opts {
		opt(&options)
	}

	list, ok := reflect.TypeAssert[RList](reflect.New(reflect.TypeFor[RList]().Elem()))
	if !ok {
		return nil, fmt.Errorf("ListReplicaResources: unsupported RList type %T", list)
	}

	if err := rm.ctrl.GetClient().List(ctx, list, util.AppRequirements(rm.owner.GetNamespace(), rm.owner.SpecificName())); err != nil {
		return nil, fmt.Errorf("list resources: %w", err)
	}

	result := map[ID]Res{}

	items := reflect.ValueOf(list).Elem().FieldByName("Items")
	log = log.With("kind", items.Type().Elem().Name())

	for i := range items.Len() {
		item, ok := reflect.TypeAssert[Res](items.Index(i).Addr())
		if !ok {
			return nil, fmt.Errorf("not compatible list item type: %s", items.Index(i).Addr().Type().Name())
		}

		if !options.includeTerminating && !item.GetDeletionTimestamp().IsZero() {
			continue
		}

		id, err := labelToID(item.GetLabels())
		if errors.Is(err, v1.ErrNotReplicaResource) {
			continue
		}

		if err != nil {
			log.Warn("skipping resource with invalid replica labels", "resource", item.GetName(), "error", err)
			continue
		}

		if existing, ok := result[id]; ok {
			log.Warn("multiple resources for single replica", "replica_id", id, "resources", []string{existing.GetName(), item.GetName()})
		}

		result[id] = item
	}

	return result, nil
}

// PodConditionTrue reports whether the Pod condition is true.
func PodConditionTrue(pod *corev1.Pod, conditionType corev1.PodConditionType) bool {
	if pod == nil {
		return false
	}

	for _, c := range pod.Status.Conditions {
		if c.Type == conditionType {
			return c.Status == corev1.ConditionTrue
		}
	}

	return false
}

// ContainerRunning reports whether the named container is currently running, regardless of readiness.
func ContainerRunning(pod *corev1.Pod, name string) bool {
	if pod == nil {
		return false
	}

	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == name {
			return status.State.Running != nil
		}
	}

	return false
}
