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
	"context"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// resolveDataLayout sets status.dataLayout: where PGDATA is on the volume of
// a PG <= 17 Cluster. The data decides, never the operator version:
//   - with a StatefulSet, the PGDATA its pods use (Clusters created before
//     the subdirectory layout keep PGDATA at the volume's root);
//   - before the StatefulSet exists, a retained primary volume keeps the
//     layout recorded on it (AnnotationDataLayout; none: the volume's root),
//     and a new volume gets the subdirectory layout, which needs no root
//     container.
//
// status.dataLayout is what the backup and restore Jobs read
// (resolvePostgresLayout).
func (r *ClusterReconciler) resolveDataLayout(ctx context.Context, cluster *postgresv1alpha1.Cluster, sts *appsv1.StatefulSet) error {
	major, err := resolvePostgresMajor(cluster)
	if err != nil || major >= 18 {
		// The layout error is reported by reconcileStatefulSet.
		cluster.Status.DataLayout = ""
		return nil
	}
	subdirectory := false
	if sts != nil {
		subdirectory = templatePGDATA(sts) == subdirectoryPGDATA
	} else {
		pvc := &corev1.PersistentVolumeClaim{}
		err := r.Get(ctx, types.NamespacedName{Name: dataPVCName(cluster), Namespace: cluster.Namespace}, pvc)
		switch {
		case apierrors.IsNotFound(err):
			subdirectory = true
		case err != nil:
			return err
		default:
			subdirectory = pvc.Annotations[AnnotationDataLayout] == postgresv1alpha1.DataLayoutSubdirectory
		}
	}
	cluster.Status.DataLayout = ""
	if subdirectory {
		cluster.Status.DataLayout = postgresv1alpha1.DataLayoutSubdirectory
	}
	return nil
}

// statefulSetAndLayout returns the Cluster's StatefulSet (nil when it does
// not exist) and resolves status.dataLayout from it.
func (r *ClusterReconciler) statefulSetAndLayout(ctx context.Context, cluster *postgresv1alpha1.Cluster) (*appsv1.StatefulSet, error) {
	sts, err := r.getStatefulSet(ctx, cluster)
	if err != nil {
		return nil, err
	}
	return sts, r.resolveDataLayout(ctx, cluster, sts)
}

// templatePGDATA is the PGDATA of a StatefulSet's postgresql container.
func templatePGDATA(sts *appsv1.StatefulSet) string {
	for _, c := range sts.Spec.Template.Spec.Containers {
		if c.Name != AppNamePostgresql {
			continue
		}
		for _, e := range c.Env {
			if e.Name == envPGData {
				return e.Value
			}
		}
	}
	return ""
}

// dataVolumeAnnotations are the annotations of the StatefulSet's
// volumeClaimTemplate, which the StatefulSet controller copies to each new
// PVC.
func dataVolumeAnnotations(cluster *postgresv1alpha1.Cluster) map[string]string {
	if cluster.Status.DataLayout != postgresv1alpha1.DataLayoutSubdirectory {
		return nil
	}
	return map[string]string{AnnotationDataLayout: postgresv1alpha1.DataLayoutSubdirectory}
}

// checkMajorMatchesImage refuses a new Cluster whose spec.postgresMajorVersion
// contradicts the major version in the image tag: the pods would run the
// image's version with the data layout of the other one.
func checkMajorMatchesImage(cluster *postgresv1alpha1.Cluster) error {
	if cluster.Spec.PostgresMajorVersion == nil {
		return nil
	}
	image := cluster.Spec.Image
	if image == "" {
		image = DefaultPostgresImage
	}
	if tag := parsePostgresMajor(image); tag != 0 && tag != int(*cluster.Spec.PostgresMajorVersion) {
		return fmt.Errorf("spec.postgresMajorVersion is %d but image %q is PostgreSQL %d; set spec.image to a PostgreSQL %d image, or remove spec.postgresMajorVersion",
			*cluster.Spec.PostgresMajorVersion, image, tag, *cluster.Spec.PostgresMajorVersion)
	}
	return nil
}

// setPodSecurityCondition sets PodSecurityRestricted from the init containers
// of the pod template, with a Warning event when a root container appears: a
// namespace that enforces the "restricted" Pod Security Standard refuses such
// pods.
func (r *ClusterReconciler) setPodSecurityCondition(cluster *postgresv1alpha1.Cluster, initContainers []corev1.Container, ownershipChange bool) {
	cond := metav1.Condition{
		Type:               ConditionTypePodSecurityRestricted,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cluster.Generation,
		Reason:             ReasonNoRootContainer,
		Message:            "No container runs as root",
	}
	for _, c := range initContainers {
		if c.Name != volumePermissionsContainerName {
			continue
		}
		cond.Status = metav1.ConditionFalse
		if ownershipChange {
			cond.Reason = ReasonOwnershipChange
			cond.Message = "The volume-permissions init container runs as root to change the ownership of the data volume to spec.podSecurity. " +
				"A namespace that enforces the restricted Pod Security Standard refuses the pods; allow baseline until the change has rolled out."
		} else {
			cond.Reason = ReasonDataAtVolumeRoot
			cond.Message = "The data directory is the root of the volume (created before pgop v1.6.0 on PostgreSQL 17 or older), so the volume-permissions init container runs as root to own it. " +
				"A namespace that enforces the restricted Pod Security Standard refuses the pods. Move the data to a new Cluster (dump and restore, or upgrade to PostgreSQL 18), or allow baseline."
		}
	}
	prev := meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypePodSecurityRestricted)
	if r.Recorder != nil && cond.Status == metav1.ConditionFalse && (prev == nil || prev.Reason != cond.Reason) {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, cond.Reason, "PodSecurity", "%s", cond.Message)
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, cond)
}
