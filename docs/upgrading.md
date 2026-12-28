# Upgrade Notes

pgop's API is `v1alpha1`: fields and behaviour still change between minor
releases, without conversion webhooks or compatibility shims. This page lists
every change that can break an existing installation, a manifest or a client,
by the release that introduced it, and what to do about it. The user-guide
pages have the details; the per-release notes are on the
[GitHub releases](https://github.com/ruckc/pgop/releases) page.

Upgrading across several releases applies all the notes in between. See
[Upgrading the operator](#upgrading-the-operator) for how to do it. Helm
installs the CRDs on first install but never upgrades them.

## Upgrading the operator

The commands assume the default release name `pgop` in the namespace
`pgop-system`. Adjust them if yours differ.

1. **Read the notes below** for every release you cross. Back up each
   Cluster first.
2. **Stop the operator** so that nothing reconciles while the CRDs and your
   manifests change. The databases keep running:

    ```bash
    kubectl -n pgop-system scale deploy/pgop --replicas=0
    ```

3. **Apply the new CRDs yourself.** `helm upgrade` never touches the chart's
   `crds/` directory. Without this step the API server keeps the old schema
   and drops the new fields:

    ```bash
    rm -rf ./pgop-chart
    helm pull oci://ghcr.io/ruckc/charts/pgop --version <version> --untar -d ./pgop-chart
    kubectl apply --server-side --force-conflicts -f ./pgop-chart/pgop/crds/
    ```

4. **Make the manifest changes the notes call for** (for example a
   Cluster's `rolePolicy`). Do this now, while the new fields exist and
   before the new operator acts on the old values.
5. **Upgrade the chart.** The chart changes the image and the RBAC together.
   Never bump only the Deployment image: newer operators need permissions
   that the old ClusterRole lacks, and crash-loop without them.

    ```bash
    helm upgrade -i pgop ./pgop-chart/pgop --namespace pgop-system --force-conflicts
    ```

    Helm 4 applies server-side. `--force-conflicts` lets the chart take
    `spec.replicas` back from `kubectl scale` (to `replicaCount`, default 1)
    and override any field edited by hand. Helm 3 merges client-side and
    has no such flag: leave it out there.

### Moving a `helm template | kubectl apply` install to Helm

If the operator was installed by piping `helm template` into `kubectl apply`,
there is no Helm release. The objects carry the chart's names and its
`app.kubernetes.io/managed-by: Helm` label, but `helm upgrade -i` refuses
to take them over until they are also annotated for the release.

With Helm 4 the upgrade then needs `--force-conflicts`, as in step 5. The
kubectl field managers (`kubectl-client-side-apply`, or `kubectl` for
`--server-side`) still own the labels, the ClusterRole rules and the
Deployment image, so the apply fails on those conflicts without it. In
practice `--dry-run=server` passed even though the real upgrade hit these
conflicts, so don't rely on it here.

```bash
for r in deployment/pgop serviceaccount/pgop role/pgop-leader-election rolebinding/pgop-leader-election; do
  kubectl -n pgop-system annotate $r meta.helm.sh/release-name=pgop meta.helm.sh/release-namespace=pgop-system --overwrite
done
for r in clusterrole/pgop-manager clusterrolebinding/pgop-manager; do
  kubectl annotate $r meta.helm.sh/release-name=pgop meta.helm.sh/release-namespace=pgop-system --overwrite
done
helm upgrade -i pgop ./pgop-chart/pgop --namespace pgop-system --force-conflicts
```

Use the same release name and namespace that `helm template` was given, so
that the object names and the leader-election lease stay the same. A failed
attempt changes nothing. It only leaves a `failed` release revision, which
the next successful upgrade replaces.

### Installs from `make deploy`

Don't adopt these. kustomize gives the objects other names
(`pgop-controller-manager`, `pgop-manager-role`, …) and labels them
`managed-by: kustomize`. Annotating the chart's names would miss them, and
`helm upgrade -i` would then start a second Deployment next to the first.

Don't use `make undeploy` either: it renders `config/default`, which
includes the CRDs and the `pgop-system` namespace. Deleting the CRDs deletes
every Cluster, Role and Database.

Instead, run steps 1–4 (in step 2 the Deployment is
`pgop-controller-manager`), delete only the operator's own objects by name,
and install the chart fresh with step 5:

```bash
kubectl -n pgop-system delete --ignore-not-found \
  deployment/pgop-controller-manager serviceaccount/pgop-controller-manager \
  service/pgop-controller-manager-metrics-service \
  role/pgop-leader-election-role rolebinding/pgop-leader-election-rolebinding
kubectl delete --ignore-not-found \
  clusterrolebinding/pgop-manager-rolebinding clusterrolebinding/pgop-metrics-auth-rolebinding \
  clusterrole/pgop-manager-role clusterrole/pgop-metrics-auth-role clusterrole/pgop-metrics-reader
```

The kustomize admin, editor and viewer ClusterRoles (`pgop-cluster-admin-role`
and similar) grant access to pgop's resources to whoever you bound them to.
Keep them if you use them, or delete them as well.

## Requirements

- **Kubernetes 1.27 or later** (documented minimum since v0.5.0). The CRDs
  use CEL validation rules (`x-kubernetes-validations`), immutable fields
  need transition rules, `storage.retainPolicy: Delete` uses the StatefulSet
  `persistentVolumeClaimRetentionPolicy` (beta and on by default since 1.27),
  and streaming replicas were built against 1.27+. On Kubernetes older than
  1.30 there is no CRD validation ratcheting: an object stored before a rule
  became stricter cannot be updated at all (not even to remove its finalizer)
  until the offending value is fixed. Fix such values **before** upgrading.
- **PostgreSQL 16, 17 and 18** are tested (the end-to-end suite runs on 18;
  pgop's Postgres+pgBackRest images exist for 16, 17 and 18). PostgreSQL 14
  and 15 are not a priority: most features work, but some need newer servers
  (membership `inherit`/`set` options: 16+; `parameterGrants`: 15+;
  `MAINTAIN`: 17+), and they are not covered by the test suite.

## Unreleased: schema grants on pg_cron's schema

- `extensions[].grants[].schema` of an extension installed in `public`, a
  system schema or a schema `spec.schemas` lists, whose scripts created one
  schema, now applies to that schema, `USAGE` only (pg_cron is installed in
  `pg_catalog` and creates `cron`). Such grants were refused with
  `ExtensionGrantNotAllowed` before. See
  [Grants on extension objects](user-guide/databases.md#grants-on-extension-objects).
- A recorded extension schema grant whose schema changed (an extension moved
  with `ALTER EXTENSION ... SET SCHEMA`) is now revoked on the old schema;
  before, it stayed granted there.
- No CRD fields change (descriptions only). An earlier pgop refuses such
  grants again: after a downgrade it revokes what it recorded on `cron` and
  reports `ExtensionGrantNotAllowed` until the grant leaves the spec.

## v1.10.0: image pull policy and pull secrets

- New optional Cluster fields `imagePullPolicy` (`Always`, `IfNotPresent`,
  `Never`) and `imagePullSecrets`, for registries that need them on the pod
  templates themselves, such as enzarb.io. See
  [Private registries](user-guide/clusters.md#private-registries).
- **Existing Clusters do not restart**: without the fields pgop writes the
  same pod templates as before (a test compares them with v1.8.0's), and it
  never changes a pull policy or pull secrets it did not set itself (it
  records what it set in the StatefulSet annotations
  `pgop.ruck.io/image-pull-policy` and `pgop.ruck.io/image-pull-secrets`).
  Setting either field on a Cluster restarts its pods once if that changes
  them, and so does removing it again.
- **Before downgrading to an earlier pgop, remove both fields** from your
  Clusters and let them reconcile. An earlier pgop does not know them: it
  rewrites the backup CronJobs without the pull secrets (which a registry
  policy such as enzarb.io's then refuses) and leaves the StatefulSet as it
  is.

## v1.9.2: a logical Restore only into a Database of its Cluster

- A logical Restore whose `databaseRef` is a Database of another Cluster than
  its `clusterRef` now fails without starting a Job. Before, it ran
  `pg_restore --clean` against the database **of that name on `clusterRef`**,
  replacing it, whichever Cluster the Database belonged to.
- It also needs a Database that manages its PostgreSQL database on
  `clusterRef`. One recorded on an earlier Cluster of the same name, or being
  deleted, fails at once. One that has not recorded its database yet (created
  with the Restore, or upgraded from an older pgop and not reconciled since)
  is waited for, as are a BackupRun still running and referenced objects not
  found yet: the Restore stays `Pending` for up to 15 minutes from its
  creation, then fails. A Database pgop refuses (`DatabaseNotManaged`, a
  duplicate `databaseName`) never qualifies.
- A logical Restore that failed before its Job was created now stays failed.
  Before, any later reconcile (a resync, an operator restart) built the Job
  again, so an old Restore could run `pg_restore --clean` long after, once
  what stopped it had changed. To retry, create a new Restore. An API error
  no longer fails a Restore; it is retried.
- A Role or Database that creates its PostgreSQL role or database now saves
  that record in its status right away. Before, a failed status write at the
  end of that first reconcile left the new object unrecorded, and every later
  reconcile reported `RoleNotManaged` or `DatabaseNotManaged` ("already exists
  and this resource did not create it") until it was listed in the Cluster's
  `rolePolicy.adoptableRoles` or `adoptableDatabases`. **A Role or Database
  already stuck that way stays stuck after the upgrade**: list it in
  `adoptableRoles` / `adoptableDatabases` (check first that the object is
  the one pgop created for it), let it reconcile, then remove the entry.
  Even now, an operator crash in the instant between `CREATE DATABASE` and
  saving the record can leave a new database unrecorded, with the same
  remedy.
- No pod template changes: nothing restarts on install.

## v1.9.1: a Database's owner must be a Role of its Cluster

- A Database whose `spec.owner` names a Role of **another** Cluster is now
  refused (`Ready` false, reason `OwnerOnOtherCluster`). Before, pgop accepted
  it, made that Role's PostgreSQL name the owner, and copied **that Role's
  password** into the Database's credentials Secret with this Cluster's host.
  Create a Role for the Database's Cluster and name it in `spec.owner`.
- pgop now deletes the credentials Secrets a Database wrote for a Role of
  another Cluster, also when `spec.owner` has since changed. Pods that read
  such a Secret (`secretKeyRef`, `envFrom`, a volume) can't start again until
  they use the right Secret. To find them before upgrading, list Secrets
  named `<database>-<role>-credentials` whose controller is a Database and
  whose Role is on another Cluster than that Database.
- If such a Secret existed, everyone who could read Secrets in the namespace
  could read the other Role's password: rotate it, for example with
  `kubectl annotate role <role> pgop.ruck.io/rotate-password="$(date +%s)" --overwrite`
  (see [Password rotation](user-guide/roles.md#password-rotation)), or by changing its `passwordSecretRef`.
- A Database no longer overwrites a Secret with the name of its credentials
  Secret that it does not control (for example a Role's Secret
  `<cluster>-<role>-credentials` when the Database is named like the Cluster):
  it reports `CredentialsSecretConflict` instead.
- No pod template changes: nothing restarts on install.

## v1.9.0: image tags checked against the major version

- **Existing Clusters do not restart**: the pod templates are unchanged (a
  test compares them with v1.8.0's), and only the status gains a condition.
- pgop now refuses a pod image whose tag names another PostgreSQL major
  version than the data's: on a new Cluster, and on an existing one when the
  image changes (for example `pgvector/pgvector:pg18-trixie` to `pg19-trixie`
  with `postgresMajorVersion: 18`, or `postgres:16` to `postgres:17`). The
  StatefulSet is left as it is, and the Cluster is not ready (its Roles and
  Databases wait) until the spec is set back. Before, the pods restarted on
  the new version, which refused to start on the data: the database was down.
- A pod image that does not change is never refused, so a Cluster that runs
  keeps running, and setting `spec.image` back on a Cluster whose pods
  crash-loop is always applied. Physical backups run pgop's image of
  `postgresMajorVersion` whatever `spec.image` says, so changing `spec.image`
  alone does not change their pods.
- pgop reads the version from a `pgNN` part of any tag, and from the start of the
  tag of `postgres`, `postgresql`, `postgis` and `pgop-postgres` images. Before,
  only `postgres` and `pgop-postgres` images of new Clusters were checked. **A new
  Cluster with an image such as `timescale/timescaledb:2.17.2-pg18` and no
  `postgresMajorVersion` is now refused**: pgop read PostgreSQL 2 from it. Set
  `postgresMajorVersion`.
- A new condition, `ImageMatchesMajorVersion`, reports the check. A tag that
  names no version (a digest, `latest`, a custom tag) gives `Unknown`
  (`VersionUnknown`) with a Warning event, and the Cluster runs as before. A
  Cluster whose `postgresMajorVersion` contradicts the image it runs gets
  `VersionMismatch` and is left as it is.
- See [Moving to a new major version](user-guide/clusters.md#moving-to-a-new-major-version)
  for the supported path (a new Cluster, dump and restore).

## v1.8.0: no ServiceAccount token in database pods

- The password-sync `postStart` hook retries when PostgreSQL goes away while
  it runs. On a new Cluster's first start it could catch the temporary
  server the image runs during `initdb`, fail, and make the kubelet restart
  the container once (event `FailedPostStartHook`).
- PostgreSQL pods, and the backup and restore Jobs, no longer mount a
  ServiceAccount token (`automountServiceAccountToken: false`). Nothing pgop
  runs in them used it. **Check for sidecars injected into the namespace
  that authenticate with the pod's default token**, for example the Vault
  Agent injector with Kubernetes auth: they stop working after the
  restart. IRSA and EKS Pod Identity inject their own token and keep
  working.
- **Every existing Cluster restarts once** after the upgrade, because its pod
  template changes (both changes above, in one restart). Its database is unavailable while the primary's pod
  restarts: typically a minute or two, longer if the volume has to move
  to another node (detaching and attaching a block volume can take
  several minutes) or PostgreSQL replays WAL. With replicas the
  StatefulSet restarts the standbys first and the primary last; pgop does
  not switch over first, so writes stop while the primary restarts.
- The Clusters restart **one at a time**: the operator changes the next
  Cluster's StatefulSet only once the previous one's pods are all updated
  and ready (or after 15 minutes, so a Cluster whose pods never get ready
  does not hold up the others). A Cluster whose StatefulSet changes for
  another reason at the same time takes the change along without waiting.
  If the operator restarts meanwhile, the next Cluster goes at once. With
  many Clusters the whole upgrade takes about their number times one
  rollout. A Cluster that restarts for a parameter or TLS change while it
  waits gets both changes in that restart.

See [Pod security](user-guide/clusters.md#pod-security).

## v1.7.0: backup schedules as RFC 5545 rules

- Backups take their schedules as RFC 5545 recurrences (`DTSTART;TZID=...` and
  `RRULE:...`) in the new fields `spec.scheduleRule`,
  `spec.physical.fullScheduleRule` and `spec.physical.incrementalScheduleRule`.
  pgop writes them to the CronJobs with the rule's time zone. **Apply the new
  CRDs** (step 3 above): with the old ones the API server drops the new fields
  and the Backup keeps its cron schedule.
- The cron fields `spec.schedule`, `spec.physical.fullSchedule` and
  `spec.physical.incrementalSchedule` are deprecated. They keep working, and
  existing Backups and their CronJobs do not change.
- The CRD no longer fills in `physical.fullSchedule` (`0 2 * * 0`) and
  `physical.incrementalSchedule` (`0 2 * * 1-6`) on new Backups. The
  operator applies the same defaults, so the CronJobs are the same; only the
  stored Backup no longer shows them.
- **Downgrading** to an older operator turns a Backup with a rule back into
  the default (or deprecated cron) schedule, in the kube-controller-manager's
  time zone, and leaves CronJobs that wait for their rule's first run
  suspended for good (`kubectl get cronjob -o yaml` shows the annotation
  `pgop.ruck.io/held-until`): resume them yourself.

See [Backups → Schedules](user-guide/backups.md#schedules).

## v1.6.0: PostgreSQL 16 and 17 without root

- New PostgreSQL 16 and 17 Clusters keep their data in `/var/lib/postgresql/data/pgdata`
  instead of at the volume's root, and run without the root `volume-permissions`
  init container, so they work under the `restricted` Pod Security Standard.
  `status.dataLayout` is `Subdirectory` for them, and their PVCs carry the
  annotation `pgop.ruck.io/data-layout: Subdirectory`. The volume's root must be
  writable for the pod's group (`fsGroup`) or for everyone, as PostgreSQL 18
  already needs. Storage that hands out a root-owned directory and ignores
  `fsGroup` cannot start a new 16 or 17 Cluster any more.
  New 16 and 17 Clusters on such storage need the annotation
  `pgop.ruck.io/data-layout: VolumeRoot`, which keeps the old layout.
- **Existing Clusters do not change and do not restart.** Their StatefulSet
  decides the layout. A Cluster recreated on a retained volume keeps the layout
  recorded on its PVC (none: the volume's root, with the root container).
- New Clusters run a `data-layout-check` init container (non-root, no
  capabilities). It stops the pod if the volume holds data where the pod does
  not look for it, for example 16 or 17 data on a new PostgreSQL 18 Cluster.
  Existing PostgreSQL 18 Clusters do not get it, unless their StatefulSet is
  recreated (for example after `kubectl delete sts --cascade=orphan`): their
  pods then restart once to add it.
- **A change of the PostgreSQL major version that moves the data directory**
  (16 or 17 to 18 or later, and back) **is refused** on an existing Cluster,
  which keeps running unchanged until the spec is set back; pgop does nothing
  else for it meanwhile. Before, the pods were moved to the
  new version's data directory and either refused to start or started an empty
  database. A new PostgreSQL 18 Cluster on a retained volume that holds 16 or
  17 data in the subdirectory is refused too.
- **Downgrading below this release is not supported** once a PostgreSQL 16 or
  17 Cluster has been created with it: an older operator moves its data
  directory back to the volume's root, and the pods stop starting (the data
  stays on the volume).
- A new `PodSecurityRestricted` condition on every Cluster says whether its pods
  need a root container and why.
- A new Cluster whose `spec.postgresMajorVersion` contradicts the major version in
  the image tag (for example 17 with the default `postgres:18`) is refused with
  a clear error. Before, it ran the image's version in the other version's
  layout. Only images named `postgres` or `pgop-postgres` are compared: others
  tag their own version. Clusters with data on their volume are not checked.

See [Pod security](user-guide/clusters.md#pod-security).

## v1.5.0: growing the storage

- `spec.storage.size` now applies to existing Clusters. **If you raised it
  earlier, when that had no effect, the volumes are expanded after the
  upgrade.** Compare it with the PVCs first if you don't want that. The PVCs of
  a StorageClass that does not allow expansion stay as they are.
- Every Cluster gets a `StorageSizeApplied` condition. It is `False` (with a
  Warning event) when the volumes cannot have the size of the spec, also when
  the spec is smaller than the volume.
- The defaults of `max_slot_wal_keep_size` (replicated Clusters) and
  `archivePushQueueMax` (physical backups) are now a quarter of the size the
  volume really has, not of `spec.storage.size`. Only Clusters where the two
  differ are affected, and their pods may restart once. If the spec is larger and the
  StorageClass or a quota does not allow the expansion, the limits get smaller: a standby that is
  further behind must then be re-cloned, and WAL still waiting to be archived
  beyond the limit is dropped. Check both before the upgrade, or set the two
  values yourself. If the storage driver fails to expand the volume, the limits
  stay as they were.
- A standby's volume is expanded to the size of the primary's if it is smaller.

See [Growing the storage](user-guide/clusters.md#growing-the-storage).

## v1.4.0: column grants

- New, opt-in: `objectGrants` entries of kind `column` grant on some columns of
  a table instead of the whole table. See
  [Databases → Granting on columns](user-guide/databases.md#granting-on-columns).
  An older CRD rejects the kind. An older operator refuses it, and changes no
  object grants of that Database until the entry is gone.
- **Before you go back to an older release**, remove the entries of kind
  `column` and wait until `status.managedColumnGrants` is empty: an older
  operator does not revoke the column privileges, and forgets they were pgop's.
- When pgop revokes a privilege on a table, the role now keeps the same
  privilege on single columns where it was granted outside pgop (PostgreSQL
  takes both). One that is
  left on a role can now hold up deleting its Role (`RoleDropBlocked`), as
  every other privilege granted outside pgop does.

## v1.3.0: pgBackRest 2.60.1, distroless operator image

- **Clusters with physical backups restart once.** The operator moves to
  pgBackRest 2.60.1 (from 2.59.3). It now uses the
  `pgop-postgres:<major>-2.60.1` image and runs the Jobs with
  `pgop-pgbackrest:2.60.1`. pgBackRest requires the same version on both
  ends of its protocol. Until a Cluster's pod has restarted on the new
  image, a backup Job that talks to its 2.59.3 sidecar fails, and the next
  scheduled backup succeeds. Repositories are compatible in both
  directions, so nothing needs migrating. Clusters without physical backups
  are not restarted.
- **Backups with bad page checksums can't be restored.** With pgBackRest
  2.60, a restore fails when a restored file has an invalid page checksum.
  Backups, and the expiry pgop runs after each backup, still only warn. See
  [Backups → Retention](user-guide/backups.md#retention).
- **Custom images** (`spec.physical.image`, or a Cluster image with
  `postgresImageIncludesPgbackrest`) must contain pgBackRest 2.60.1.
- **`pgop-postgres` no longer contains `gosu`**, so the image can't be
  started as root outside pgop (for example `docker run` without `-u`).
  Start it with `-u 999:999`. pgop always runs it as a non-root user.
- **The operator image is distroless** (`gcr.io/distroless/static-debian13`,
  non-root) instead of `debian:stable-slim`. It has no shell, so
  `kubectl exec` into the operator pod no longer works. Use
  `kubectl debug` with an ephemeral container instead.

## v1.1.0: read-only root filesystem, probes, configurable UID/GID

- **Every Cluster's pods restart once on this upgrade.** The PostgreSQL
  container (and the pgbackrest sidecar) now run with a read-only root
  filesystem, with `emptyDir` volumes for `/var/run/postgresql` and `/tmp`.
  The probes changed (below), and on PostgreSQL 16 and 17 the
  `volume-permissions` init container's script and environment changed too.
  Single-instance Clusters are down for the restart of their only pod. Plan
  a maintenance window if that matters.
- **More tolerant probes.** The `pg_isready` probes had a 1s timeout, and a
  liveness probe restarted the server after 30s of failures. Under sandboxed
  runtimes (gVisor) or on busy nodes, the exec alone could exceed 1s, and
  kubelet restarted healthy servers. Now every probe has a 5s timeout. A
  startup probe allows up to 30 minutes for `initdb` and crash recovery.
  Liveness restarts the server only after a minute of failures, and
  readiness marks the pod unready after 30s.
- **Custom images** must not write outside the data volume,
  `/var/run/postgresql` and `/tmp` (the official images do not).
- New, opt-in: `spec.podSecurity.runAsUser` / `runAsGroup` (default
  999:999). See [Clusters → Pod security](user-guide/clusters.md#pod-security).

## v1.0.0: schema owners follow the grantee policy

- **`schemas[].owner` is checked like a grantee.** It must be a role managed
  by a Role of the Cluster or listed in the Cluster's
  `rolePolicy.allowedExistingRoles`, and never a superuser, `postgres`,
  `none`, a `pgop_*` or `pg_*` role, or `PUBLIC`. A schema with a refused
  owner is not created and not re-owned, and the Database reports
  `GranteeNotAllowed` (other schemas still reconcile). The CRD also rejects
  reserved names in new or updated objects and limits the name to 63
  characters. Existing Databases whose schema owner is an unmanaged role
  start reporting `GranteeNotAllowed`: add the role to `allowedExistingRoles`
  or manage it with a Role.

## v0.19.2: recovery-aware password-sync hook

- **Every Cluster's pod restarts once on this upgrade.** The password-sync
  postStart hook changed for all Clusters: it now skips an instance in
  recovery instead of failing (which crash-looped a point-in-time restore),
  and it no longer passes the password on the command line or in logged SQL
  (psql reads it from the environment). The pod template changes, so the
  StatefulSet restarts its pods once after the operator upgrade, standbys
  first and the primary last. Clusters that currently have neither standbys
  nor a physical Backup (single instance) are down for the restart of their
  only pod. Plan the upgrade for a maintenance window if that matters.
- **Editing the operator password restarts the primary.** A primary that
  rejects the operator password (`28P01`) is now restarted so the hook syncs
  the password on every Cluster, also without standbys (without standbys:
  once the pod has been ready for 2 minutes, never while a physical Restore
  stopped the Cluster). Changing `password` in `<cluster>-credentials` by
  hand therefore restarts the primary. See
  [Changing the operator password](user-guide/clusters.md#changing-the-operator-password)
  and
  [Restores and the password-sync hook](user-guide/replication.md#restores-and-the-password-sync-hook).

## v0.19.0: object grants and default privileges

New, opt-in: `Database.spec.schemas[].objectGrants` and
`schemas[].defaultPrivileges` (see
[Databases: Object Grants](user-guide/databases.md#object-grants)). Nothing
changes for Databases that do not use them.

- **Role deletion** now also revokes the object grants and default
  privileges the Cluster's Databases recorded for the role (never
  `DROP OWNED`). Privileges on tables granted by hand still block
  `DROP ROLE` (`RoleDropBlocked`), as before.
- **Ledger caps:** `status.managedObjectGrants` holds at most 4096 entries
  (one per object and grantee, about 512 KiB) and
  `status.managedDefaultPrivileges` 2048. A change that would exceed a cap
  grants nothing new for that kind (`TooManyGrants`, all or nothing) while
  revokes still run. For large schemas grant to one group role and make the
  login roles its members.
- `"*"` selects at most 5000 objects per kind and schema
  (`TooManyObjects`; nothing is granted or revoked there).

## v0.18.0: extensions

See [Databases: Extensions](user-guide/databases.md#extensions).

- **Untrusted extensions** (installed because the Cluster's
  `rolePolicy.allowedExtensions` lists them) are only installed or updated
  in a schema owned by a superuser that only superusers can write to. Without
  `schema` they go to `public`, which the database owner owns, so a Database
  with an `owner` now reports `ExtensionSchemaNotAllowed`: set `schema` to a
  new schema (pgop creates it, owned by the operator). Extensions that are
  already installed are not touched until they are updated.
- **Any extension** is refused in a schema `PUBLIC` or another role can
  create in, notably `public` on PostgreSQL 14 and older (revoke with
  `publicPrivileges.publicSchemaCreate: false`).
- **`version` is enforced** on installed extensions: a different version is
  updated with `ALTER EXTENSION ... UPDATE TO`, a lower one is refused
  (`ExtensionDowngradeNotAllowed`). It used to be ignored.
- Schemas are created before extensions are installed;
  `status.installedExtensions` only lists the spec's extensions that are
  installed (details in `status.extensions`).
- Extensions installed before v0.18 are not recorded as created by pgop, so
  `dropOnRemoval` never drops them.

## v0.17.0: grant tracking, grantee policy, PUBLIC

See [Databases: What pgop tracks](user-guide/databases.md#what-pgop-tracks).

- **Schema grants are tracked and revoked.** A privilege, grant or whole
  `schemas[]` entry removed from the spec is revoked (the schema is never
  dropped), with `CASCADE` for grant options pgop added. There is no opt-out.
  The first reconcile after the upgrade records the declared grants without
  revoking anything.
- **Only what pgop adds is tracked.** Privileges the grantee already held
  (PostgreSQL defaults, the owner's own, grants made by hand, and schema
  grants made by earlier pgop versions) are not recorded and never revoked.
  The SQL to find such privileges is in
  [Databases: upgrade](user-guide/databases.md#upgrade-breaking-changes).
- **Ledger format: `grantOptions` replaces `withGrantOption`** in
  `status.managedGrants`, `managedSchemaGrants` and
  `Role.status.managedParameterGrants`. Ledgers written by earlier versions
  are still read (`withGrantOption: true` counts as the grant option for all
  recorded privileges, and those entries, including PostgreSQL defaults they
  recorded, are revoked when they leave the spec); new entries use
  `grantOptions`. Tools that read the status must switch fields. The spec
  field `withGrantOption` is unchanged.
- **Grantees are checked** (`GranteeNotAllowed`, and revoked if pgop
  recorded granting them): grantees must be `PUBLIC`, roles managed by a Role
  of the same Cluster, or roles listed in the Cluster's
  `rolePolicy.allowedExistingRoles`; never superusers. The API server rejects
  `postgres`, `none`, `pgop_*`, `pg_*`, a lower-case `public`, and
  `withGrantOption` for `PUBLIC`. Write `PUBLIC` in upper case.
- **Existing schemas are only re-owned and granted on when the Database
  manages them** (`SchemaNotManaged` otherwise): schemas it created, and
  existing ones owned by a non-superuser that is the schema's declared
  `owner`, the database's declared owner, or `pg_database_owner`. In
  particular, a database **adopted without `spec.owner`** keeps its previous
  owner, whose schemas are not taken over: declare `owner` (a Role) on such a
  Database. A schema without a declared `owner` is now created owned by the
  database owner (was: the operator); on a Database without `owner`, such a
  schema removed from `schemas` and added back later reports
  `SchemaNotManaged`.
- **Ledger caps:** `managedGrants` 512 entries, `managedSchemaGrants` 2048,
  `managedParameterGrants` 512. Over the cap nothing more of that kind is
  granted (`TooManyGrants`); revokes still run.
- `schemas` names must be unique (at most 64) and each schema's `grants`
  lists a role at most once (at most 16).
- New: `publicPrivileges` to revoke PostgreSQL's default `PUBLIC` privileges.

## v0.16.0: Role settings, placeholder policy

- **Custom placeholder settings need the Cluster's opt-in.** Database
  `settings` (and the new Role `settings` / `databaseSettings`) only set a
  parameter the server does not know (`myapp.tenant`) when the Cluster lists
  its namespace in `rolePolicy.allowedSettingPrefixes`. Existing placeholder
  settings are refused (`SettingNotAllowed`) **and reset** until the Cluster
  lists their namespace. Add the prefixes to the Cluster before upgrading.
  Extension namespaces (`plperl`, `plpgsql`, `postgis`, `auto_explain`,
  `pg_stat_statements`, `pgaudit`, `cron`, ...) can never be listed. See
  [Databases: which parameters may be set](user-guide/databases.md#which-parameters-may-be-set).

## v0.15.0: role privilege policy

Role and Database writers are no longer superuser-equivalent; widening what
they get needs the Cluster's `spec.rolePolicy`. See
[Clusters: Role Policy](user-guide/clusters.md#role-policy) and
[Roles: upgrade](user-guide/roles.md#upgrade-breaking-changes).

- **`Role.spec.superuser` is removed.** The API server rejects it (strict
  field validation) or drops it. Every managed role is `NOSUPERUSER`; a role
  an earlier pgop made superuser is demoted on its next reconcile.
- **`createRole`, `replication`, `bypassRLS`** need the Cluster's
  `rolePolicy.allowedAttributes`. Otherwise the Role reports
  `RolePolicyViolation` and the role is altered to `NOCREATEROLE
  NOREPLICATION NOBYPASSRLS` (none of them).
- **Memberships are checked**: predefined `pg_*` roles need
  `rolePolicy.allowedPredefinedRoles`; roles no Role of the Cluster manages
  need `rolePolicy.allowedExistingRoles`; superuser roles, `postgres`,
  `pgop_*` and the server-file roles are never allowed. Forbidden
  memberships pgop granted are **revoked** on the next reconcile.
- **No more taking over existing roles and databases.** A Role or Database
  only manages the object its status records (or one it creates); an
  existing role or database is left alone (`RoleNotManaged`,
  `DatabaseNotManaged`) unless a Cluster editor lists it in
  `rolePolicy.adoptableRoles` / `adoptableDatabases`. Objects an earlier pgop
  created and recorded keep working and get a signed ownership marker
  (`COMMENT ON ROLE/DATABASE`). Of two resources with the same PostgreSQL
  name, the later one reports `DuplicateRoleName` / `DuplicateDatabaseName`.
  A Role or Database re-created without its status (from Git after a
  restore, or after the Cluster was re-created) needs the allowlist once.
- **Reserved names:** `roleName` must not start with `pgop_` or `pg_` and
  must not be `postgres`; a Role named `postgres` must set `roleName`, and a
  Database named `postgres`, `template0` or `template1` must set
  `databaseName`.
- **`passwordSecretRef` cannot name a Secret pgop manages** (such as
  `<cluster>-credentials`) or a Cluster's TLS Secret
  (`RolePolicyViolation`).
- **`parameterGrants`** only accept `user`- and `superuser`-context
  parameters (and placeholders); `lo_compat_privileges` joins the denylist
  of `parameterGrants` and `settings`.
- **Extensions:** only trusted extensions, or those in
  `rolePolicy.allowedExtensions`, are installed (`ExtensionNotAllowed`).
  Without `schema`, extensions go to their control file's schema or
  `public`, no longer to the first schema of the database's `search_path`.
  Extension names must match `[A-Za-z0-9_-]` (at most 63 characters).
- **System schemas** (`pg_*`, `information_schema`) are rejected in
  `Database.spec.schemas`.

## v0.14.0: physical backups and restores

- Physical (pgBackRest) backups and restores work end to end. While a
  physical Backup names a Cluster, the official `postgres:<major>` image is
  swapped for pgop's Postgres+pgBackRest image (bare `16`/`17` tags only with
  `physical.acceptImageSwap: true`), adding or removing the Backup restarts
  the pods once, and pgop's image is kept after the Backup is removed. See
  [Backups: Images](user-guide/backups.md#images).
- **Physical restores need the Cluster's confirmation**: the annotation
  `pgop.ruck.io/allow-restore: <restore>` (or `<restore>/<uid>`, required
  once the Cluster had a physical restore). Never keep it in Git. See
  [Restores: Confirmation](user-guide/restores.md#confirmation).
- Physical S3 endpoints must be `https://` (the Backup is `Invalid`
  otherwise).

## v0.13.0: streaming replicas

- `wal_level`, `max_wal_senders`, `max_replication_slots`, `hot_standby`,
  `primary_conninfo` and `primary_slot_name` are reserved in
  `Cluster.spec.parameters` (rejected by the API server). Remove them from
  your Clusters before upgrading.
- `pgop_replicator` is a reserved role name.
- Single-instance Clusters are not restarted by the upgrade; the first
  scale-up from 1 restarts the primary once.

## v0.12.0: database grants and settings

- **Schema privileges are validated.** `schemas[].grants[].privileges` only
  accepts `USAGE`, `CREATE`, `ALL` and `ALL PRIVILEGES` (any case, at most 8
  entries of at most 32 characters); earlier versions passed the values into
  `GRANT` unchecked. Anything else (`SELECT`, ...) makes the Database
  invalid. On Kubernetes older than 1.30 such an object cannot be updated
  until it is fixed: correct it before upgrading. Table privileges are now
  available as `objectGrants` (v0.19.0).
- An empty `search_path` / `temp_tablespaces` value is rejected.

## v0.11.0 / v0.11.1: parameters, password hardening

- `Cluster.spec.parameters`: adding the first parameter (or removing the last
  one) restarts the pod once; Clusters without parameters are untouched.
  `archive_mode`, `archive_command`, `archive_library`, `restore_command`,
  the listen, port and file-location parameters, the include directives, and
  `ssl`, `ssl_cert_file`, `ssl_key_file` and `ssl_min_protocol_version` are
  reserved (other `ssl_*` settings, such as `ssl_ciphers`, may be set).
- `Role.status.passwordHash` is deprecated and cleared; the password
  fingerprint lives in the `pgop.ruck.io/password-fingerprint` annotation of
  the credentials Secret. Passwords are sent as SCRAM-SHA-256 verifiers. A
  password edited into a credentials Secret (or a `passwordSecretRef` value)
  must be the plaintext, valid UTF-8 and not a hash
  (`PasswordSecretInvalid`).

## v0.10.0: passwordSecretRef honored

- **`Role.spec.passwordSecretRef` is now honored** (it used to be accepted and
  ignored). Roles that set it switch to the referenced password immediately
  after the upgrade; applications using the old generated password fail on
  their next connection. A missing Secret or key makes the Role
  `Available=False` (`PasswordSecretNotFound`). List affected Roles before
  upgrading: see [Roles: upgrade notes](user-guide/roles.md#upgrade-notes).

## v0.7.0: structured memberships

- **Removed memberships are revoked.** pgop records the memberships it grants
  (`status.managedMemberships`) and revokes those removed from
  `memberships`/`memberOf`. Set `revokeRemovedMemberships: false` to keep the
  old grant-only behaviour (a transitional opt-out). `memberOf` is
  deprecated: move entries to `memberships` (see
  [Roles: deprecated memberOf](user-guide/roles.md#deprecated-memberof)).

## v0.6.0: roleName / databaseName

- New optional `Role.spec.roleName` and `Database.spec.databaseName`; both are
  immutable once set (or unset). `pg_dump`/`pg_restore` Jobs read the
  database name from `PGDATABASE`.

## v0.5.0: storage retention

- `storage.retainPolicy` (`Retain`, the default, or `Delete`). The minimum
  Kubernetes version is documented as 1.27.

## v0.4.9: false values honored

- `Role.spec.login`, `inherit`, `connectionLimit` and
  `Backup.spec.retention.disabled` are pointers in the Go API (a break for
  programs importing `api/v1alpha1`; use `IsLogin()`, `IsInherit()`,
  `GetConnectionLimit()`). `login: false`, `inherit: false` and
  `connectionLimit: 0` used to be lost (the role stayed `LOGIN`/`INHERIT`):
  Roles affected before the upgrade keep the wrong value stored, so
  **re-apply** their manifests. `NOLOGIN` roles no longer get a generated
  password or credentials Secret (existing Secrets are not deleted).
