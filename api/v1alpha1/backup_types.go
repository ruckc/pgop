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

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BackupType is the type of backup to perform
// +kubebuilder:validation:Enum=physical;logical
type BackupType string

const (
	BackupTypePhysical BackupType = "physical"
	BackupTypeLogical  BackupType = "logical"
)

// DestinationType is the type of destination storage
// +kubebuilder:validation:Enum=s3;azure;gcs
type DestinationType string

const (
	DestinationTypeS3    DestinationType = "s3"
	DestinationTypeAzure DestinationType = "azure"
	DestinationTypeGCS   DestinationType = "gcs"
)

// PhysicalBackupConfig configures schedules for physical (pgBackRest) backups
type PhysicalBackupConfig struct {
	// fullScheduleRule is when full backups run, as an RFC 5545 recurrence:
	// a DTSTART line with a time zone and an RRULE line, for example
	// "DTSTART;TZID=Europe/London:20260104T020000\nRRULE:FREQ=WEEKLY;BYDAY=SU".
	// Only rules a CronJob runs exactly are accepted (see the backups guide).
	// It takes precedence over fullSchedule. With neither, full backups run
	// on Sundays at 02:00.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	FullScheduleRule string `json:"fullScheduleRule,omitempty"`

	// incrementalScheduleRule is when incremental backups run, as an RFC 5545
	// recurrence (see fullScheduleRule). It takes precedence over
	// incrementalSchedule. With neither, incremental backups run Monday to
	// Saturday at 02:00.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	IncrementalScheduleRule string `json:"incrementalScheduleRule,omitempty"`

	// fullSchedule is the cron schedule for full backups.
	// Deprecated: use fullScheduleRule. Ignored when fullScheduleRule is set.
	// +optional
	FullSchedule string `json:"fullSchedule,omitempty"`

	// incrementalSchedule is the cron schedule for incremental backups.
	// Deprecated: use incrementalScheduleRule. Ignored when
	// incrementalScheduleRule is set.
	// +optional
	IncrementalSchedule string `json:"incrementalSchedule,omitempty"`

	// image is the pgBackRest container image the backup and restore Jobs
	// run. Defaults to the image built by the pgop project
	// (ghcr.io/ruckc/pgop-pgbackrest) for the pgBackRest version the operator
	// ships with. pgBackRest requires the same version on both ends of its
	// protocol, so an override must match the version in the Cluster's
	// PostgreSQL image.
	// +optional
	Image string `json:"image,omitempty"`

	// postgresImageIncludesPgbackrest declares that the Cluster's
	// spec.image already contains pgBackRest (same version as the Job
	// image, at /usr/bin/pgbackrest, postgres user uid 999), so the
	// operator uses it as it is. Without it, physical backups are only
	// enabled for the official Debian (trixie) postgres image of a supported
	// major version, which the operator replaces with pgop's
	// Postgres+pgBackRest image; any other image makes the Backup Invalid
	// and the Cluster is left unchanged.
	// +optional
	PostgresImageIncludesPgbackrest bool `json:"postgresImageIncludesPgbackrest,omitempty"`

	// acceptImageSwap acknowledges that the Cluster's official postgres image
	// given by a bare tag of PostgreSQL 16 or 17 ("17", "17.2") is replaced
	// by pgop's Debian trixie image. Those tags were Debian bookworm until
	// August 2025, whose glibc collations can differ from trixie's: confirm
	// that the Cluster was initialized on a trixie image (or that its text
	// indexes were rebuilt) before setting it. Not needed for "-trixie" tags
	// or PostgreSQL 18, whose released images were always trixie.
	// +optional
	AcceptImageSwap bool `json:"acceptImageSwap,omitempty"`

	// archivePushQueueMax bounds the WAL that may queue up in pg_wal while
	// archiving fails (pgBackRest archive-push-queue-max). Beyond it,
	// pgBackRest drops WAL (and logs it) instead of filling the data
	// volume, which breaks point-in-time recovery across the gap until the
	// next full backup. Defaults to a quarter of the Cluster's storage size
	// (at least 64Mi).
	// +optional
	ArchivePushQueueMax *resource.Quantity `json:"archivePushQueueMax,omitempty"`
}

// RetentionSpec configures how long backups are retained
type RetentionSpec struct {
	// disabled prevents the operator from deleting old backups.
	// Set to true when using write-only credentials to avoid ransomware exposure.
	// +kubebuilder:default=true
	Disabled *bool `json:"disabled,omitempty"`

	// keepLast retains the most recent N backups (requires disabled=false)
	// +optional
	KeepLast *int32 `json:"keepLast,omitempty"`

	// keepDays retains backups newer than N days (requires disabled=false)
	// +optional
	KeepDays *int32 `json:"keepDays,omitempty"`
}

// S3Destination configures an S3 (or S3-compatible) backup destination
type S3Destination struct {
	// bucket is the S3 bucket name
	// +kubebuilder:validation:Required
	Bucket string `json:"bucket"`

	// prefix is the path prefix within the bucket
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// region is the AWS region (or equivalent)
	// +kubebuilder:validation:Required
	Region string `json:"region"`

	// endpoint overrides the default S3 endpoint (for S3-compatible storage)
	// +optional
	Endpoint string `json:"endpoint,omitempty"`

	// credentialsSecretRef references a Secret with AWS credentials.
	// Keys: AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY.
	// If omitted, ambient credentials (IRSA/instance profile) are used.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`

	// caSecretRef selects a Secret key holding the PEM CA bundle that
	// verifies the endpoint's TLS certificate, for S3-compatible storage
	// with a private CA. Used by physical (pgBackRest) backups, which always
	// connect to S3 over HTTPS.
	// +optional
	CASecretRef *SecretKeySelector `json:"caSecretRef,omitempty"`
}

// AzureDestination configures an Azure Blob Storage backup destination
type AzureDestination struct {
	// container is the Azure Blob container name
	// +kubebuilder:validation:Required
	Container string `json:"container"`

	// storageAccount is the Azure storage account name
	// +kubebuilder:validation:Required
	StorageAccount string `json:"storageAccount"`

	// credentialsSecretRef references a Secret with Azure credentials.
	// Key: AZURE_STORAGE_KEY or AZURE_CLIENT_SECRET etc.
	// If omitted, workload identity is used.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// GCSDestination configures a Google Cloud Storage backup destination
type GCSDestination struct {
	// bucket is the GCS bucket name
	// +kubebuilder:validation:Required
	Bucket string `json:"bucket"`

	// prefix is the path prefix within the bucket
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// credentialsSecretRef references a Secret with a GCS service account key JSON.
	// Key: credentials.json.
	// If omitted, workload identity is used.
	// +optional
	CredentialsSecretRef *corev1.LocalObjectReference `json:"credentialsSecretRef,omitempty"`
}

// DestinationSpec defines where backups are stored
type DestinationSpec struct {
	// type is the storage provider type
	// +kubebuilder:validation:Required
	Type DestinationType `json:"type"`

	// s3 configures S3 or S3-compatible storage
	// +optional
	S3 *S3Destination `json:"s3,omitempty"`

	// azure configures Azure Blob Storage
	// +optional
	Azure *AzureDestination `json:"azure,omitempty"`

	// gcs configures Google Cloud Storage
	// +optional
	GCS *GCSDestination `json:"gcs,omitempty"`
}

// EncryptionSpec configures client-side encryption for backups
type EncryptionSpec struct {
	// enabled enables client-side AES-256 encryption
	Enabled bool `json:"enabled"`

	// keySecretRef references the secret containing the encryption key
	// +optional
	KeySecretRef *SecretKeySelector `json:"keySecretRef,omitempty"`
}

// BackupSpec defines the desired state of Backup
type BackupSpec struct {
	// type is the backup strategy: physical (pgBackRest) or logical (pg_dump)
	// +kubebuilder:validation:Required
	Type BackupType `json:"type"`

	// clusterRef references the Cluster to back up (required for physical backups)
	// +optional
	ClusterRef *ClusterReference `json:"clusterRef,omitempty"`

	// databaseRef references the Database to back up (required for logical backups)
	// +optional
	DatabaseRef *ClusterReference `json:"databaseRef,omitempty"`

	// physical configures schedules for physical backups
	// +optional
	Physical *PhysicalBackupConfig `json:"physical,omitempty"`

	// scheduleRule is when logical backups run (schema and data dumps share
	// it), as an RFC 5545 recurrence: a DTSTART line with a time zone and an
	// RRULE line, for example
	// "DTSTART;TZID=Europe/London:20260101T020000\nRRULE:FREQ=DAILY".
	// Only rules a CronJob runs exactly are accepted (see the backups guide).
	// It takes precedence over schedule. With neither, dumps run daily at
	// 02:00.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	ScheduleRule string `json:"scheduleRule,omitempty"`

	// schedule is the cron schedule for logical backups (schema + data share
	// one schedule).
	// Deprecated: use scheduleRule. Ignored when scheduleRule is set.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// retention configures backup retention policy
	// +optional
	Retention RetentionSpec `json:"retention,omitempty"`

	// backupRunTTL is how long to keep completed BackupRun records
	// +kubebuilder:default="168h"
	BackupRunTTL string `json:"backupRunTTL,omitempty"`

	// destination configures where backups are stored
	// +kubebuilder:validation:Required
	Destination DestinationSpec `json:"destination"`

	// encryption configures optional client-side encryption
	// +optional
	Encryption *EncryptionSpec `json:"encryption,omitempty"`
}

// BackupStatus defines the observed state of Backup
type BackupStatus struct {
	// lastFullBackupTime is when the last full backup completed
	// +optional
	LastFullBackupTime *metav1.Time `json:"lastFullBackupTime,omitempty"`

	// lastIncrementalBackupTime is when the last incremental backup completed
	// +optional
	LastIncrementalBackupTime *metav1.Time `json:"lastIncrementalBackupTime,omitempty"`

	// conditions represent the current state of the Backup resource
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Type",type="string",JSONPath=".spec.type"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// Backup is the Schema for the backups API.
// It defines a backup policy for a PostgreSQL cluster or database.
type Backup struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec BackupSpec `json:"spec"`

	// +optional
	Status BackupStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// BackupList contains a list of Backup
type BackupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []Backup `json:"items"`
}
