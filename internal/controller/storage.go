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
	"slices"
	"strconv"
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
// can be fixed. It never fails the reconcile; it returns when to look again,
// and whether Kubernetes refused to expand the primary's volume.
func (r *ClusterReconciler) reconcileStorage(ctx context.Context, cluster *postgresv1alpha1.Cluster) (recheck time.Duration, primaryRefused bool) {
	size, err := storageSize(cluster)
	if err != nil {
		r.setStorageCondition(cluster, volumeState{reason: ReasonInvalidStorageSize, message: err.Error(), failed: true})
		return 0, false
	}
	var result volumeState
	var messages []string
	found := false
	// By name, like the StatefulSet controller: a PVC created by hand or
	// restored from a snapshot may lack pgop's labels. Volumes of removed
	// standbys are not looked at: they are about to be deleted.
	for ordinal := range max(1, int(desiredReplicas(cluster))) {
		pvc := &corev1.PersistentVolumeClaim{}
		name := fmt.Sprintf("%s-%s-%d", dataVolumeName, cluster.Name, ordinal)
		err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: cluster.Namespace}, pvc)
		if err != nil && !apierrors.IsNotFound(err) {
			logf.FromContext(ctx).Error(err, "Failed to get a data volume", "pvc", name)
			return storageRecheck, primaryRefused
		}
		if err != nil || pvc.DeletionTimestamp != nil {
			continue
		}
		found = true
		state := r.reconcileVolumeSize(ctx, cluster, pvc, size)
		if ordinal == 0 {
			primaryRefused = state.reason == ReasonExpansionNotAllowed || state.reason == ReasonQuotaExceeded
			// A standby holds everything the primary does: when the spec is
			// smaller than the primary's volume, it needs that size too.
			if primary := provisionedSize(pvc); primary.Cmp(size) > 0 {
				size = primary
			}
		}
		capacity := pvc.Status.Capacity[corev1.ResourceStorage]
		if state.reason == "" || (ordinal > 0 && state.reason == ReasonShrinkNotSupported && capacity.Cmp(size) >= 0) {
			// A standby's volume may be larger than needed: the primary may
			// have taken back an expansion the standby already got.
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
		return 0, false
	}
	if result.reason == "" {
		r.setStorageCondition(cluster, volumeState{message: fmt.Sprintf("Every data volume has at least %s", size.String())})
		return 0, false
	}
	result.message = strings.Join(messages, "; ")
	r.setStorageCondition(cluster, result)
	return storageRecheck, primaryRefused
}

// reconcileVolumeSize raises the storage request of one data PVC to size if it
// is lower, and reports what still keeps the volume from that size.
func (r *ClusterReconciler) reconcileVolumeSize(ctx context.Context, cluster *postgresv1alpha1.Cluster,
	pvc *corev1.PersistentVolumeClaim, size resource.Quantity) volumeState {
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capacity := pvc.Status.Capacity[corev1.ResourceStorage]

	if pvc.Status.Phase == corev1.ClaimLost {
		return volumeState{reason: ReasonVolumeLost, failed: true, message: fmt.Sprintf(
			"volume %s lost its PersistentVolume %s", pvc.Name, pvc.Spec.VolumeName)}
	}
	if size.Cmp(requested) < 0 {
		return shrinkRefused(pvc, requested, capacity, size)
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

	if msg, ok := resizeError(pvc); ok {
		return volumeState{reason: ReasonResizeFailed, failed: true, message: fmt.Sprintf(
			"the storage driver failed to expand volume %s from %s to %s: %s",
			pvc.Name, capacity.String(), size.String(), msg)}
	}
	if pvcCondition(pvc, corev1.PersistentVolumeClaimFileSystemResizePending) != nil {
		return volumeState{reason: ReasonFileSystemResizePending, message: fmt.Sprintf(
			"volume %s was expanded to %s; waiting for the node to grow its file system. If this does not finish, the storage driver may need the pod to be restarted",
			pvc.Name, size.String())}
	}
	return volumeState{reason: ReasonResizing, message: fmt.Sprintf(
		"expanding volume %s from %s to %s", pvc.Name, capacity.String(), size.String())}
}

// shrinkRefused reports a spec.storage.size below what a volume was requested
// with. An expansion that has not happened can be taken back, but only on the
// PVC itself, and the API server decides whether it may: the operator never
// lowers a request.
func shrinkRefused(pvc *corev1.PersistentVolumeClaim, requested, capacity, size resource.Quantity) volumeState {
	if capacity.IsZero() || capacity.Cmp(requested) >= 0 {
		return volumeState{reason: ReasonShrinkNotSupported, failed: true, message: fmt.Sprintf(
			"volume %s was requested with %s and cannot be reduced to %s; it is left unchanged. Set spec.storage.size to %s or more",
			pvc.Name, requested.String(), size.String(), requested.String())}
	}
	advice := fmt.Sprintf("To expand it to %s instead, also lower spec.resources.requests.storage of the PVC to %s", size.String(), size.String())
	if size.Cmp(capacity) <= 0 {
		advice = fmt.Sprintf("To take the expansion back, set spec.storage.size and then spec.resources.requests.storage of the PVC to a size slightly larger than %s", capacity.String())
	}
	state := volumeState{reason: ReasonShrinkNotSupported, failed: true, message: fmt.Sprintf(
		"volume %s has %s and its expansion to %s has not finished. %s",
		pvc.Name, capacity.String(), requested.String(), advice)}
	if msg, ok := resizeError(pvc); ok {
		state.reason = ReasonResizeFailed
		state.message += ". The storage driver reported: " + msg
	}
	return state
}

// pvcCondition returns the condition of that type if it is True.
func pvcCondition(pvc *corev1.PersistentVolumeClaim, t corev1.PersistentVolumeClaimConditionType) *corev1.PersistentVolumeClaimCondition {
	for i, cond := range pvc.Status.Conditions {
		if cond.Type == t && cond.Status == corev1.ConditionTrue {
			return &pvc.Status.Conditions[i]
		}
	}
	return nil
}

// resizeError returns the error the storage driver reported for an expansion.
// Older CSI resizers only record events, which are not looked at.
func resizeError(pvc *corev1.PersistentVolumeClaim) (string, bool) {
	for _, t := range []corev1.PersistentVolumeClaimConditionType{
		corev1.PersistentVolumeClaimControllerResizeError, corev1.PersistentVolumeClaimNodeResizeError,
	} {
		if cond := pvcCondition(pvc, t); cond != nil {
			return cond.Message, true
		}
	}
	return "", false
}

// provisionedSize is the size a volume was requested with, or its capacity
// while an expansion has not finished.
func provisionedSize(pvc *corev1.PersistentVolumeClaim) resource.Quantity {
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	if capacity, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok && capacity.Cmp(requested) < 0 {
		return capacity
	}
	return requested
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
	if r.Recorder != nil {
		switch {
		// Not compared by message: quota and driver messages vary per attempt.
		case state.failed && (prev == nil || prev.Reason != cond.Reason || prev.ObservedGeneration != cond.ObservedGeneration):
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, cond.Reason, "ExpandVolume", "%s", cond.Message)
		case state.reason == "" && prev != nil && prev.Status != metav1.ConditionTrue && prev.Reason != ReasonVolumePending:
			r.Recorder.Eventf(cluster, nil, corev1.EventTypeNormal, cond.Reason, "ExpandVolume", "%s", cond.Message)
		}
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, cond)
}

// withActualStorageSize returns the Cluster with spec.storage.size replaced by
// the size the primary's volume really has when they differ. Server settings
// derived from it (max_slot_wal_keep_size, the archive queue) bound the WAL
// that may pile up on that volume: a size that was refused, is invalid or has
// not been reached must neither raise nor cut them. growing: an expansion has
// not been reached yet (see keepWALLimits).
func (r *ClusterReconciler) withActualStorageSize(ctx context.Context, cluster *postgresv1alpha1.Cluster) (sized *postgresv1alpha1.Cluster, growing bool, err error) {
	pvc := &corev1.PersistentVolumeClaim{}
	err = r.Get(ctx, types.NamespacedName{Name: dataPVCName(cluster), Namespace: cluster.Namespace}, pvc)
	if apierrors.IsNotFound(err) {
		return cluster, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	requested := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capacity, bound := pvc.Status.Capacity[corev1.ResourceStorage]
	size, err := storageSize(cluster)
	refused := err != nil || size.Cmp(requested) < 0
	growing = !refused && bound && capacity.Cmp(size) < 0
	if !refused && !growing {
		return cluster, false, nil
	}
	actual := provisionedSize(pvc)
	if growing {
		actual = capacity
	}
	sized = cluster.DeepCopy()
	sized.Spec.Storage.Size = actual.String()
	return sized, growing, nil
}

const (
	maxSlotWALKeepSizeArg  = "max_slot_wal_keep_size="
	envArchivePushQueueMax = "PGBACKREST_ARCHIVE_PUSH_QUEUE_MAX"
)

// keepWALLimits keeps the WAL limits of the running containers while the
// volume grows, so the pods restart once, when it has the new size, and a
// limit that was already derived from the larger size (raised before the
// operator could expand volumes) is not cut for the time in between, which
// could cost a standby its slot or drop WAL. Only when Kubernetes refused to
// expand the primary's volume are limits too large for it lowered after all;
// any other error may be temporary.
func keepWALLimits(refused bool, backup *postgresv1alpha1.Backup, existing, desired []corev1.Container) {
	keep := func(current, wanted string) string {
		c, err := strconv.ParseInt(current, 10, 64)
		if err != nil {
			return wanted
		}
		if w, err := strconv.ParseInt(wanted, 10, 64); refused && err == nil && w < c {
			return wanted
		}
		return current
	}
	explicitQueue := backup != nil && backup.Spec.Physical != nil && backup.Spec.Physical.ArchivePushQueueMax != nil
	for i := range desired {
		d := &desired[i]
		at := slices.IndexFunc(existing, func(c corev1.Container) bool { return c.Name == d.Name })
		if at < 0 {
			continue
		}
		slot := func(a string) bool { return strings.HasPrefix(a, maxSlotWALKeepSizeArg) }
		if w, c := slices.IndexFunc(d.Args, slot), slices.IndexFunc(existing[at].Args, slot); w >= 0 && c >= 0 {
			value := func(a string) string { return strings.TrimSuffix(strings.TrimPrefix(a, maxSlotWALKeepSizeArg), "MB") }
			d.Args[w] = maxSlotWALKeepSizeArg + keep(value(existing[at].Args[c]), value(d.Args[w])) + "MB"
		}
		queue := func(e corev1.EnvVar) bool { return e.Name == envArchivePushQueueMax }
		if w, c := slices.IndexFunc(d.Env, queue), slices.IndexFunc(existing[at].Env, queue); w >= 0 && c >= 0 && !explicitQueue {
			d.Env[w].Value = keep(existing[at].Env[c].Value, d.Env[w].Value)
		}
	}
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
