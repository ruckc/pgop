/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// storageRecheck is how often a volume that has not reached the wanted size is
// looked at again. Changes to the PVC itself are watched; this covers what is
// not (a raised quota, a changed StorageClass).
const storageRecheck = time.Minute

// storageSize is spec.storage.size, or the default.
func storageSize(cluster *postgresv1alpha1.Cluster) (resource.Quantity, error) {
	size := cmp.Or(cluster.Spec.Storage.Size, defaultStorageSize)
	q, err := resource.ParseQuantity(size)
	if err != nil {
		return q, fmt.Errorf("spec.storage.size %q is not a valid quantity: %w", size, err)
	}
	return q, nil
}

// volumeState is why a data volume does not have the wanted size (an empty
// reason: it does).
type volumeState struct {
	reason, message string
	// failed: the size cannot be reached without someone's help.
	failed bool
}

// reconcileStorage grows the data volumes of an existing Cluster to
// spec.storage.size and reports the result in the StorageSizeApplied
// condition. It only ever raises the storage request of existing PVCs: it
// never deletes or recreates a PVC or the StatefulSet, whose
// volumeClaimTemplates are immutable and keep the size the Cluster was created
// with (the volume of a standby added later is created at that size and then
// grown here). It does not depend on the Cluster being ready, so a full disk
// can be fixed. It never fails the reconcile; it returns when to look again.
func (r *ClusterReconciler) reconcileStorage(ctx context.Context, cluster *postgresv1alpha1.Cluster) time.Duration {
	size, err := storageSize(cluster)
	if err != nil {
		r.setStorageCondition(cluster, volumeState{reason: ReasonInvalidStorageSize, message: err.Error(), failed: true})
		return 0
	}
	pvcs := &corev1.PersistentVolumeClaimList{}
	if err := r.List(ctx, pvcs, client.InNamespace(cluster.Namespace), client.MatchingLabels{
		LabelAppName:     AppNamePostgresql,
		LabelAppInstance: cluster.Name,
	}); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list the data volumes")
		return storageRecheck
	}

	var result volumeState
	var messages []string
	found := false
	for i := range pvcs.Items {
		pvc := &pvcs.Items[i]
		ordinal, ok := pvcOrdinal(cluster, pvc.Name)
		// Volumes of removed standbys are about to be deleted.
		if !ok || pvc.DeletionTimestamp != nil || (ordinal > 0 && ordinal >= int(desiredReplicas(cluster))) {
			continue
		}
		found = true
		state := r.reconcileVolumeSize(ctx, cluster, pvc, size)
		if state.reason == "" {
			continue
		}
		messages = append(messages, state.message)
		// A failure outranks progress; otherwise the first one counts.
		if result.reason == "" || (state.failed && !result.failed) {
			result = state
		}
	}
	if !found {
		// Not created yet.
		meta.RemoveStatusCondition(&cluster.Status.Conditions, ConditionTypeStorageSizeApplied)
		return 0
	}
	if result.reason == "" {
		r.setStorageCondition(cluster, volumeState{message: fmt.Sprintf("Every data volume has at least %s", size.String())})
		return 0
	}
	result.message = strings.Join(messages, "; ")
	r.setStorageCondition(cluster, result)
	return storageRecheck
}

// reconcileVolumeSize raises the storage request of one data PVC to size if it
// is lower, and reports what still keeps the volume from that size.
func (r *ClusterReconciler) reconcileVolumeSize(ctx context.Context, cluster *postgresv1alpha1.Cluster,
	pvc *corev1.PersistentVolumeClaim, size resource.Quantity) volumeState {
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]

	if size.Cmp(requested) < 0 {
		return volumeState{reason: ReasonShrinkNotSupported, failed: true, message: fmt.Sprintf(
			"volume %s was requested with %s and cannot be reduced to %s; it is left unchanged. Set spec.storage.size to %s or more",
			pvc.Name, requested.String(), size.String(), requested.String())}
	}
	if pvc.Status.Phase != corev1.ClaimBound {
		// Kubernetes only expands bound volumes.
		return volumeState{reason: ReasonVolumePending, message: fmt.Sprintf("volume %s is not bound yet", pvc.Name)}
	}
	if capacity.Cmp(size) >= 0 {
		return volumeState{}
	}
	if requested.Cmp(size) < 0 {
		return r.expandVolume(ctx, cluster, pvc, requested, size)
	}

	for _, cond := range pvc.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case corev1.PersistentVolumeClaimControllerResizeError, corev1.PersistentVolumeClaimNodeResizeError:
			return volumeState{reason: ReasonResizeFailed, failed: true, message: fmt.Sprintf(
				"the storage driver failed to expand volume %s from %s to %s: %s",
				pvc.Name, capacity.String(), size.String(), cond.Message)}
		case corev1.PersistentVolumeClaimFileSystemResizePending:
			return volumeState{reason: ReasonFileSystemResizePending, message: fmt.Sprintf(
				"volume %s was expanded to %s; waiting for the node to grow its file system. If this does not finish, the storage driver may need the pod to be restarted",
				pvc.Name, size.String())}
		}
	}
	return volumeState{reason: ReasonResizing, message: fmt.Sprintf(
		"expanding volume %s from %s to %s", pvc.Name, capacity.String(), size.String())}
}

// expandVolume raises the storage request of a bound PVC. The API server
// itself refuses it when the StorageClass does not allow expansion or a quota
// would be exceeded, so the operator needs no access to either.
func (r *ClusterReconciler) expandVolume(ctx context.Context, cluster *postgresv1alpha1.Cluster,
	pvc *corev1.PersistentVolumeClaim, from, to resource.Quantity) volumeState {
	patched := pvc.DeepCopy()
	patched.Spec.Resources.Requests[corev1.ResourceStorage] = to
	// With the optimistic lock a request someone raised further in the
	// meantime is never lowered.
	err := r.Patch(ctx, patched, client.MergeFromWithOptions(pvc, client.MergeFromWithOptimisticLock{}))
	switch {
	case err == nil:
		logf.FromContext(ctx).Info("Expanding a data volume", "pvc", pvc.Name, "from", from.String(), "to", to.String())
		if r.Recorder != nil {
			r.Recorder.Eventf(cluster, pvc, corev1.EventTypeNormal, ReasonResizing, "ExpandVolume",
				"Expanding volume %s from %s to %s", pvc.Name, from.String(), to.String())
		}
	case apierrors.IsConflict(err) || apierrors.IsNotFound(err):
		// Changed since the cached read: the change triggers a reconcile.
	default:
		logf.FromContext(ctx).Error(err, "Failed to expand a data volume", "pvc", pvc.Name, "to", to.String())
		reason := ReasonResizeFailed
		if apierrors.IsForbidden(err) {
			reason = ReasonExpansionNotAllowed
			if strings.Contains(err.Error(), "exceeded quota") {
				reason = ReasonQuotaExceeded
			}
		}
		return volumeState{reason: reason, failed: true, message: fmt.Sprintf(
			"volume %s stays at %s, Kubernetes refused to expand it to %s: %v", pvc.Name, from.String(), to.String(), err)}
	}
	return volumeState{reason: ReasonResizing, message: fmt.Sprintf(
		"expanding volume %s from %s to %s", pvc.Name, from.String(), to.String())}
}

// setStorageCondition sets the StorageSizeApplied condition (True without a
// reason), with a Warning event when a new failure appears and a Normal one
// when an expansion finished.
func (r *ClusterReconciler) setStorageCondition(cluster *postgresv1alpha1.Cluster, state volumeState) {
	cond := metav1.Condition{
		Type:               ConditionTypeStorageSizeApplied,
		Status:             metav1.ConditionFalse,
		ObservedGeneration: cluster.Generation,
		Reason:             state.reason,
		Message:            state.message,
	}
	if state.reason == "" {
		cond.Status = metav1.ConditionTrue
		cond.Reason = ReasonStorageSizeApplied
	}
	prev := meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypeStorageSizeApplied)
	prevReason := ""
	if prev != nil {
		prevReason = prev.Reason
	}
	if r.Recorder != nil && prevReason != cond.Reason {
		switch {
		case state.failed:
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, cond.Reason, "ExpandVolume", "%s", cond.Message)
		case state.reason == "" && prev != nil && prevReason != ReasonVolumePending:
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, cond.Reason, "ExpandVolume", "%s", cond.Message)
		}
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, cond)
}

// withActualStorageSize returns the Cluster with spec.storage.size limited to
// the capacity the primary's volume has now. Server settings derived from the
// volume size (max_slot_wal_keep_size, the archive queue) bound the WAL that
// may pile up on that volume, so they follow a larger size only once the
// volume really has it: a refused expansion must not let WAL fill the disk.
func (r *ClusterReconciler) withActualStorageSize(ctx context.Context, cluster *postgresv1alpha1.Cluster) (*postgresv1alpha1.Cluster, error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err := r.Get(ctx, types.NamespacedName{Name: dataPVCName(cluster), Namespace: cluster.Namespace}, pvc)
	if apierrors.IsNotFound(err) {
		return cluster, nil
	}
	if err != nil {
		return nil, err
	}
	capacity, ok := pvc.Status.Capacity[corev1.ResourceStorage]
	size, err := storageSize(cluster)
	if !ok || err != nil || capacity.Cmp(size) >= 0 {
		return cluster, nil
	}
	limited := cluster.DeepCopy()
	limited.Spec.Storage.Size = capacity.String()
	return limited, nil
}

// clustersForDataPVC maps a data PVC to its Cluster, so a resize that
// progresses (or a standby volume that is bound) is picked up right away. The
// StatefulSet controller labels PVCs with the StatefulSet's selector.
func clustersForDataPVC(_ context.Context, obj client.Object) []reconcile.Request {
	labels := obj.GetLabels()
	if labels[LabelAppName] != AppNamePostgresql || labels[LabelAppInstance] == "" ||
		!strings.HasPrefix(obj.GetName(), dataVolumeName+"-"+labels[LabelAppInstance]+"-") {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: obj.GetNamespace(),
		Name:      labels[LabelAppInstance],
	}}}
}
