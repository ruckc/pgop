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
	"errors"
	"fmt"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	if err == nil && major >= 18 && sts == nil {
		if err := r.checkNoSubdirectoryData(ctx, cluster); err != nil {
			return err
		}
	}
	if err != nil || major >= 18 {
		// The layout error is reported by reconcileStatefulSet.
		cluster.Status.DataLayout = ""
		return nil
	}
	subdirectory := false
	if sts != nil {
		subdirectory = templatePGDATA(sts) == subdirectoryPGDATA
	} else {
		// Uncached: a PVC created just before the Cluster must be seen.
		// The data-layout-check init container catches a volume that
		// appears later with data in the other layout.
		var reader client.Reader = r.Client
		if r.APIReader != nil {
			reader = r.APIReader
		}
		pvc := &corev1.PersistentVolumeClaim{}
		err := reader.Get(ctx, types.NamespacedName{Name: dataPVCName(cluster), Namespace: cluster.Namespace}, pvc)
		switch {
		case apierrors.IsNotFound(err):
			switch v := cluster.Annotations[AnnotationDataLayout]; v {
			case "", postgresv1alpha1.DataLayoutSubdirectory:
				subdirectory = true
			case dataLayoutVolumeRoot:
			default:
				return fmt.Errorf("annotation %s is %q; it must be %s or %s", AnnotationDataLayout, v,
					dataLayoutVolumeRoot, postgresv1alpha1.DataLayoutSubdirectory)
			}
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

// errLayoutPending: the data layout of a PG <= 17 Cluster is decided when its
// StatefulSet is created, which has not happened yet.
var errLayoutPending = errors.New("the Cluster's data directory is not known until its StatefulSet exists")

// clusterLayout is resolvePostgresLayout for the Jobs of other controllers
// (backups, restores): on PG <= 17 it reads PGDATA from the Cluster's
// StatefulSet, which decides the layout, so it never depends on whether the
// Cluster controller has written status.dataLayout yet.
func clusterLayout(ctx context.Context, c client.Reader, cluster *postgresv1alpha1.Cluster) (postgresLayout, error) {
	layout, err := resolvePostgresLayout(cluster)
	if err != nil {
		return layout, err
	}
	sts := &appsv1.StatefulSet{}
	if err := c.Get(ctx, types.NamespacedName{Name: cluster.Name, Namespace: cluster.Namespace}, sts); err != nil {
		if apierrors.IsNotFound(err) && layout.MountPath == legacyPGDATA {
			return layout, errLayoutPending
		}
		if apierrors.IsNotFound(err) {
			return layout, nil
		}
		return layout, err
	}
	// The pods' data directory, also while a change of the spec that would
	// move it is refused (checkDataDirectoryKept).
	for _, ctr := range sts.Spec.Template.Spec.Containers {
		if ctr.Name != AppNamePostgresql {
			continue
		}
		for _, m := range ctr.VolumeMounts {
			if m.Name == dataVolumeName && templatePGDATA(sts) != "" {
				return postgresLayout{MountPath: m.MountPath, PGDATA: templatePGDATA(sts)}, nil
			}
		}
	}
	return layout, nil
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

// checkNoSubdirectoryData refuses to create the StatefulSet of a PG >= 18
// Cluster on a retained volume recorded to hold PG <= 17 data in the
// subdirectory layout: PostgreSQL 18 would not find it and initialize an
// empty database next to it.
func (r *ClusterReconciler) checkNoSubdirectoryData(ctx context.Context, cluster *postgresv1alpha1.Cluster) error {
	var reader client.Reader = r.Client
	if r.APIReader != nil {
		reader = r.APIReader
	}
	pvc := &corev1.PersistentVolumeClaim{}
	err := reader.Get(ctx, types.NamespacedName{Name: dataPVCName(cluster), Namespace: cluster.Namespace}, pvc)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if pvc.Annotations[AnnotationDataLayout] == postgresv1alpha1.DataLayoutSubdirectory {
		return fmt.Errorf("volume %s holds the data of PostgreSQL 17 or older (in %s); PostgreSQL 18 or later would not find it and start an empty database. "+
			"Use the image of the version the data was written with; pgop does not upgrade major versions", pvc.Name, subdirectoryPGDATA)
	}
	return nil
}

// checkDataDirectoryKept refuses to move the data directory of an existing
// StatefulSet, which happens when the PostgreSQL major version changes (the
// layout depends on it). The new server would not find the data: it either
// refuses to start or initializes an empty database next to it. The
// StatefulSet is left as it is; its pods keep running.
func checkDataDirectoryKept(sts *appsv1.StatefulSet, layout postgresLayout) error {
	cur := templatePGDATA(sts)
	if cur == "" || cur == layout.PGDATA {
		return nil
	}
	return fmt.Errorf("the data directory of this Cluster is %s, and the spec would move it to %s (a PostgreSQL major version change). "+
		"pgop does not upgrade major versions, so the StatefulSet is left unchanged: set spec.image and spec.postgresMajorVersion back, "+
		"or move the data to a new Cluster", cur, layout.PGDATA)
}

// dataLayoutCheckScript fails the pod when the volume holds a data directory
// where this pod does not look for it (OTHER_DIRS), before anything could
// initialize an empty database next to it, and when it cannot look. It runs
// as the postgres user without capabilities: it only looks.
const dataLayoutCheckScript = `if ! [ -r "$DATA_DIR" ] || ! [ -x "$DATA_DIR" ]; then
  echo "pgop: cannot read the data volume $DATA_DIR as $(id -u):$(id -g); the volume must be readable and writable for the pod's group (fsGroup) or for everyone" >&2
  exit 1
fi
for other in $OTHER_DIRS; do
  if [ -d "$other" ] && ! [ -x "$other" ]; then
    echo "pgop: cannot look into $other as $(id -u):$(id -g), where the volume may hold a PostgreSQL data directory in another layout; refusing to start" >&2
    exit 1
  fi
  if [ -e "$other/PG_VERSION" ]; then
    echo "pgop: the volume holds a PostgreSQL data directory in $other, but this Cluster uses $PGDATA; refusing to start so no empty database is created next to it." >&2
    echo "pgop: the data layout recorded for this Cluster (or the PostgreSQL major version) does not match its volume; see the pgop documentation on data layouts" >&2
    exit 1
  fi
done`

// dataLayoutCheckContainerName is the init container that runs
// dataLayoutCheckScript.
const dataLayoutCheckContainerName = "data-layout-check"

// otherDataDirs are where data written in another layout shows up in a pod
// of this layout: none for the volume-root layout of PG <= 17 (initdb fails
// loudly on a volume that is not empty, and the template stays as it was).
func otherDataDirs(layout postgresLayout) []string {
	switch {
	case layout.PGDATA == subdirectoryPGDATA:
		return []string{layout.MountPath} // the volume-root layout
	case layout.MountPath != legacyPGDATA:
		// PG >= 18 mounts the volume's root at MountPath: the PG <= 17
		// subdirectory layout is pgdata there. The image itself refuses the
		// volume-root layout.
		return []string{layout.MountPath + "/pgdata"}
	}
	return nil
}

// withDataLayoutCheck prepends the data-layout-check init container, except
// on the volume-root layout of PG <= 17 (see otherDataDirs).
func withDataLayoutCheck(layout postgresLayout, postgres corev1.Container, initContainers []corev1.Container) []corev1.Container {
	others := otherDataDirs(layout)
	if len(others) == 0 {
		return initContainers
	}
	check := corev1.Container{
		Name:    dataLayoutCheckContainerName,
		Image:   postgres.Image,
		Command: []string{shBin, "-c", dataLayoutCheckScript},
		Env: []corev1.EnvVar{
			{Name: "DATA_DIR", Value: layout.MountPath},
			{Name: envPGData, Value: layout.PGDATA},
			{Name: "OTHER_DIRS", Value: strings.Join(others, " ")},
		},
		VolumeMounts:    []corev1.VolumeMount{{Name: dataVolumeName, MountPath: layout.MountPath, ReadOnly: true}},
		Resources:       postgres.Resources,
		SecurityContext: postgres.SecurityContext.DeepCopy(),
	}
	return append([]corev1.Container{check}, initContainers...)
}

// keepDataLayoutCheck drops the data-layout-check init container from the
// desired init containers of an existing PG >= 18 StatefulSet that was
// created without it, so existing Clusters do not restart for it.
func keepDataLayoutCheck(sts *appsv1.StatefulSet, layout postgresLayout, initContainers []corev1.Container) []corev1.Container {
	if layout.MountPath == legacyPGDATA || slices.ContainsFunc(sts.Spec.Template.Spec.InitContainers,
		func(c corev1.Container) bool { return c.Name == dataLayoutCheckContainerName }) {
		return initContainers
	}
	return slices.DeleteFunc(initContainers, func(c corev1.Container) bool { return c.Name == dataLayoutCheckContainerName })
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
	// Only images whose tag is the PostgreSQL version: other images
	// (timescale, citus, ...) tag their own version.
	repo := image
	if i := strings.IndexAny(repo, "@"); i >= 0 {
		repo = repo[:i]
	}
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	if name := repo[strings.LastIndex(repo, "/")+1:]; name != "postgres" && name != "pgop-postgres" {
		return nil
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
			cond.Message = "The data directory is the root of the volume (PostgreSQL 17 or older, created before pgop v1.6.0 or on such a volume), so the volume-permissions init container runs as root to own it. " +
				"A namespace that enforces the restricted Pod Security Standard refuses the pods. Move the data to a new Cluster (dump and restore, or upgrade to PostgreSQL 18), or allow baseline."
		}
	}
	prev := meta.FindStatusCondition(cluster.Status.Conditions, ConditionTypePodSecurityRestricted)
	if r.Recorder != nil && cond.Status == metav1.ConditionFalse && (prev == nil || prev.Reason != cond.Reason) {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, cond.Reason, "PodSecurity", "%s", cond.Message)
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, cond)
}
