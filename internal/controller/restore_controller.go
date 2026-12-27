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
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

const (
	appNameRestore     = "pgop-restore"
	restoreVolumeName  = "restore"
	restoreVolumeMount = "/restore"
	labelRestoreType   = "pgop.ruck.io/restore-type"
)

// RestoreReconciler reconciles Restore objects
type RestoreReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	// APIReader lists the pods of restore Jobs, which the manager's pod
	// cache (PostgreSQL pods only) does not hold. Optional; defaults to
	// Client.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=pgop.ruck.io,resources=restores,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=restores/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=restores/finalizers,verbs=update
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=backupruns,verbs=get;list;watch
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=backups,verbs=get;list;watch
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=clusters,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=clusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=apps,resources=statefulsets,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=persistentvolumeclaims,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;create;update;patch;delete

func (r *RestoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	restore := &postgresv1alpha1.Restore{}
	if err := r.Get(ctx, req.NamespacedName, restore); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// A physical restore stops the Cluster and restores its data volume
	// (see restore_physical.go).
	if restore.Spec.Type == postgresv1alpha1.BackupTypePhysical {
		return r.reconcilePhysicalRestore(ctx, restore)
	}

	// A logical restore is a one-shot operation; the Job it creates is
	// garbage collected via owner references, so no finalizer is needed.

	// Once a Job exists, keep status in sync with it.
	if restore.Status.JobName != "" {
		job := &batchv1.Job{}
		err := r.Get(ctx, types.NamespacedName{Name: restore.Status.JobName, Namespace: restore.Namespace}, job)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		if err == nil {
			if r.syncFromJob(restore, job) {
				if err := r.Status().Update(ctx, restore); err != nil {
					return ctrl.Result{}, err
				}
			}
		}
		if restore.Status.Phase == postgresv1alpha1.RestorePhaseRunning {
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	// A logical Restore that failed before its Job was created stays failed:
	// its spec cannot change, and building the Job again on a later
	// reconcile (a resync, an operator restart) would run pg_restore --clean
	// hours or months later, once whatever stopped it had changed. A retry
	// is a new Restore.
	if restore.Status.Phase == postgresv1alpha1.RestorePhaseFailed ||
		restore.Status.Phase == postgresv1alpha1.RestorePhaseSucceeded {
		return ctrl.Result{}, nil
	}

	// No Job yet: build and create it.
	job, err := r.buildRestoreJob(ctx, restore)
	var wait *restoreWaitError
	switch {
	case errors.As(err, &wait) && time.Since(restore.CreationTimestamp.Time) < restoreWaitTimeout:
		return r.markWaiting(ctx, restore, err)
	case wait != nil || isRestoreSpecError(err):
		log.Error(err, "Failed to build restore Job")
		return r.markFailed(ctx, restore, err)
	case err != nil:
		// An API error: retried with backoff, the Restore is not failed.
		return ctrl.Result{}, err
	}

	if err := controllerutil.SetControllerReference(restore, job, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.Create(ctx, job); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return ctrl.Result{}, err
		}
		// The Job may be this Restore's own, created by a reconcile whose
		// status write failed: follow it rather than requeueing for ever
		// while it runs untracked.
		existing := &batchv1.Job{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(job), existing); err != nil {
			return ctrl.Result{RequeueAfter: time.Second}, client.IgnoreNotFound(err)
		}
		if !metav1.IsControlledBy(existing, restore) {
			return r.markFailed(ctx, restore, fmt.Errorf("job %s exists and does not belong to this Restore", job.Name))
		}
		job = existing
	}

	restore.Status.JobName = job.Name
	restore.Status.Phase = postgresv1alpha1.RestorePhaseRunning
	now := metav1.Now()
	restore.Status.StartTime = &now
	meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeAvailable,
		Status:             metav1.ConditionFalse,
		Reason:             "Running",
		Message:            "Restore job created",
		ObservedGeneration: restore.Generation,
		LastTransitionTime: now,
	})
	if err := r.Status().Update(ctx, restore); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// buildRestoreJob resolves the referenced BackupRun/Backup/Cluster and returns
// the Job that performs the restore.
func (r *RestoreReconciler) buildRestoreJob(ctx context.Context, restore *postgresv1alpha1.Restore) (*batchv1.Job, error) {
	backupRun := &postgresv1alpha1.BackupRun{}
	if err := r.Get(ctx, types.NamespacedName{Name: restore.Spec.BackupRunRef.Name, Namespace: restore.Namespace}, backupRun); err != nil {
		return nil, waitOnNotFound(fmt.Errorf("failed to get backupRun %s: %w", restore.Spec.BackupRunRef.Name, err))
	}

	backup := &postgresv1alpha1.Backup{}
	if err := r.Get(ctx, types.NamespacedName{Name: backupRun.Spec.BackupRef.Name, Namespace: restore.Namespace}, backup); err != nil {
		return nil, waitOnNotFound(fmt.Errorf("failed to get backup %s: %w", backupRun.Spec.BackupRef.Name, err))
	}

	cluster := &postgresv1alpha1.Cluster{}
	if err := r.Get(ctx, types.NamespacedName{Name: restore.Spec.ClusterRef.Name, Namespace: restore.Namespace}, cluster); err != nil {
		return nil, waitOnNotFound(fmt.Errorf("failed to get cluster %s: %w", restore.Spec.ClusterRef.Name, err))
	}

	switch restore.Spec.Type {
	case postgresv1alpha1.BackupTypeLogical:
		return r.buildLogicalRestoreJob(ctx, restore, backup, backupRun, cluster)
	default:
		return nil, &restoreSpecError{err: fmt.Errorf("unsupported restore type %q", restore.Spec.Type)}
	}
}

// buildLogicalRestoreJob downloads the pg_dump artifact from object storage and
// runs pg_restore into the target database.
func (r *RestoreReconciler) buildLogicalRestoreJob(
	ctx context.Context,
	restore *postgresv1alpha1.Restore,
	backup *postgresv1alpha1.Backup,
	backupRun *postgresv1alpha1.BackupRun,
	cluster *postgresv1alpha1.Cluster,
) (*batchv1.Job, error) {
	if restore.Spec.DatabaseRef == nil {
		return nil, &restoreSpecError{err: fmt.Errorf("databaseRef is required for logical restores")}
	}
	if backupRun.Status.Location == "" {
		return nil, &restoreWaitError{err: fmt.Errorf("backupRun %s has no artifact location yet", backupRun.Name)}
	}

	database := &postgresv1alpha1.Database{}
	if err := r.Get(ctx, types.NamespacedName{Name: restore.Spec.DatabaseRef.Name, Namespace: restore.Namespace}, database); err != nil {
		return nil, waitOnNotFound(fmt.Errorf("failed to get database %s: %w", restore.Spec.DatabaseRef.Name, err))
	}
	// The Job restores into spec.clusterRef: a Database of another Cluster
	// would only lend its name, and pg_restore --clean would replace the
	// database of that name on this Cluster.
	if database.Spec.ClusterRef.Name != restore.Spec.ClusterRef.Name {
		return nil, &restoreSpecError{err: fmt.Errorf("database %s is a Database of Cluster %q, not of Cluster %q that this Restore restores into: "+
			"set databaseRef to a Database of Cluster %q, or clusterRef to %q",
			database.Name, database.Spec.ClusterRef.Name, restore.Spec.ClusterRef.Name,
			restore.Spec.ClusterRef.Name, database.Spec.ClusterRef.Name)}
	}
	if err := databaseManagedOn(database, cluster); err != nil {
		return nil, err
	}

	clusterSecretName := cluster.Name + "-credentials"
	pgPort := cluster.Spec.Port
	if pgPort == 0 {
		pgPort = 5432
	}
	pgHost := clusterHost(cluster)

	downloadScript := fmt.Sprintf(`
set -e
aws s3 cp "%s" /restore/artifact.dump %s
echo "Downloaded %s"
`, backupRun.Status.Location, endpointFlagForDestination(backup.Spec.Destination), backupRun.Status.Location)

	// -Fc dumps are restored with pg_restore; --no-owner avoids failures when
	// the target cluster's role set differs from the source.
	restoreScript := `
set -e
echo "pg_restore: host=$PGHOST sslmode=${PGSSLMODE:-prefer}"
pg_restore -h "$PGHOST" -p "$PGPORT" -U "$PGUSER" -d "$PGDATABASE" --no-owner --clean --if-exists /restore/artifact.dump
echo "Restore complete"
`

	envVars := s3EnvVarsForDestination(backup.Spec.Destination)

	job := r.newRestoreJob(restore, string(postgresv1alpha1.BackupTypeLogical))
	job.Spec.Template.Spec.SecurityContext = restorePodSecurityContext(70)
	job.Spec.Template.Spec.Volumes = []corev1.Volume{
		{Name: restoreVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		jobTLSVolume(clusterSecretName),
	}
	job.Spec.Template.Spec.InitContainers = []corev1.Container{
		{
			Name:            "s3-download",
			Image:           awsCLIImage,
			SecurityContext: restoreContainerSecurityContext(false),
			Command:         []string{shBin, "-c", downloadScript},
			Env:             envVars,
			VolumeMounts:    []corev1.VolumeMount{{Name: restoreVolumeName, MountPath: restoreVolumeMount}},
		},
	}
	job.Spec.Template.Spec.Containers = []corev1.Container{
		{
			Name:            "pg-restore",
			Image:           effectiveImage(cluster),
			SecurityContext: restoreContainerSecurityContext(true),
			Command:         []string{shBin, "-c", restoreScript},
			// PGHOST is the Service FQDN, the name the server certificate is
			// validated for; sslmode and the CA come from the credentials
			// Secret (see jobTLSEnv).
			Env: append([]corev1.EnvVar{
				secretEnv("PGUSER", clusterSecretName, SecretKeyUsername),
				secretEnv("PGPASSWORD", clusterSecretName, SecretKeyPassword),
				{Name: envPGHost, Value: pgHost},
				{Name: envPGPort, Value: fmt.Sprintf("%d", pgPort)},
				// Passed via env rather than interpolated into the script so the
				// name never needs shell quoting.
				{Name: envPGDatabase, Value: database.Status.DatabaseName},
			}, jobTLSEnv(clusterSecretName)...),
			VolumeMounts: []corev1.VolumeMount{
				{Name: restoreVolumeName, MountPath: restoreVolumeMount},
				jobTLSVolumeMount(),
			},
		},
	}
	applyImagePull(cluster, &job.Spec.Template.Spec, effectiveImage(cluster))
	return job, nil
}

// newRestoreJob returns a Job skeleton with the common metadata and pod-level
// scheduling settings shared by logical and physical restores.
func (r *RestoreReconciler) newRestoreJob(restore *postgresv1alpha1.Restore, restoreType string) *batchv1.Job {
	ttlSeconds := int32(3600)
	parallelism := int32(1)
	completions := int32(1)
	backoffLimit := int32(2)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fmt.Sprintf("%s-restore", restore.Name),
			Namespace: restore.Namespace,
			Labels: map[string]string{
				LabelAppName:      appNameRestore,
				LabelAppInstance:  restore.Name,
				LabelAppManagedBy: LabelValuePgop,
				labelRestoreType:  restoreType,
			},
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: &ttlSeconds,
			Parallelism:             &parallelism,
			Completions:             &completions,
			BackoffLimit:            &backoffLimit,
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					AutomountServiceAccountToken: new(false),
					RestartPolicy:                corev1.RestartPolicyOnFailure,
				},
			},
		},
	}
}

func (r *RestoreReconciler) syncFromJob(restore *postgresv1alpha1.Restore, job *batchv1.Job) bool {
	changed := false

	if job.Status.StartTime != nil && restore.Status.StartTime == nil {
		restore.Status.StartTime = job.Status.StartTime
		changed = true
	}

	if restore.Status.Phase == postgresv1alpha1.RestorePhaseSucceeded ||
		restore.Status.Phase == postgresv1alpha1.RestorePhaseFailed {
		return changed
	}

	switch {
	case job.Status.Succeeded > 0:
		now := metav1.Now()
		restore.Status.Phase = postgresv1alpha1.RestorePhaseSucceeded
		restore.Status.CompletionTime = &now
		meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeAvailable,
			Status:             metav1.ConditionTrue,
			Reason:             reasonSucceeded,
			Message:            "Restore completed successfully",
			ObservedGeneration: restore.Generation,
			LastTransitionTime: now,
		})
		changed = true
	case job.Status.Failed > 0:
		msg := "restore job failed"
		for _, c := range job.Status.Conditions {
			if c.Type == batchv1.JobFailed {
				msg = c.Message
				break
			}
		}
		now := metav1.Now()
		restore.Status.Phase = postgresv1alpha1.RestorePhaseFailed
		restore.Status.CompletionTime = &now
		meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
			Type:               ConditionTypeAvailable,
			Status:             metav1.ConditionFalse,
			Reason:             reasonFailed,
			Message:            msg,
			ObservedGeneration: restore.Generation,
			LastTransitionTime: now,
		})
		changed = true
	case job.Status.Active > 0 && restore.Status.Phase != postgresv1alpha1.RestorePhaseRunning:
		restore.Status.Phase = postgresv1alpha1.RestorePhaseRunning
		changed = true
	}

	return changed
}

func (r *RestoreReconciler) markFailed(ctx context.Context, restore *postgresv1alpha1.Restore, cause error) (ctrl.Result, error) {
	now := metav1.Now()
	restore.Status.Phase = postgresv1alpha1.RestorePhaseFailed
	restore.Status.CompletionTime = &now
	meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeAvailable,
		Status:             metav1.ConditionFalse,
		Reason:             ReasonReconcileError,
		Message:            cause.Error(),
		ObservedGeneration: restore.Generation,
		LastTransitionTime: now,
	})
	if err := r.Status().Update(ctx, restore); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, nil
}

// restoreWaitTimeout is how long a logical Restore waits for what it
// restores from or into to be ready (a BackupRun still running, a Database
// created with it that has not created its database yet) before it fails.
// It is bounded, so a Restore never starts long after it was created.
var restoreWaitTimeout = 15 * time.Minute

// restoreWaitError is a reason to wait (and requeue) rather than fail: the
// object it names may still appear or become ready.
type restoreWaitError struct{ err error }

func (e *restoreWaitError) Error() string { return e.err.Error() }
func (e *restoreWaitError) Unwrap() error { return e.err }

// waitOnNotFound makes a NotFound error from getting what the Restore
// references a reason to wait: it may have been created with the Restore and
// not be in the cache yet.
func waitOnNotFound(err error) error {
	if apierrors.IsNotFound(err) {
		return &restoreWaitError{err: err}
	}
	return err
}

// restoreSpecError is a Restore that cannot work as written.
type restoreSpecError struct{ err error }

func (e *restoreSpecError) Error() string { return e.err.Error() }

func isRestoreSpecError(err error) bool {
	var s *restoreSpecError
	return errors.As(err, &s)
}

// markWaiting keeps a Restore Pending with the reason it waits, and checks
// again shortly.
func (r *RestoreReconciler) markWaiting(ctx context.Context, restore *postgresv1alpha1.Restore, cause error) (ctrl.Result, error) {
	changed := restore.Status.Phase != postgresv1alpha1.RestorePhasePending
	restore.Status.Phase = postgresv1alpha1.RestorePhasePending
	if meta.SetStatusCondition(&restore.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeAvailable,
		Status:             metav1.ConditionFalse,
		Reason:             "Waiting",
		Message:            fmt.Sprintf("%s (waiting up to %s from creation)", cause.Error(), restoreWaitTimeout),
		ObservedGeneration: restore.Generation,
	}) || changed {
		if err := r.Status().Update(ctx, restore); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
}

// databaseManagedOn returns an error unless database manages its PostgreSQL
// database on cluster: it recorded creating (or adopting) the database of
// its name on this very Cluster and is not being deleted. pg_restore --clean
// runs as the Cluster's superuser, so a Database that only names a database
// (one pgop refused to manage, DatabaseNotManaged, or the duplicate of an
// older Database) must not lend that name to a Restore.
//
// A Database that has not recorded its database yet (just created with the
// Restore, or upgraded from a pgop that did not record the Cluster) is a
// reason to wait; one that recorded another database or Cluster is not.
func databaseManagedOn(database *postgresv1alpha1.Database, cluster *postgresv1alpha1.Cluster) error {
	switch {
	case !database.DeletionTimestamp.IsZero():
		return &restoreSpecError{err: fmt.Errorf("database %s is being deleted", database.Name)}
	case database.Status.DatabaseName == "" ||
		(database.Status.DatabaseName == database.PostgresName() && database.Status.ClusterUID == ""):
		return &restoreWaitError{err: fmt.Errorf("database %s has not created PostgreSQL database %q on Cluster %q yet "+
			"(see its Available condition)", database.Name, database.PostgresName(), cluster.Name)}
	case database.Status.DatabaseName != database.PostgresName() ||
		database.Status.ClusterUID != string(cluster.UID):
		return &restoreSpecError{err: fmt.Errorf("database %s does not manage PostgreSQL database %q on Cluster %q (see its Available condition): "+
			"a logical Restore only restores into a database its Database created or adopted on that Cluster; "+
			"set databaseRef to a Database that manages its database on that Cluster",
			database.Name, database.PostgresName(), cluster.Name)}
	}
	return nil
}

// --- shared helpers ---

func secretEnv(name, secretName, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  key,
			},
		},
	}
}

func restorePodSecurityContext(uid int64) *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   func() *bool { b := true; return &b }(),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		RunAsUser:      &uid,
		RunAsGroup:     &uid,
		FSGroup:        &uid,
	}
}

func restoreContainerSecurityContext(readOnlyRoot bool) *corev1.SecurityContext {
	sc := &corev1.SecurityContext{
		AllowPrivilegeEscalation: new(bool),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{capDropALL}},
	}
	if readOnlyRoot {
		sc.ReadOnlyRootFilesystem = func() *bool { b := true; return &b }()
	}
	return sc
}

// s3EnvVarsForDestination mirrors the backup controller's S3 credential wiring
// for a given DestinationSpec.
func s3EnvVarsForDestination(dest postgresv1alpha1.DestinationSpec) []corev1.EnvVar {
	if dest.Type != postgresv1alpha1.DestinationTypeS3 || dest.S3 == nil {
		return nil
	}
	s3 := dest.S3
	vars := []corev1.EnvVar{{Name: "AWS_DEFAULT_REGION", Value: s3.Region}}
	if s3.CredentialsSecretRef != nil {
		vars = append(vars,
			corev1.EnvVar{
				Name: envAWSAccessKeyID,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: *s3.CredentialsSecretRef, Key: envAWSAccessKeyID,
				}},
			},
			corev1.EnvVar{
				Name: envAWSSecretAccessKey,
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: *s3.CredentialsSecretRef, Key: envAWSSecretAccessKey,
				}},
			},
		)
	}
	if s3.Endpoint != "" {
		vars = append(vars, corev1.EnvVar{Name: "AWS_ENDPOINT_URL", Value: s3.Endpoint})
	}
	return vars
}

func endpointFlagForDestination(dest postgresv1alpha1.DestinationSpec) string {
	if dest.Type != postgresv1alpha1.DestinationTypeS3 || dest.S3 == nil || dest.S3.Endpoint == "" {
		return ""
	}
	return fmt.Sprintf("--endpoint-url %s", dest.S3.Endpoint)
}

// SetupWithManager sets up the controller with the Manager.
func (r *RestoreReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&postgresv1alpha1.Restore{}).
		Owns(&batchv1.Job{}).
		Named("restore").
		Complete(r)
}
