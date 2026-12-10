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
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

// Physical backups with pgBackRest.
//
// Architecture (see docs/user-guide/backups.md):
//
//   - A Cluster that is the clusterRef of a physical Backup runs the
//     Postgres+pgBackRest image. PostgreSQL archives WAL with
//     "pgbackrest archive-push" straight to the Backup's repository
//     (archive_mode/archive_command are operator-owned), and a "pgbackrest"
//     sidecar runs the pgBackRest TLS server and creates the stanza once the
//     primary is up.
//   - The backup CronJobs run pgBackRest as the repository host: they read
//     and write the repository directly and reach the data directory through
//     the TLS server of the primary (pg1-host-type=tls, port 8432 of the
//     Cluster's read-write Service), authenticated with client certificates
//     from a per-Cluster CA the operator manages (pgbackrest_tls.go).
//   - A physical Restore stops the Cluster, runs "pgbackrest restore" in a Job
//     that mounts the primary's data volume, and starts the Cluster again;
//     PostgreSQL then recovers from the archive (restore_command).
//
// The repository settings are passed to pgBackRest as PGBACKREST_*
// environment variables (no configuration file), so the PostgreSQL container,
// the sidecar and the Jobs share them and secrets stay in Secrets.
const (
	// pgbackrestVersion is the pgBackRest version of the images pgop builds
	// (images/pgbackrest/Dockerfile). The Jobs and the PostgreSQL pods must
	// run the same version.
	pgbackrestVersion = "2.59.3"

	// DefaultPgbackrestImage runs the backup and restore Jobs unless
	// spec.physical.image is set.
	DefaultPgbackrestImage = "ghcr.io/ruckc/pgop-pgbackrest:" + pgbackrestVersion
	// pgopPostgresImageRepository is the Postgres+pgBackRest image that
	// replaces the official postgres image while physical backups are
	// enabled; tagged "<major>-<pgbackrestVersion>".
	pgopPostgresImageRepository = "ghcr.io/ruckc/pgop-postgres"

	// pgbackrestStanza is the stanza of every Cluster: each physical Backup
	// has its own repository path.
	pgbackrestStanza = "main"
	// pgbackrestTLSPort is the port of the pgBackRest TLS server.
	pgbackrestTLSPort = 8432
	// pgbackrestPortName names the TLS server port on the pod and Service.
	pgbackrestPortName = "pgbackrest"
	// pgbackrestContainerName is the sidecar running the TLS server, and the
	// container of the backup and restore Jobs.
	pgbackrestContainerName = "pgbackrest"
	// pgbackrestClientCN is the CommonName of the client certificate the
	// Jobs present; the TLS server only accepts it (tls-server-auth).
	pgbackrestClientCN = "pgop-pgbackrest-client"

	// postgresSocketDir is the directory of PostgreSQL's Unix socket, shared
	// with the sidecar through an emptyDir while backups are enabled.
	postgresSocketDir       = "/var/run/postgresql"
	postgresSocketVolume    = "pg-socket"
	postgresTmpVolume       = "tmp"
	postgresTmpDir          = "/tmp"
	pgbackrestTLSVolumeName = "pgbackrest-tls"
	pgbackrestTLSMountPath  = "/etc/pgop/pgbackrest-tls"
	s3CAVolumeName          = "s3-ca"
	s3CAMountPath           = "/etc/pgop/s3-ca"
	s3CAFileName            = "ca.crt"
	pgbackrestTmpMountPath  = "/tmp"

	// pgbackrestBin is where both images install pgBackRest. pgBackRest
	// writes its own path into restore_command, so it must be the same in
	// the restore Job and the PostgreSQL image.
	pgbackrestBin = "/usr/bin/pgbackrest"
)

// isOfficialPostgresImage reports whether image is the official postgres
// image from Docker Hub (any tag or digest).
func isOfficialPostgresImage(image string) bool {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		image = image[:colon]
	}
	switch image {
	case defaultDatabaseName, "library/postgres", "docker.io/" + defaultDatabaseName, "docker.io/library/" + defaultDatabaseName,
		"index.docker.io/library/" + defaultDatabaseName, "registry-1.docker.io/library/" + defaultDatabaseName:
		return true
	}
	return false
}

// supportedPgopPostgresMajors are the majors pgop builds a Postgres+pgBackRest
// image for (see .github/workflows/images.yml).
var supportedPgopPostgresMajors = []int{16, 17, 18}

// postgresMajor returns the Cluster's PostgreSQL major version, or 0.
func postgresMajor(cluster *postgresv1alpha1.Cluster) int {
	if cluster.Spec.PostgresMajorVersion != nil {
		return int(*cluster.Spec.PostgresMajorVersion)
	}
	return parsePostgresMajor(cmp.Or(cluster.Spec.Image, DefaultPostgresImage))
}

// Tags of the official postgres image pgop may replace with its Debian
// trixie Postgres+pgBackRest image without changing the C library (and so
// the collations text indexes depend on):
//
//   - trixieTagPattern: "<major>[.<minor>]-trixie", trixie by name;
//   - bareTagPattern: "<major>[.<minor>]", the default variant. It is trixie
//     for every released PostgreSQL 18 image, but was Debian bookworm (an
//     older glibc) for 16 and 17 until August 2025, so for those the swap
//     needs spec.physical.acceptImageSwap.
//
// Everything else (alpine/musl, bookworm, bullseye, digests, "latest") is
// refused: swapping could silently corrupt text indexes.
var (
	trixieTagPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?-trixie$`)
	bareTagPattern   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
)

// alwaysTrixieMajor is the first major whose bare tags were always trixie.
const alwaysTrixieMajor = 18

// imageTag returns the tag of an image reference ("" without one, e.g. a
// digest-only reference).
func imageTag(image string) string {
	if i := strings.Index(image, "@"); i >= 0 {
		image = image[:i]
	}
	if colon := strings.LastIndex(image, ":"); colon > strings.LastIndex(image, "/") {
		return image[colon+1:]
	}
	return ""
}

// errUnsupportedBackupImage: the Cluster's image cannot run physical backups.
var errUnsupportedBackupImage = errors.New("unsupported image for physical backups")

// postgresImageForBackups returns the image of a Cluster with physical
// backups:
//
//   - with spec.physical.postgresImageIncludesPgbackrest, the Cluster's image
//     as it is (the user vouches that it contains pgBackRest);
//   - the official Debian-trixie postgres image of a supported major version
//     is replaced by pgop's Postgres+pgBackRest image of that major;
//   - anything else is an error: archiving with an image that has no
//     pgBackRest would fail forever and fill pg_wal.
func postgresImageForBackups(cluster *postgresv1alpha1.Cluster, backup *postgresv1alpha1.Backup) (string, error) {
	image := cmp.Or(cluster.Spec.Image, DefaultPostgresImage)
	if backup.Spec.Physical != nil && backup.Spec.Physical.PostgresImageIncludesPgbackrest {
		return image, nil
	}
	hint := "set spec.image to an image that contains pgBackRest " + pgbackrestVersion +
		" and spec.physical.postgresImageIncludesPgbackrest=true on the Backup"
	if !isOfficialPostgresImage(image) {
		return "", fmt.Errorf("%w: %q is not the official postgres image; %s", errUnsupportedBackupImage, image, hint)
	}
	major := postgresMajor(cluster)
	tag := imageTag(image)
	switch {
	case trixieTagPattern.MatchString(tag):
	case bareTagPattern.MatchString(tag) && major >= alwaysTrixieMajor:
	case bareTagPattern.MatchString(tag) && backup.Spec.Physical != nil && backup.Spec.Physical.AcceptImageSwap:
	case bareTagPattern.MatchString(tag):
		return "", fmt.Errorf("%w: %q: this tag was Debian bookworm until August 2025, and pgop's image is Debian trixie, "+
			"whose glibc collations can differ; if the Cluster was initialized on a trixie image (or its text indexes are "+
			"rebuilt after the change), set spec.physical.acceptImageSwap=true on the Backup",
			errUnsupportedBackupImage, image)
	default:
		return "", fmt.Errorf("%w: %q: only the Debian trixie variant of the official image (tags like \"18\", \"18.1\", "+
			"\"17-trixie\") is replaced by pgop's Postgres+pgBackRest image (other variants use a different C library, "+
			"whose collations may differ); %s", errUnsupportedBackupImage, image, hint)
	}
	if !slices.Contains(supportedPgopPostgresMajors, major) {
		return "", fmt.Errorf("%w: PostgreSQL %d: pgop builds Postgres+pgBackRest images for %v only; %s",
			errUnsupportedBackupImage, major, supportedPgopPostgresMajors, hint)
	}
	if uid, gid := postgresIDs(cluster); uid != defaultPostgresID || gid != defaultPostgresID {
		// pgop's image runs pgBackRest as its postgres user (999:999).
		return "", fmt.Errorf("%w: pgop's Postgres+pgBackRest image runs as 999:999 and the Cluster's podSecurity is %d:%d; %s",
			errUnsupportedBackupImage, uid, gid, hint)
	}
	return PgopPostgresImage(major), nil
}

// PgopPostgresImage is pgop's Postgres+pgBackRest image for a PostgreSQL
// major version.
func PgopPostgresImage(major int) string {
	return fmt.Sprintf("%s:%d-%s", pgopPostgresImageRepository, major, pgbackrestVersion)
}

// pgbackrestImage returns the image of a Backup's pgBackRest Jobs.
func pgbackrestImage(backup *postgresv1alpha1.Backup) string {
	if backup.Spec.Physical != nil && backup.Spec.Physical.Image != "" {
		return backup.Spec.Physical.Image
	}
	return DefaultPgbackrestImage
}

// physicalBackupFor returns the physical Backup whose clusterRef is the
// Cluster, or nil. With several, the oldest one (then by name) is used: a
// Cluster archives its WAL into one repository.
func physicalBackupFor(ctx context.Context, c client.Reader, cluster *postgresv1alpha1.Cluster) (*postgresv1alpha1.Backup, error) {
	backups := &postgresv1alpha1.BackupList{}
	if err := c.List(ctx, backups, client.InNamespace(cluster.Namespace)); err != nil {
		return nil, err
	}
	var found []*postgresv1alpha1.Backup
	for i := range backups.Items {
		b := &backups.Items[i]
		if b.Spec.Type == postgresv1alpha1.BackupTypePhysical && b.Spec.ClusterRef != nil &&
			b.Spec.ClusterRef.Name == cluster.Name && b.DeletionTimestamp == nil {
			found = append(found, b)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}
	slices.SortFunc(found, func(a, b *postgresv1alpha1.Backup) int {
		if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return found[0], nil
}

// s3Endpoint is the host and port pgBackRest connects to.
type s3Endpoint struct {
	Host string
	Port int
}

// parseS3Endpoint turns spec.destination.s3.endpoint (as given to the AWS
// CLI: an https:// URL, or a bare host[:port]) into pgBackRest's host and
// port. pgBackRest only speaks HTTPS to S3, so http:// is rejected. Without an
// endpoint, AWS S3 of the region is used.
func parseS3Endpoint(s3 *postgresv1alpha1.S3Destination) (s3Endpoint, error) {
	if s3.Endpoint == "" {
		return s3Endpoint{Host: fmt.Sprintf("s3.%s.amazonaws.com", s3.Region), Port: 443}, nil
	}
	raw := s3.Endpoint
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return s3Endpoint{}, fmt.Errorf("invalid S3 endpoint %q", s3.Endpoint)
	}
	if u.Scheme != "https" {
		return s3Endpoint{}, fmt.Errorf("S3 endpoint %q: physical backups (pgBackRest) require an https:// endpoint", s3.Endpoint)
	}
	if u.Path != "" && u.Path != "/" {
		return s3Endpoint{}, fmt.Errorf("S3 endpoint %q must not have a path", s3.Endpoint)
	}
	port := 443
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return s3Endpoint{}, fmt.Errorf("invalid port in S3 endpoint %q", s3.Endpoint)
		}
	}
	return s3Endpoint{Host: u.Hostname(), Port: port}, nil
}

// validatePhysicalBackupFor checks a physical Backup together with the
// Cluster it names: the Backup itself and the Cluster's image.
func validatePhysicalBackupFor(backup *postgresv1alpha1.Backup, cluster *postgresv1alpha1.Cluster) error {
	if err := validatePhysicalBackup(backup); err != nil {
		return err
	}
	_, err := postgresImageForBackups(cluster, backup)
	return err
}

// validatePhysicalBackup checks the parts of a physical Backup that
// pgBackRest needs.
func validatePhysicalBackup(backup *postgresv1alpha1.Backup) error {
	if backup.Spec.ClusterRef == nil {
		return errors.New("clusterRef is required for physical backups")
	}
	dest := backup.Spec.Destination
	if dest.Type != postgresv1alpha1.DestinationTypeS3 || dest.S3 == nil {
		return fmt.Errorf("physical backups support destination type s3 only (got %q)", dest.Type)
	}
	if _, err := parseS3Endpoint(dest.S3); err != nil {
		return err
	}
	if e := backup.Spec.Encryption; e != nil && e.Enabled && e.KeySecretRef == nil {
		return errors.New("encryption.keySecretRef is required when encryption is enabled")
	}
	if p := backup.Spec.Physical; p != nil && p.ArchivePushQueueMax != nil && p.ArchivePushQueueMax.Value() < minArchivePushQueueMax {
		return fmt.Errorf("physical.archivePushQueueMax must be at least 64Mi (got %s)", p.ArchivePushQueueMax.String())
	}
	return nil
}

// minArchivePushQueueMax is the smallest (and default minimum) archive push
// queue: a few WAL segments.
const minArchivePushQueueMax = 64 << 20

// archivePushQueueMax is the archive-push-queue-max in bytes: the Backup's
// setting, or a quarter of the Cluster's storage size (at least 64Mi).
func archivePushQueueMax(backup *postgresv1alpha1.Backup, cluster *postgresv1alpha1.Cluster) int64 {
	if p := backup.Spec.Physical; p != nil && p.ArchivePushQueueMax != nil {
		return p.ArchivePushQueueMax.Value()
	}
	size := int64(1 << 30)
	if q, err := resource.ParseQuantity(cmp.Or(cluster.Spec.Storage.Size, defaultStorageSize)); err == nil {
		size = q.Value()
	}
	return max(size/4, minArchivePushQueueMax)
}

// repoPath is the repository path of a Backup within its bucket:
// spec.destination.s3.prefix, or "/<namespace>/<cluster>/<backup>", so
// Backups of different Clusters and namespaces sharing a bucket never share
// a repository (a stanza holds one system identifier). Changing it later
// starts a new, empty repository; the old one is left as it is.
func repoPath(backup *postgresv1alpha1.Backup) string {
	if prefix := strings.Trim(backup.Spec.Destination.S3.Prefix, "/"); prefix != "" {
		return "/" + prefix
	}
	clusterName := ""
	if backup.Spec.ClusterRef != nil {
		clusterName = backup.Spec.ClusterRef.Name
	}
	return "/" + path.Join(backup.Namespace, clusterName, backup.Name)
}

func envVar(name, value string) corev1.EnvVar { return corev1.EnvVar{Name: name, Value: value} }

// pgbackrestRepoEnv returns the repository settings of a (validated)
// physical Backup: the S3 location and credentials, the endpoint CA and the
// encryption passphrase. They are identical in the PostgreSQL pod and the
// Jobs.
func pgbackrestRepoEnv(backup *postgresv1alpha1.Backup) []corev1.EnvVar {
	s3 := backup.Spec.Destination.S3
	ep, _ := parseS3Endpoint(s3)
	env := []corev1.EnvVar{
		envVar("PGBACKREST_STANZA", pgbackrestStanza),
		envVar("PGBACKREST_REPO1_TYPE", "s3"),
		envVar("PGBACKREST_REPO1_PATH", repoPath(backup)),
		envVar("PGBACKREST_REPO1_S3_BUCKET", s3.Bucket),
		envVar("PGBACKREST_REPO1_S3_REGION", s3.Region),
		envVar("PGBACKREST_REPO1_S3_ENDPOINT", ep.Host),
		envVar("PGBACKREST_REPO1_STORAGE_PORT", strconv.Itoa(ep.Port)),
	}
	if s3.Endpoint != "" {
		// S3-compatible storage rarely serves virtual-hosted buckets.
		env = append(env, envVar("PGBACKREST_REPO1_S3_URI_STYLE", "path"))
	}
	if s3.CredentialsSecretRef != nil {
		env = append(env,
			secretEnv("PGBACKREST_REPO1_S3_KEY", s3.CredentialsSecretRef.Name, envAWSAccessKeyID),
			secretEnv("PGBACKREST_REPO1_S3_KEY_SECRET", s3.CredentialsSecretRef.Name, envAWSSecretAccessKey))
	} else {
		// Instance profile / pod identity credentials.
		env = append(env, envVar("PGBACKREST_REPO1_S3_KEY_TYPE", "auto"))
	}
	if s3.CASecretRef != nil {
		env = append(env, envVar("PGBACKREST_REPO1_STORAGE_CA_FILE", s3CAMountPath+"/"+s3CAFileName))
	}
	if e := backup.Spec.Encryption; e != nil && e.Enabled && e.KeySecretRef != nil {
		env = append(env,
			envVar("PGBACKREST_REPO1_CIPHER_TYPE", "aes-256-cbc"),
			secretEnv("PGBACKREST_REPO1_CIPHER_PASS", e.KeySecretRef.Name, e.KeySecretRef.Key))
	}
	return env
}

// pgbackrestPGEnv are the settings that locate the PostgreSQL instance
// (data directory, socket, superuser) and keep pgBackRest from writing log
// files. pgBackRest connects through the Unix socket, where the operator
// user authenticates with trust (as the probes do).
func pgbackrestPGEnv(cluster *postgresv1alpha1.Cluster, layout postgresLayout) []corev1.EnvVar {
	return []corev1.EnvVar{
		envVar("PGBACKREST_PG1_PATH", layout.PGDATA),
		envVar("PGBACKREST_PG1_PORT", strconv.Itoa(int(clusterPort(cluster)))),
		envVar("PGBACKREST_PG1_SOCKET_PATH", postgresSocketDir),
		envVar("PGBACKREST_PG1_USER", DefaultOperatorUsername),
		envVar("PGBACKREST_LOG_LEVEL_CONSOLE", "info"),
		envVar("PGBACKREST_LOG_LEVEL_FILE", "off"),
	}
}

// s3CAVolume mounts the S3 endpoint CA (nil without caSecretRef).
func s3CAVolume(backup *postgresv1alpha1.Backup) ([]corev1.Volume, []corev1.VolumeMount) {
	ref := backup.Spec.Destination.S3.CASecretRef
	if ref == nil {
		return nil, nil
	}
	return []corev1.Volume{{
			Name: s3CAVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName:  ref.Name,
				Items:       []corev1.KeyToPath{{Key: ref.Key, Path: s3CAFileName}},
				DefaultMode: new(int32(0o444)),
			}},
		}},
		[]corev1.VolumeMount{{Name: s3CAVolumeName, MountPath: s3CAMountPath, ReadOnly: true}}
}

// archiveCommand is the operator-owned archive_command. The repository
// settings come from the environment of the postgresql container.
//
// pgBackRest reports success to PostgreSQL when it drops a segment because
// the queue exceeded archive-push-queue-max (it only logs a warning), so
// pg_stat_archiver cannot show it. The command therefore wraps archive-push:
// its output still goes to the server log, and a drop is appended to
// $PGDATA/walDropMarkerFile ("<UTC time> <segment>"), which the operator
// reads (see archive_health.go). "%%" is PostgreSQL's escape for "%".
func archiveCommand() string {
	return `out=$(` + pgbackrestBin + ` --stanza=` + pgbackrestStanza + ` archive-push "%p" 2>&1); rc=$?; ` +
		`printf '%%s\n' "$out" >&2; ` +
		`case "$out" in *"dropped WAL file"*) ` +
		`printf '%%s %%s\n' "$(date -u +%%Y-%%m-%%dT%%H:%%M:%%SZ)" "%f" >> "$PGDATA/` + walDropMarkerFile + `";; esac; ` +
		`exit $rc`
}

// walDropMarkerFile, in the data directory, records the WAL segments
// pgBackRest dropped (see archiveCommand).
//
// It is the drop history of this data directory: the standby clone and the
// physical restore scripts remove it from their copies.
const walDropMarkerFile = "pgop-wal-dropped"

// pgbackrestServerArgs are the server options for WAL archiving.
func pgbackrestServerArgs() []string {
	return []string{"-c", "archive_mode=on", "-c", "archive_command=" + archiveCommand()}
}

// pgbackrestSidecarScript runs in the pgbackrest sidecar: it runs the
// pgBackRest TLS server (restarted when it exits or its certificates are
// renewed) and, once the instance is a primary that accepts connections,
// creates the stanza (idempotent) so WAL archiving starts working.
const pgbackrestSidecarScript = `set -u
tls="` + pgbackrestTLSMountPath + `"
pid=""
certs() { cat "$tls/tls.crt" "$tls/tls.key" "$tls/ca.crt" 2>/dev/null | cksum; }
start() {
  loaded="$(certs)"
  ` + pgbackrestBin + ` server &
  pid=$!
  echo "pgop: pgBackRest TLS server started"
}
stop() {
  [ -n "$pid" ] && kill "$pid" 2>/dev/null && wait "$pid" 2>/dev/null
  exit 0
}
trap stop TERM INT
start
stanza=""
while :; do
  sleep 10 &
  wait $!
  if ! kill -0 "$pid" 2>/dev/null; then
    echo "pgop: pgBackRest TLS server exited; restarting it"
    start
  elif [ "$(certs)" != "$loaded" ]; then
    echo "pgop: TLS certificates changed; restarting the pgBackRest TLS server"
    kill "$pid" 2>/dev/null; wait "$pid" 2>/dev/null
    start
  fi
  if [ -z "$stanza" ] && pg_isready -q -h "$PGBACKREST_PG1_SOCKET_PATH" -p "$PGBACKREST_PG1_PORT" -U "$PGBACKREST_PG1_USER" -d postgres; then
    recovery="$(psql -h "$PGBACKREST_PG1_SOCKET_PATH" -p "$PGBACKREST_PG1_PORT" -U "$PGBACKREST_PG1_USER" -d postgres -tAc 'SELECT pg_is_in_recovery()' 2>/dev/null)"
    if [ "$recovery" = f ]; then
      if ` + pgbackrestBin + ` stanza-create; then
        stanza=done
      else
        echo "pgop: stanza-create failed; retrying"
      fi
    fi
  fi
done
`

// applyPgbackrestTemplate adds physical backups to the pod template of a
// Cluster with a (validated) physical Backup: the Postgres+pgBackRest image,
// the repository settings, WAL archiving, the Unix socket shared with the
// pgbackrest sidecar (the pgBackRest TLS server). Returns the sidecar and the
// pod volumes.
func applyPgbackrestTemplate(cluster *postgresv1alpha1.Cluster, backup *postgresv1alpha1.Backup, layout postgresLayout,
	container *corev1.Container, volumes []corev1.Volume) (corev1.Container, []corev1.Volume, error) {
	image, err := postgresImageForBackups(cluster, backup)
	if err != nil {
		return corev1.Container{}, nil, err
	}
	container.Image = image
	env := append(pgbackrestRepoEnv(backup), pgbackrestPGEnv(cluster, layout)...)
	// Bound the WAL that piles up while archiving fails: pgBackRest drops
	// (and reports) WAL beyond it instead of filling the data volume.
	env = append(env, envVar("PGBACKREST_ARCHIVE_PUSH_QUEUE_MAX", strconv.FormatInt(archivePushQueueMax(backup, cluster), 10)))
	container.Env = append(container.Env, env...)
	caVolumes, caMounts := s3CAVolume(backup)
	// The socket directory and /tmp are the postgres container's writable
	// volumes (postgresWritableVolumes), shared with the sidecar.
	socketMount := corev1.VolumeMount{Name: postgresSocketVolume, MountPath: postgresSocketDir}
	tmpMount := corev1.VolumeMount{Name: postgresTmpVolume, MountPath: postgresTmpDir}
	container.VolumeMounts = append(container.VolumeMounts, caMounts...)
	args := container.Args
	if len(args) == 0 {
		args = []string{postgresBinary}
	}
	container.Args = append(args, pgbackrestServerArgs()...)

	serverEnv := []corev1.EnvVar{
		envVar("PGBACKREST_TLS_SERVER_ADDRESS", "*"),
		envVar("PGBACKREST_TLS_SERVER_PORT", strconv.Itoa(pgbackrestTLSPort)),
		envVar("PGBACKREST_TLS_SERVER_CERT_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyCert),
		envVar("PGBACKREST_TLS_SERVER_KEY_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyKey),
		envVar("PGBACKREST_TLS_SERVER_CA_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyCA),
		envVar("PGBACKREST_TLS_SERVER_AUTH", pgbackrestClientCN+"="+pgbackrestStanza),
	}
	sidecar := corev1.Container{
		Name:    pgbackrestContainerName,
		Image:   container.Image,
		Command: []string{shBin, "-c", pgbackrestSidecarScript},
		Ports: []corev1.ContainerPort{{
			Name:          pgbackrestPortName,
			ContainerPort: pgbackrestTLSPort,
			Protocol:      corev1.ProtocolTCP,
		}},
		Env: append(slices.Clone(env), serverEnv...),
		VolumeMounts: append([]corev1.VolumeMount{
			{Name: dataVolumeName, MountPath: layout.MountPath},
			socketMount,
			tmpMount,
			{Name: pgbackrestTLSVolumeName, MountPath: pgbackrestTLSMountPath, ReadOnly: true},
		}, caMounts...),
		SecurityContext: container.SecurityContext,
	}

	volumes = append(volumes,
		corev1.Volume{
			Name: pgbackrestTLSVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: pgbackrestTLSSecretName(cluster),
				Items: []corev1.KeyToPath{
					{Key: TLSSecretKeyCert, Path: TLSSecretKeyCert},
					{Key: TLSSecretKeyKey, Path: TLSSecretKeyKey},
					{Key: TLSSecretKeyCA, Path: TLSSecretKeyCA},
				},
				// pgBackRest accepts a root-owned key with at most 0640,
				// readable by the postgres user through the pod fsGroup.
				DefaultMode: new(tlsFileMode),
			}},
		})
	volumes = append(volumes, caVolumes...)
	return sidecar, volumes, nil
}

// pgbackrestServicePort is the read-write Service port of the TLS server.
func pgbackrestServicePort() corev1.ServicePort {
	return corev1.ServicePort{
		Name:       pgbackrestPortName,
		Port:       pgbackrestTLSPort,
		TargetPort: intstr.FromInt32(pgbackrestTLSPort),
		Protocol:   corev1.ProtocolTCP,
	}
}

// pgbackrestJobEnv are the settings of a Job that runs pgBackRest as the
// repository host: the repository, and the primary's TLS server.
func pgbackrestJobEnv(backup *postgresv1alpha1.Backup, cluster *postgresv1alpha1.Cluster, layout postgresLayout) []corev1.EnvVar {
	env := pgbackrestRepoEnv(backup)
	env = append(env, pgbackrestPGEnv(cluster, layout)...)
	return append(env,
		envVar("PGBACKREST_PG1_HOST", clusterHost(cluster)),
		envVar("PGBACKREST_PG1_HOST_TYPE", "tls"),
		envVar("PGBACKREST_PG1_HOST_PORT", strconv.Itoa(pgbackrestTLSPort)),
		envVar("PGBACKREST_PG1_HOST_CA_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyCA),
		envVar("PGBACKREST_PG1_HOST_CERT_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyCert),
		envVar("PGBACKREST_PG1_HOST_KEY_FILE", pgbackrestTLSMountPath+"/"+TLSSecretKeyKey),
		envVar("PGBACKREST_START_FAST", "y"),
	)
}

// pgbackrestRetentionEnv maps spec.retention onto pgBackRest's retention of
// full backups (expired after each backup). Nothing is expired while
// retention is disabled (the default): pgBackRest's maximum retention keeps
// every backup (and avoids its "may run out of space" warning).
func pgbackrestRetentionEnv(backup *postgresv1alpha1.Backup) []corev1.EnvVar {
	r := backup.Spec.Retention
	keepAll := []corev1.EnvVar{envVar("PGBACKREST_REPO1_RETENTION_FULL", pgbackrestMaxRetention)}
	if r.Disabled == nil || *r.Disabled {
		return keepAll
	}
	switch {
	case r.KeepLast != nil && *r.KeepLast > 0:
		return []corev1.EnvVar{envVar("PGBACKREST_REPO1_RETENTION_FULL", strconv.Itoa(int(*r.KeepLast)))}
	case r.KeepDays != nil && *r.KeepDays > 0:
		return []corev1.EnvVar{
			envVar("PGBACKREST_REPO1_RETENTION_FULL_TYPE", "time"),
			envVar("PGBACKREST_REPO1_RETENTION_FULL", strconv.Itoa(int(*r.KeepDays))),
		}
	}
	return keepAll
}

// pgbackrestMaxRetention is the largest repo1-retention-full pgBackRest
// accepts.
const pgbackrestMaxRetention = "9999999"

// pgbackrestJobVolumes are the volumes of a Job that talks to the TLS
// server: the client certificate and CA, /tmp (lock files; the root
// filesystem is read-only) and the S3 endpoint CA.
func pgbackrestJobVolumes(backup *postgresv1alpha1.Backup, cluster *postgresv1alpha1.Cluster) ([]corev1.Volume, []corev1.VolumeMount) {
	caVolumes, caMounts := s3CAVolume(backup)
	volumes := make([]corev1.Volume, 0, 2+len(caVolumes))
	volumes = append(volumes,
		corev1.Volume{
			Name: pgbackrestTLSVolumeName,
			VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
				SecretName: pgbackrestTLSSecretName(cluster),
				Items: []corev1.KeyToPath{
					{Key: pgbackrestTLSKeyClientCert, Path: TLSSecretKeyCert},
					{Key: pgbackrestTLSKeyClientKey, Path: TLSSecretKeyKey},
					{Key: TLSSecretKeyCA, Path: TLSSecretKeyCA},
				},
				DefaultMode: new(tlsFileMode),
			}},
		},
		corev1.Volume{Name: volPgbackrestTmp, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	mounts := make([]corev1.VolumeMount, 0, 2+len(caMounts))
	mounts = append(mounts,
		corev1.VolumeMount{Name: pgbackrestTLSVolumeName, MountPath: pgbackrestTLSMountPath, ReadOnly: true},
		corev1.VolumeMount{Name: volPgbackrestTmp, MountPath: pgbackrestTmpMountPath})
	return append(volumes, caVolumes...), append(mounts, caMounts...)
}

// pgbackrestLabelPattern matches a pgBackRest backup label (full,
// differential or incremental).
var pgbackrestLabelPattern = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}F(_[0-9]{8}-[0-9]{6}[DI])?$`)

// pgbackrestPodSecurityContext runs pgBackRest Jobs as the Cluster's postgres user
// (spec.podSecurity, 999:999 by default), so a restore writes the data directory with the ownership
// PostgreSQL expects and the TLS key is readable through the fsGroup.
func pgbackrestPodSecurityContext(cluster *postgresv1alpha1.Cluster) *corev1.PodSecurityContext {
	sc := postgresPodSecurityContext(cluster)
	sc.RunAsNonRoot = func() *bool { b := true; return &b }()
	return sc
}

// pausedForRestore reports whether a physical Restore stopped the Cluster.
// It stays stopped while a Restore runs, and after a restore that did not
// complete (restore-interrupted), until that is resolved.
func pausedForRestore(cluster *postgresv1alpha1.Cluster) bool {
	return cluster.Annotations[AnnotationRestoreInProgress] != "" ||
		cluster.Annotations[AnnotationRestoreInterrupted] != ""
}

// restorePauseReason is the reason and message of the Available condition
// of a Cluster stopped for a restore.
func restorePauseReason(cluster *postgresv1alpha1.Cluster) (string, string) {
	if name := cluster.Annotations[AnnotationRestoreInProgress]; name != "" {
		return ReasonPausedForRestore, fmt.Sprintf("Stopped while Restore %q restores the data directory", name)
	}
	return ConditionTypeRestoreInterrupted, restoreInterruptedMessage(cluster)
}

func restoreInterruptedMessage(cluster *postgresv1alpha1.Cluster) string {
	return fmt.Sprintf("Restore %q did not complete, so the data directory may be partly restored and the Cluster "+
		"stays stopped. Create a new physical Restore (confirmed with the %s annotation) to restore it again, or, "+
		"to start PostgreSQL on the data directory as it is, remove the %s annotation",
		cluster.Annotations[AnnotationRestoreInterrupted], AnnotationAllowRestore, AnnotationRestoreInterrupted)
}

// setRestoreInterruptedCondition sets the RestoreInterrupted condition from
// the restore-interrupted annotation, with a Warning event when it appears.
func (r *ClusterReconciler) setRestoreInterruptedCondition(cluster *postgresv1alpha1.Cluster) {
	if cluster.Annotations[AnnotationRestoreInterrupted] == "" {
		meta.RemoveStatusCondition(&cluster.Status.Conditions, ConditionTypeRestoreInterrupted)
		return
	}
	if !meta.IsStatusConditionTrue(cluster.Status.Conditions, ConditionTypeRestoreInterrupted) && r.Recorder != nil {
		r.Recorder.Eventf(cluster, nil, corev1.EventTypeWarning, ConditionTypeRestoreInterrupted, "Restore",
			"%s", restoreInterruptedMessage(cluster))
	}
	meta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               ConditionTypeRestoreInterrupted,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cluster.Generation,
		Reason:             ConditionTypeRestoreInterrupted,
		Message:            restoreInterruptedMessage(cluster),
	})
}

// clustersForBackup maps a physical Backup to the Cluster it names.
func clustersForBackup(_ context.Context, obj client.Object) []reconcile.Request {
	b, ok := obj.(*postgresv1alpha1.Backup)
	if !ok || b.Spec.Type != postgresv1alpha1.BackupTypePhysical || b.Spec.ClusterRef == nil {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: b.Namespace, Name: b.Spec.ClusterRef.Name}}}
}

// keptPgopImage returns the pgop Postgres+pgBackRest image the StatefulSet
// runs, when the Cluster no longer has a (valid) physical Backup but its
// spec.image is still the one the pgop image replaced
// (status.pgopImageSwappedFrom): switching back could
// change the C library across glibc releases, so pgop keeps its image (only
// archiving and the sidecar are removed). "" otherwise.
func keptPgopImage(cluster *postgresv1alpha1.Cluster, running string) string {
	if !strings.HasPrefix(running, pgopPostgresImageRepository+":") {
		return ""
	}
	if cluster.Status.PgopImageSwappedFrom == "" || cluster.Status.PgopImageSwappedFrom != effectiveImage(cluster) ||
		parsePostgresMajor(running) != postgresMajor(cluster) {
		return ""
	}
	return running
}

// effectiveImage is the Cluster's spec.image, or the default.
func effectiveImage(cluster *postgresv1alpha1.Cluster) string {
	return cmp.Or(cluster.Spec.Image, DefaultPostgresImage)
}
