# Clusters

A Cluster resource represents a PostgreSQL primary, optionally with streaming
read replicas, managed by the operator.

## Overview

The Cluster controller:

1. Creates a Kubernetes Secret with auto-generated credentials
2. Deploys a StatefulSet running PostgreSQL (pod `<cluster>-0` is the primary)
3. Creates the Service `<cluster>` for read-write connections, which only ever
   routes to the primary, and, with `replicas` > 1, the Service
   `<cluster>-ro` for read-only connections to the standbys
4. Manages persistent storage for data

See [Replication](replication.md) for read replicas.

## Example

```yaml
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: production-db
  namespace: databases
spec:
  image: postgres:18
  replicas: 1
  port: 5432
  storage:
    size: 100Gi
    storageClassName: fast-ssd
  resources:
    requests:
      memory: "1Gi"
      cpu: "500m"
    limits:
      memory: "4Gi"
      cpu: "2"
```

## Spec Reference

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `image` | string | `postgres:18` | PostgreSQL container image |
| `imagePullPolicy` | string | Kubernetes default | `Always`, `IfNotPresent` or `Never`, for the containers of the PostgreSQL pods and the backup and restore Jobs. See [Private registries](#private-registries) |
| `imagePullSecrets` | list | - | Pull Secrets (`- name: <secret>`) set on every pod template pgop writes for the Cluster. See [Private registries](#private-registries) |
| `replicas` | int | `1` | Number of instances, 1-10: one primary plus asynchronous streaming standbys. See [Replication](replication.md) |
| `port` | int | `5432` | PostgreSQL listen port |
| `storage.size` | string | `1Gi` | PVC size (e.g., "10Gi"). Can be raised later, never lowered. See [Growing the storage](#growing-the-storage) |
| `storage.storageClassName` | string | - | Storage class name |
| `storage.retainPolicy` | string | `Retain` | `Retain` keeps the PVC when the Cluster is deleted; `Delete` removes it. See [Storage retention](#storage-retention) |
| `resources` | ResourceRequirements | - | CPU/memory requests/limits |
| `podSecurity.runAsUser` | int | `999` | UID of the PostgreSQL processes and owner of the data volume. See [Pod security](#pod-security) |
| `podSecurity.runAsGroup` | int | `999` | GID of the PostgreSQL processes, group of the data volume and pod `fsGroup`. See [Pod security](#pod-security) |
| `tls` | object | - | Setting `tls` (even `tls: {}`) enables server TLS. See [TLS](#tls) |
| `tls.secretName` | string | - | Your own Secret with `tls.crt`, `tls.key`, `ca.crt`. Mutually exclusive with `issuerRef` |
| `tls.issuerRef.name` | string | - | cert-manager issuer; the operator creates the `Certificate`. Mutually exclusive with `secretName` |
| `tls.issuerRef.kind` | string | `Issuer` | `Issuer`, `ClusterIssuer` or an external issuer kind |
| `tls.issuerRef.group` | string | `cert-manager.io` | Issuer API group (for external issuers) |
| `tls.requireTLS` | bool | `true` | Reject non-TLS TCP connections |
| `tls.minProtocolVersion` | string | `TLSv1.2` | `TLSv1.2` or `TLSv1.3` |
| `parameters` | map[string]string | - | PostgreSQL configuration parameters. See [Parameters](#parameters) |
| `rolePolicy.allowedAttributes` | []string | `[]` | Privileged attributes Roles may request: `createRole`, `replication`, `bypassRLS`. See [Role policy](#role-policy) |
| `rolePolicy.allowedPredefinedRoles` | []string | `[]` | Predefined `pg_*` roles Roles may be members of. See [Role policy](#role-policy) |
| `rolePolicy.allowedExistingRoles` | []string | `[]` | Roles not managed by a Role of this Cluster that Roles may be members of and Databases may grant privileges to. See [Role policy](#role-policy) |
| `rolePolicy.adoptableRoles` | []string | `[]` | Existing roles a Role may take over. See [Role policy](#role-policy) |
| `rolePolicy.adoptableDatabases` | []string | `[]` | Existing databases a Database may take over. See [Role policy](#role-policy) |
| `rolePolicy.allowedExtensions` | []string | `[]` | Untrusted extensions Databases may install (trusted ones are always allowed). See [Role policy](#role-policy) |
| `rolePolicy.allowedSettingPrefixes` | []string | `[]` | Custom parameter namespaces (`myapp` for `myapp.*`) Database and Role settings may set as placeholders. See [Role policy](#role-policy) |
| `initdb.localeProvider` | string | - | `libc`, `icu` (PG 15+) or `builtin` (PG 17+) for template1 and new databases. Creation only, immutable. See [Locale and collation](#locale-and-collation) |
| `initdb.locale` | string | image `LANG` | Provider locale: builtin `C`, `C.UTF-8` or `PG_UNICODE_FAST` (PG 18+); an ICU locale; or a libc locale. Required for `icu` and `builtin` |
| `initdb.encoding` | string | `UTF8` for builtin, else the image locale's (`UTF8`) | Server encoding of template1 |

## Status

| Field | Description |
|-------|-------------|
| `ready` | Whether the cluster is ready to accept connections: the primary pod is ready (standbys never affect it) |
| `endpoint` | Read-write Service endpoint (hostname:port); always the primary |
| `readOnlyEndpoint` | Read-only Service endpoint `<cluster>-ro` (hostname:port); only with `replicas` > 1 |
| `readyInstances` | Number of ready PostgreSQL pods |
| `currentPrimary` | Pod running the primary (`<cluster>-0`) |
| `secretName` | Name of the credentials secret |
| `tlsSecretHash` | Hash of the certificate the server was last confirmed to present (TLS only) |
| `parametersHash` | Hash of the generated configuration file the server was last asked to reload (`parameters` only) |
| `pendingRestart` | Parameters the server reports as needing a restart (`pg_settings.pending_restart`) |
| `conditions` | Detailed status conditions (`Available`, `ExistingVolume`, `TLSReady`, `ParametersApplied`, `ReplicationHealthy`, `StorageSizeApplied`) |

## Parameters

`spec.parameters` sets PostgreSQL server configuration parameters (GUCs):

```yaml
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: production-db
spec:
  parameters:
    shared_buffers: 1GB
    work_mem: 16MB
    max_connections: "200"
    shared_preload_libraries: pg_stat_statements
    pg_stat_statements.track: all
```

Values are strings; quote numbers in YAML (`"200"`). Keys are PostgreSQL
parameter names (including `extension.setting` names), matched
case-insensitively like PostgreSQL does.

### How parameters are applied

- The operator renders the parameters into `postgresql.conf` in the ConfigMap
  `<cluster>-config`, owned by the Cluster, and starts the server with
  `-c config_file=/etc/pgop/config/postgresql.conf`. That file first includes
  the data directory's own `postgresql.conf` (`include_if_exists`), so the
  image and `initdb` defaults still apply and `spec.parameters` overrides them.
- Changing a parameter only changes the ConfigMap, not the pod template. The
  kubelet updates the mounted file within about a minute; the operator waits
  for the server to see the new file (`pg_file_settings`) and then runs
  `pg_reload_conf()`.
- If a changed parameter only takes effect on a restart
  (`pg_settings.pending_restart`, for example `shared_buffers`,
  `max_connections` or `shared_preload_libraries`), the parameters are listed
  in `status.pendingRestart` and the operator restarts the pod once, through
  the pod template annotation `pgop.ruck.io/parameters-restart`. With a single
  instance this means a short outage; with standbys the StatefulSet restarts
  the standbys first and the primary last (still a short read-write outage).
- All instances (primary and standbys) mount the same generated file; the
  operator reloads every ready instance.
- The `ParametersApplied` condition reports progress:

  | Reason | Meaning |
  |--------|---------|
  | `Applied` (`True`) | Every parameter is in effect. |
  | `WaitingForServer` | The pod is not ready, a rollout is in progress, or the operator cannot connect. |
  | `WaitingForSync` | The server does not see the current file yet (kubelet sync delay), or has not restarted onto it. |
  | `Reloading` | `pg_reload_conf()` was run; the result is being checked. |
  | `PendingRestart` | A parameter needs a restart; the pod is being restarted. |
  | `InvalidParameter` | The server rejects a name or value (the message says which). Nothing is reloaded or restarted until it is fixed. |
  | `OverriddenByAlterSystem` | `ALTER SYSTEM` overrides a parameter (see below). |

  The condition never affects `Available`/`ready`: a cluster stays usable
  while parameters are being applied or are invalid.

Leaving `parameters` unset (or empty) keeps the image's configuration and does
not change the pod at all, so upgrading the operator does not restart existing
Clusters. Adding the first parameter, or removing the last one, changes the
pod template and restarts the pod once.

### Reserved parameters

Parameters the operator manages are rejected when the Cluster is created or
updated:

| Parameters | Why |
|------------|-----|
| `listen_addresses`, `port`, `unix_socket_directories` | Service, probes and the operator's own connections depend on them (use `spec.port`) |
| `config_file`, `data_directory`, `hba_file`, `ident_file`, `external_pid_file` | File locations set up by the operator and the image |
| `include`, `include_dir`, `include_if_exists` | Would read arbitrary files |
| `ssl`, `ssl_cert_file`, `ssl_key_file`, `ssl_min_protocol_version` | Controlled by [`spec.tls`](#tls) |
| `archive_mode`, `archive_command`, `archive_library`, `restore_command` | Operator-managed WAL archiving ([physical backups](backups.md#physical-backups-pgbackrest)) |
| `wal_level`, `max_wal_senders`, `max_replication_slots`, `hot_standby` | Streaming [replication](replication.md) depends on them: `wal_level` stays `replica`, `hot_standby` stays `on`, and Clusters that have had standbys run with `max_wal_senders` and `max_replication_slots` set to `32` |
| `primary_conninfo`, `primary_slot_name` | Set by the operator for standbys |

`max_slot_wal_keep_size` can be set; with standbys it otherwise defaults to a
quarter of `storage.size` (see [Replication](replication.md#replication-slots)).

Other TLS settings such as `ssl_ciphers` or `ssl_max_protocol_version` can be
set. Values containing line breaks are reported as `InvalidParameter`.

### ALTER SYSTEM

`ALTER SYSTEM` writes `postgresql.auto.conf` in the data directory, which
PostgreSQL reads after the main configuration file, so it overrides
`spec.parameters`. The operator checks for this every few minutes and sets
`ParametersApplied=False` with reason `OverriddenByAlterSystem` (and a Warning
event) naming the affected parameters. Run `ALTER SYSTEM RESET <name>` and
`SELECT pg_reload_conf()` to hand the parameter back to `spec.parameters`.
Per-database and per-role settings (`ALTER DATABASE ... SET`,
`ALTER ROLE ... SET`) are not tracked.

### Extensions and libraries

The operator does not install libraries. `shared_preload_libraries` must name
libraries present in the image: `pg_stat_statements` and the other contrib
modules ship with the official image, others (for example `pgaudit`) need a
custom image. Until the restart that loads a library completes, a Database
whose `CREATE EXTENSION` needs it keeps retrying.

### Recovering from a bad value

A value the server cannot start with (for example a misspelled
`shared_preload_libraries` entry) makes the pod crash-loop after the restart.
Fix the value in `spec.parameters`: only the ConfigMap changes, and the next
container restart reads the corrected file, so no manual pod deletion is
needed. (If you instead remove *all* parameters, the pod template changes and
a StatefulSet stuck on a crash-looping pod may need `kubectl delete pod` to
roll forward.)

## Role Policy

pgop creates roles, grants memberships and installs extensions as a superuser
on behalf of whoever can create Role and Database resources. `spec.rolePolicy`
decides how far that goes. It lives on the Cluster so that only someone with
RBAC to **edit the Cluster** can widen it; RBAC to create Roles or Databases
alone does not make anyone superuser-equivalent.

```yaml
spec:
  rolePolicy:
    allowedAttributes: [bypassRLS]          # createRole, replication, bypassRLS
    allowedPredefinedRoles: [pg_monitor]    # see the list below
    allowedExistingRoles: [analytics_ro]    # roles created outside pgop
    adoptableRoles: [legacy_app]            # existing roles a Role may take over
    adoptableDatabases: [legacy_db]         # existing databases a Database may take over
    allowedExtensions: [postgis, file_fdw]  # untrusted extensions
    allowedSettingPrefixes: [myapp]         # custom setting namespaces (myapp.*)
```

Without `rolePolicy` (the default):

- Roles are never superusers (there is no such field), and get no
  `CREATEROLE`, `REPLICATION` or `BYPASSRLS`. A Role requesting one reports
  `Available=False` with reason `RolePolicyViolation` and gets none of them;
  an existing role is altered down.
- Roles cannot be members of any predefined `pg_*` role, of a superuser role,
  or of a role with an attribute the policy does not allow (reason
  `MembershipNotAllowed`; memberships pgop granted earlier are revoked). See
  [Roles: membership policy](roles.md#membership-policy).
- Roles cannot be members of roles that no Role of this Cluster manages (a
  DBA's or a bootstrap Job's roles), unless `allowedExistingRoles` lists them.
  The same list decides which such roles Databases may grant privileges to
  ([`grants`, `schemas[].grants`](databases.md#grantee-policy); reason
  `GranteeNotAllowed`). Roles managed by Roles of the same Cluster can always
  be joined and granted to: the
  Cluster's namespace is one trust domain.
- Roles and Databases only manage roles and databases they created (or
  recorded in their status). Taking over an existing one needs
  `adoptableRoles` / `adoptableDatabases`: **to take over an existing role or
  database, a Cluster editor lists it; Role and Database writers cannot.**
  This is also how a Role or Database re-created without its status (for
  example from Git after a restore) regains its object. Only list objects you
  are willing to hand to the namespace's writers: pgop refuses superuser and
  forbidden-member roles, but cannot see everything an object's previous
  owner may have prepared (functions, grants, ownerships).
- Databases can only install extensions the server marks as trusted for the
  requested version (reason `ExtensionNotAllowed` otherwise), also as a
  dependency installed by `cascade`. An extension listed in
  `allowedExtensions` is installed by pgop as a superuser: that is the
  Cluster editor's decision to trust it. Its scripts were not written to be
  safe for a non-superuser to install, so pgop only runs them in a schema
  that only superusers can write to (a Database can name a `schema`, which
  pgop then creates owned by the operator); grants on its objects still
  follow the function safety rule. See
  [Databases: extensions](databases.md#extensions).
- Database and Role `settings` cannot set custom parameters the server does
  not know (placeholders such as `myapp.tenant`; reason `SettingNotAllowed`)
  unless `allowedSettingPrefixes` lists their namespace (`myapp`). pgop sets
  them as a superuser, and PostgreSQL applies a superuser-stored placeholder
  even if an extension later defines it as superuser-only, so list only your
  applications' namespaces. Namespaces of extensions whose settings run code,
  read server files or are superuser-only (`plperl`, `pltcl`, `plv8`,
  `plpgsql`, `postgis`, `auto_explain`, `pg_stat_statements`, `pgaudit`,
  `cron`, ...) are rejected by the API server. See
  [Databases: which parameters may be set](databases.md#which-parameters-may-be-set).

`allowedPredefinedRoles` accepts these roles (others are rejected by the API
server):

| Role | Gives | Notes |
|------|-------|-------|
| `pg_monitor`, `pg_read_all_settings`, `pg_read_all_stats`, `pg_stat_scan_tables` | Read server settings and statistics views | All databases |
| `pg_signal_backend` | Cancel or terminate other non-superuser sessions | Other Roles' sessions included |
| `pg_signal_autovacuum_worker` (PG 18) | Signal autovacuum workers | |
| `pg_checkpoint` (PG 15), `pg_use_reserved_connections` (PG 16) | Operational | |
| `pg_maintain` (PG 17) | `VACUUM`, `ANALYZE`, `REINDEX`, `REFRESH`, `CLUSTER`, `LOCK TABLE` on every table | All databases; can block other workloads |
| `pg_create_subscription` (PG 16) | Create logical replication subscriptions | Outbound connections from the server |
| `pg_read_all_data`, `pg_write_all_data` | Read / write every table, bypassing privileges | **All databases of the Cluster**, other teams' included |

Allowing `pg_monitor` also allows the roles PostgreSQL makes it a member of
(`pg_read_all_settings`, `pg_read_all_stats`, `pg_stat_scan_tables`).

The Cluster also owns the Secret `<cluster>-marker-key`: the random key that
signs the ownership markers pgop stores on the roles and databases it creates
(see [Roles: ownership](roles.md#ownership-of-the-postgresql-role)). It is
never mounted into a pod and cannot be used as a `passwordSecretRef`. If it is
deleted, a new key is generated and the roles and databases recorded in the
resources' status are re-marked; the markers never authorize a take-over, so
nothing else depends on the key.

`pg_execute_server_program`, `pg_read_server_files` and
`pg_write_server_files` give shell or file access on the server and can never
be allowed.

Allowing `createRole` on PostgreSQL 15 or older is close to allowing
superuser: there, `CREATEROLE` can grant membership in any non-superuser role,
including `pg_execute_server_program`. PostgreSQL 16 and later limit it to
roles the role created itself.

Changing `rolePolicy` re-reconciles the Cluster's Roles and Databases: removing
an entry takes the attribute away, revokes the membership pgop granted, or
stops installing and updating the extension and revokes the grants pgop made
on its objects (extensions already installed are not dropped).

!!! note "Upgrade / breaking change"
    Earlier versions applied whatever a Role or Database requested, including
    `superuser: true`. Roles that relied on `createRole`, `replication`,
    `bypassRLS` or `pg_*` memberships, and Databases using untrusted
    extensions, need the matching `rolePolicy` entries; see
    [Roles: upgrade](roles.md#upgrade-breaking-changes).

## Pod Security

PostgreSQL pods run with:

- a non-root UID and GID (999:999 by default, the `postgres` user of the
  official Debian image), also used as the pod `fsGroup`;
- all capabilities dropped, no privilege escalation and the `RuntimeDefault`
  seccomp profile;
- a **read-only root filesystem**. The Unix socket directory
  (`/var/run/postgresql`) and `/tmp` are `emptyDir` volumes, and the data
  directory is on the data volume;
- **no ServiceAccount token** (`automountServiceAccountToken: false`): nothing
  in the pod talks to the Kubernetes API. The pods use the namespace's
  `default` ServiceAccount. The backup and restore Jobs mount no token
  either.

New Clusters have no container that runs as root, so they run in a namespace
that enforces the `restricted`
[Pod Security Standard](https://kubernetes.io/docs/concepts/security/pod-security-standards/).
The data directory is a directory inside the volume (`/var/lib/postgresql/18/docker`
on PostgreSQL 18 and later, `/var/lib/postgresql/data/pgdata` on 16 and 17),
which PostgreSQL creates as its own user. The volume itself must be writable
for the pod's group (`fsGroup`, which most storage applies) or for everyone.
For storage that ignores `fsGroup` and hands out a directory only root can
write, create a new PostgreSQL 16 or 17 Cluster with the annotation
`pgop.ruck.io/data-layout: VolumeRoot`: its data directory is then the
volume's root, with the root container below.

Two cases still need the `volume-permissions` init container. It runs as root
with all capabilities dropped except `CHOWN`, `FOWNER` and `DAC_OVERRIDE`, so
`restricted` refuses the pods and the namespace needs `baseline`:

- PostgreSQL 16 and 17 Clusters whose data directory is the volume's root:
  those created before pgop v1.6.0, or on a volume without the
  `pgop.ruck.io/data-layout: Subdirectory` annotation, or with the
  `VolumeRoot` annotation. They keep that layout; moving the data to a new
  Cluster (for example while upgrading to PostgreSQL 18) ends it.
- A [UID/GID change](#changing-the-uid-and-gid) while it rolls out.

The `PodSecurityRestricted` condition says which applies: `True` (reason
`NoRootContainer`), or `False` with reason `DataAtVolumeRoot` or
`OwnershipChange` and a Warning event. `status.dataLayout` is `Subdirectory`
for a PostgreSQL 16 or 17 Cluster with the data directory inside the volume.

The layout of a Cluster never changes once its StatefulSet exists:

- The layout is decided when the StatefulSet is created. A retained volume keeps
  the layout its PVC records in the annotation `pgop.ruck.io/data-layout`.
  pgop sets it on the PVCs it creates. A copy of the volume (snapshot, clone,
  re-bound PV) loses it unless you carry it over.
- Pods of new Clusters, except those with the data directory at the volume's
  root, first run the `data-layout-check` init container. It runs as the postgres user without
  capabilities, and stops the pod if the volume holds a data directory in the
  other layout. Without it, PostgreSQL would start an empty database next to
  that data.
- A change of the PostgreSQL major version that moves the data directory
  (16 or 17 to 18 or later) is refused. pgop leaves the StatefulSet and its
  pods as they are, and does nothing else for the Cluster until the spec is set
  back (`Available` turns `False` with the reason). pgop does not upgrade major
  versions: see [Moving to a new major version](#moving-to-a-new-major-version).
- So is a pod image whose tag names another major version than the data's:
  on a new Cluster, and when the image changes (for example
  `pgvector/pgvector:pg18-trixie` to `pg19-trixie`, or `postgres:16` to
  `postgres:17`, which keeps the data directory). PostgreSQL would refuse to
  start on the data. The version of the data is the one the running image's
  tag names, once its pods have run and become ready, else
  `postgresMajorVersion` (or the start of the tag): setting `spec.image` back
  on a Cluster whose pods crash-loop is always possible. While
  [physical backups](backups.md#images) swap it in, the pod image is pgop's
  Postgres+pgBackRest image of `postgresMajorVersion` (or of the version at
  the start of the tag). The condition
  `ImageMatchesMajorVersion` reports the check:
  - `True`, `Matches`: the tag names the data's version.
  - `False`, `VersionMismatch`: a new Cluster refused as above; or, for a
    Cluster that already runs such an image (or is recreated on its volume),
    `postgresMajorVersion` contradicts the tag. Only reported: pgop never
    refuses a pod image that does not change.
  - `False`, `ImageChangeRefused`: the change is refused.
  - `Unknown`, `VersionUnknown`: the tag names no version (a digest, `latest`,
    a custom tag), so pgop cannot check it, and does not refuse a change to
    such an image; the Cluster runs as usual. A `pgNN` tag lets pgop check it.

  A Warning event goes with each new reason other than `Matches`. pgop reads
  the version from a `pgNN` part of any tag (`pg18-trixie`, `2.17.2-pg17`;
  9 to 99), or from the start of the tag of the images named `postgres`,
  `postgresql`, `postgis` and `pgop-postgres`.
- While pgop refuses a spec, the Cluster is not ready (`status.ready` is
  false): its Roles and Databases wait, and pgop changes nothing else in the
  StatefulSet, except that it still stops it for a physical Restore. The
  Restore does not change the spec, so the Cluster stays stopped after it
  until the spec is set back.

### Choosing the UID and GID

Set `spec.podSecurity` to run as another user, for example the official
Alpine image's `postgres` user (70:70) or a high UID that a policy requires:

```yaml
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: app-db
spec:
  image: postgres:18-alpine
  podSecurity:
    runAsUser: 70
    runAsGroup: 70
```

The official images work with any UID, also one without a `passwd` entry:
their entrypoint wraps `initdb` with `nss_wrapper`.

!!! warning "Alpine and other C libraries"
    The Alpine image uses musl instead of glibc. musl sorts text in code point
    order, whatever the locale, and reports no collation versions. Do **not**
    switch an existing Cluster between Debian and Alpine images: the text
    indexes would silently be in the wrong order, and `ORDER BY` results
    change. Move the data with a logical [Backup](backups.md) and
    [Restore](restores.md) into a new Cluster instead.

Physical backups with pgop's Postgres+pgBackRest image need the default
999:999. With another UID the physical Backup reports an unsupported image
and the Cluster does not archive WAL; use your own image that contains
pgBackRest instead (see [Backups → Images](backups.md#images)).

### Changing the UID and GID

Changing `spec.podSecurity` on an existing Cluster changes the ownership of
its data volume:

1. pgop sets the StatefulSet annotation `pgop.ruck.io/data-owner` to
   `unknown`. The pods restart with the new identity and the
   `volume-permissions` init container, which changes the ownership of every
   file on the data volume not owned by the new UID/GID before PostgreSQL
   starts. The time this takes grows with the number of files. An
   interrupted run (eviction, OOM) is completed on the next start.
2. Once every pod has restarted and is ready, pgop records the new owner in
   the annotation, and the pods restart a second time without the ownership
   change (on PostgreSQL 18 also without the init container).

Plan for two short restarts per pod. A standby that never becomes ready keeps
the rollout (and the root init container) from finishing. Reverting the
change before it rolled out changes the ownership back the same way.
Removing `spec.podSecurity` is refused while it is not 999:999: set 999:999
first, wait for the change to roll out, then remove it.

Only the data volume is changed: tablespaces or a `pg_wal` on another volume
(symbolic links are not followed) keep their ownership.

A Cluster with a non-default `podSecurity` created on a pre-existing data
volume (see [Starting on a pre-existing volume](#starting-on-a-pre-existing-volume))
gets the ownership change on its first start, since the volume may have been
owned by another UID. This includes the root init container, which needs the
`baseline` Pod Security level. With the default 999:999, a reused volume is
assumed to be owned by 999. To reuse a volume a Cluster with another
`podSecurity` left behind, create the new Cluster with that `podSecurity`
first, then change it.

## Growing the storage

Raise `spec.storage.size` to grow the data volumes of an existing Cluster:

```bash
kubectl patch cluster my-cluster --type merge -p '{"spec":{"storage":{"size":"20Gi"}}}'
kubectl wait cluster/my-cluster --for=condition=StorageSizeApplied --timeout=10m
```

If Helm or GitOps manages the Cluster, change the size there.

The operator raises the storage request of the existing PVC of every instance,
and Kubernetes expands the volumes in place. No PVC or StatefulSet is deleted
or recreated. This also works while PostgreSQL is down because its disk is
full. The StorageClass must have `allowVolumeExpansion: true`.

The `StorageSizeApplied` condition reports the result:

| Status | Reason | Meaning |
|--------|--------|---------|
| `True` | `SizeApplied` | Every data volume has at least the wanted size |
| `False` | `VolumePending` | A volume is not bound yet (for example a new standby's) |
| `False` | `VolumeLost` | The PersistentVolume behind a PVC is gone |
| `False` | `Resizing` | Kubernetes is expanding a volume. If it stays like this, look at the events of the PVC |
| `False` | `FileSystemResizePending` | The volume is larger, its file system not yet. Some storage drivers finish only when the pod is restarted |
| `False` | `ShrinkNotSupported` | The size is smaller than what a volume was requested with. The volume is left unchanged |
| `False` | `ExpansionNotAllowed` | Kubernetes refused the change, usually because the StorageClass does not allow expansion |
| `False` | `QuotaExceeded` | A ResourceQuota does not leave room for the new size |
| `False` | `ResizeFailed` | The storage driver could not expand the volume. The message has its error. Older CSI resizers only report errors as events of the PVC; the reason then stays `Resizing` |
| `False` | `InvalidStorageSize` | `spec.storage.size` is not a valid quantity |

Failures are also recorded as Warning events and retried. They never affect
`Available`.

Notes:

- The operator does not restart PostgreSQL to grow a volume. However, two
  defaults are a quarter of the volume size: `max_slot_wal_keep_size` of a
  [replicated](replication.md) Cluster and `archivePushQueueMax` of a
  [physical backup](backups.md). Unless you set them yourself, the pods restart
  once when the primary's volume has reached the new size. A size that is
  refused or invalid does not change them.
- The StatefulSet's `volumeClaimTemplates` cannot be changed and keeps the
  original size. The volume of a standby added later is created at that size and
  then expanded the same way. Its first copy of the data can run out of space
  until then, and is retried. Storage that cannot expand a volume in use may
  never finish this.
- A standby's volume is expanded to the size requested for the primary's, even
  if `spec.storage.size` is smaller.
- If an expansion fails because the size is more than the storage can provide,
  first lower `spec.storage.size` to a size that fits (larger than the current
  capacity; the condition stays `False`), then lower the PVC's `spec.resources.requests.storage` to the same
  value. Kubernetes 1.34+ allows that for an expansion that has not succeeded.

## Storage Retention

Each instance stores its data in a PersistentVolumeClaim named
`data-<cluster-name>-<n>` (`-0` for the primary), created by the StatefulSet.
What happens to these PVCs when the Cluster is deleted is controlled by
`spec.storage.retainPolicy`:

| Value | Behaviour on Cluster deletion |
|-------|-------------------------------|
| `Retain` (default) | The PVC and its data are **kept**. |
| `Delete` | The PVC is deleted together with the Cluster. Whether the underlying PersistentVolume and its data are destroyed depends on the StorageClass `reclaimPolicy`. |

```yaml
spec:
  storage:
    size: 10Gi
    retainPolicy: Delete
```

!!! warning "Deleting a Cluster keeps its data by default"
    With the default `Retain`, `kubectl delete cluster <name>` and
    `helm uninstall` of a chart that created the Cluster leave the PVC behind.
    A Cluster recreated later **with the same name in the same namespace**
    starts PostgreSQL on that old data directory (old databases, roles and
    data). Delete the PVC by hand (`kubectl delete pvc data-<name>-0`) if you
    want a clean start, or set `retainPolicy: Delete`.

Notes:

- `retainPolicy` maps onto the StatefulSet
  `persistentVolumeClaimRetentionPolicy.whenDeleted`. `whenScaled` is always
  `Retain`, so scaling the StatefulSet never destroys the primary's data (even
  a manual `kubectl scale --replicas=0`).
- Lowering `spec.replicas` removes standbys: once a removed standby's pod is
  gone, the operator deletes its PVC (never `data-<cluster>-0`) and its
  replication slot, so a standby added later is cloned afresh.
- **Requires Kubernetes 1.27+** (the field is beta and enabled by default since
  1.27, GA since 1.32). On older clusters `Delete` is silently ignored and PVCs
  are always retained.
- The field is mutable. Changing it updates the existing StatefulSet in place;
  it only takes effect when the Cluster is later deleted.
- `kubectl delete cluster <name> --cascade=orphan` leaves the StatefulSet and
  PVC behind regardless of `retainPolicy`.

### Starting on a pre-existing volume

When the operator creates a Cluster's StatefulSet and finds that
`data-<name>-0` already exists, it sets the `ExistingVolume` condition to
`True` (reason `PreExistingPVC`) and records a `PreExistingPVC` Warning event on
the Cluster. Otherwise the condition is `False` (reason `NewVolume`). The
condition is evaluated only once, at StatefulSet creation.

This is informational: the regenerated operator password in
`<name>-credentials` is synced into the existing database automatically on pod
start, so the operator can still connect (see
[Changing the operator password](#changing-the-operator-password)). Application roles and databases from
the old data directory remain as they were.

```sh
kubectl get cluster <name> -o jsonpath='{.status.conditions[?(@.type=="ExistingVolume")]}'
kubectl get events --field-selector reason=PreExistingPVC
```

## Credentials Secret

The operator creates `<cluster-name>-credentials` containing:

<!-- pgop-validate: skip (Secret data) -->
```yaml
data:
  username: pgop_operator           # Superuser username
  password: <generated>             # Superuser password
  host: <cluster-name>.<ns>.svc     # Service hostname
  port: "5432"                      # PostgreSQL port
  database: postgres                # Default database
  sslmode: disable                  # verify-full while TLS is active (see TLS)
  uri: postgresql://pgop_operator:<password>@<host>:5432/postgres?sslmode=disable
  ca.crt: <PEM>                     # only while TLS is active
  replication-password: <generated> # password of pgop_replicator (standbys)
```

`replication-password` is the password standbys use to stream from the
primary as `pgop_replicator`. It is generated for every Cluster (also added to
Secrets created by older operator versions) and only used once the Cluster
has more than one instance.

### Changing the operator password

The operator password in `<cluster-name>-credentials` is set in the database
by a postStart hook of the PostgreSQL pod, so it only takes effect when the
pod (re)starts. When you edit `password`, the primary rejects the operator's
next login (`28P01`) and **the operator restarts the primary pod** so the hook
syncs the new value: on the first rejected login, or, on a Cluster without
standbys, once the pod has been ready for 2 minutes. This is a short outage of
the Cluster. If the primary keeps rejecting the password, the restart is
retried with a growing delay, at most 5 times per password value. Plan
password changes accordingly, or restart the pod yourself in a maintenance
window. Details, including restores, are in
[Restores and the password-sync hook](replication.md#restores-and-the-password-sync-hook).

## Using Credentials in Applications

Prefer a per-app [Database](databases.md#connection-secret) Secret
(`<database>-<owner>-credentials`), which includes the `database` key. Project
the individual keys as env vars and assemble the DSN in your app:

```yaml
apiVersion: apps/v1
kind: Deployment
spec:
  template:
    spec:
      containers:
        - name: app
          env:
            - name: PGHOST
              valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: host } }
            - name: PGPORT
              valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: port } }
            - name: PGUSER
              valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: username } }
            - name: PGPASSWORD
              valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: password } }
            - name: PGDATABASE
              valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: database } }
```

The standard `PG*` env vars are consumed automatically by `libpq`-based clients
(`psql`, most drivers). For a URL-style DSN, compose
`postgres://$(PGUSER):$(PGPASSWORD)@$(PGHOST):$(PGPORT)/$(PGDATABASE)`.

## Locale and collation

PostgreSQL sorts and compares text with a *collation*, which a *locale
provider* supplies. Without `spec.initdb`, the official images initialize the
data directory with `LANG=en_US.utf8` and the `libc` provider: collation then
comes from the image's C library. The sort order of that library can change
under a running database:

- **Changing the C library family.** glibc (Debian images) and musl (alpine
  images) sort differently. musl sorts `en_US.utf8` like `C`, by code point.
- **A new C library version.** glibc 2.28 changed the order of many strings.
  Later releases, such as the Debian bookworm → trixie move, can also differ.

PostgreSQL stores B-tree indexes in collation order, so after such a change
every index on a text column may be silently out of order until it is
rebuilt. Lookups can then miss rows and unique indexes can admit
duplicates. musl doesn't report a collation version, so PostgreSQL can't
even warn about it.

For **new Clusters**, choose the provider and locale at initialization:

```yaml
spec:
  image: postgres:18
  initdb:
    localeProvider: builtin   # PostgreSQL 17+
    locale: C.UTF-8
```

| `localeProvider` | `locale` | Notes |
|---|---|---|
| `builtin` (PG 17+) | `C`, `C.UTF-8`, `PG_UNICODE_FAST` (PG 18+) | **Recommended.** Collation is part of PostgreSQL itself: stable across images, C libraries and OS releases, and fast. `C.UTF-8` sorts by code point (`B` < `a`) and has Unicode-aware `upper()`/`lower()` and character classes. `PG_UNICODE_FAST` adds full Unicode case mapping. Requires `UTF8` |
| `icu` (PG 15+) | ICU locale, e.g. `en-US`, `und-u-ks-level2` | Language-aware ordering, independent of the C library. Its order still changes with ICU major versions, which PostgreSQL detects (collation version warnings) |
| `libc` | C library locale, e.g. `en_US.UTF-8` (default: the image's `LANG`) | The default behaviour, with the risks above |

`initdb.encoding` sets the server encoding (default: `UTF8` for `builtin`, otherwise that of the image's
locale, `UTF8`).

The setting is passed to the image as `POSTGRES_INITDB_ARGS`, and it only
takes effect when the data directory is first created:

- **Creation only.** It can only be set when the Cluster is created, and
  can't be changed, added or removed later. A Cluster whose data comes from
  an [existing volume](#starting-on-a-pre-existing-volume) or a
  [physical restore](restores.md#physical-restore-pgbackrest), and every
  standby, keep the provider the data was initialized with.
- **Applies to every database.** Databases that pgop creates use
  `template1`, so they inherit the provider and locale. Applications can
  still use other collations per column or query (`COLLATE "und-x-icu"`,
  `COLLATE "en-US-x-icu"`) where they need language-aware ordering.
- **Order-dependent behaviour changes.** With `C.UTF-8`, `ORDER BY` on text
  is by code point, not alphabetical in a language's sense. Check
  applications that rely on case-insensitive-looking sort orders.
- **Version and syntax checks.** Clusters whose image is too old for the
  chosen provider or locale are reported in the `Available` condition, and
  no StatefulSet is created. `locale` and `encoding` accept only letters,
  digits and `_.@=-`.
- **The builtin provider also sets the C library locale.** With `builtin`,
  pgop also passes `--locale=C` (for `C`) or `--locale=C.UTF-8`, so
  `LC_COLLATE` and `LC_CTYPE` don't come from the image's `LANG`, and
  `encoding` defaults to `UTF8` (rather than `SQL_ASCII` for `C`). On musl
  (alpine) images `LC_COLLATE` reads `C`.
  PostgreSQL still uses `LC_CTYPE` in a few places, such as the full-text
  search parser.
- **Mistakes need a new Cluster.** The libc and ICU locales aren't checked
  against what the image provides. If initdb rejects the settings (for
  example `libc` with `de_DE.UTF-8` on an image that only has `en_US`, or a
  locale and encoding that don't match), the pod crash-loops, and the error
  is only in its logs. Because `spec.initdb` is immutable, delete the
  Cluster and create it again with corrected settings. initdb removes what it
  created when it rejects its arguments, so the same name and PVC can be
  reused. If initdb was killed partway (for example out of memory), delete
  the PVC as well.
- **Not reported in status.** pgop doesn't read back the provider the data
  actually has. On a reused volume or after a physical restore, check with
  `SELECT datlocprovider, datlocale, datctype FROM pg_database`.

### Changing the provider of an existing Cluster

A database's locale provider can't be changed in place. Move the data with a
logical dump and restore into a new Cluster:

1. Create a new Cluster with `spec.initdb` (and the new image, if you're
   also changing image families), plus its Roles and Databases.
2. Stop writes to the old Cluster. Take a
   [logical Backup](backups.md) of each Database, and
   [restore](restores.md#logical-restore-pg_restore) each one into the
   matching Database of the new Cluster (`clusterRef` names the new
   Cluster).
3. Point the applications at the new Cluster's Secrets and Service, verify,
   then delete the old Cluster.

Do **not** switch an existing Cluster between image families (for example
`postgres:18` → `postgres:18-alpine`) or across C library releases without
rebuilding its text indexes (`REINDEX DATABASE`). Changing families also
changes the sort order your applications see, which a reindex can't undo.

## Supported Images

Any Docker image compatible with the official PostgreSQL image environment
variables. **PostgreSQL 16, 17 and 18 are the tested major versions** (the
end-to-end suite runs on 18, and pgop's Postgres+pgBackRest images for
[physical backups](backups.md#images) exist for 16, 17 and 18):

- `postgres:18` (the default)
- `postgres:17`
- `postgres:16`
- Custom images that support `POSTGRES_USER` and `POSTGRES_PASSWORD` env vars

PostgreSQL 14 and 15 are not a priority: they mostly work, but are not covered
by the tests, and some features need newer servers (membership
`inherit`/`set` options need 16, `parameterGrants` 15, the `MAINTAIN`
privilege 17).

For extensions that ship outside the base image (e.g. PostGIS, TimescaleDB),
set `spec.image` to an image that bundles them, such as `postgis/postgis:18-3.5`.
See [Databases → Extensions](databases.md#common-extensions).

### Example: pgvector

The `pgvector/pgvector` images are the official `postgres` images (Debian)
with pgvector added, so they work as `spec.image`. A tag such as `pg18-trixie`
doesn't start with the major version, so set `postgresMajorVersion`:

```yaml
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: vectors
spec:
  image: pgvector/pgvector:pg18-trixie
  postgresMajorVersion: 18
  initdb:                       # new Clusters: see Locale and collation
    localeProvider: builtin
    locale: C.UTF-8
  rolePolicy:
    allowedExtensions: [vector] # pgvector is not a trusted extension
---
apiVersion: pgop.ruck.io/v1alpha1
kind: Database
metadata:
  name: app
spec:
  clusterRef:
    name: vectors
  owner: app-user
  extensions:
    - name: vector              # the extension name is "vector", not "pgvector"
```

pgvector's control file doesn't mark it `trusted`, so a Database can only
install it when the Cluster lists it in `rolePolicy.allowedExtensions`. pgop
then installs it as a superuser (see [Role policy](#role-policy)). Without
that entry the Database reports `ExtensionNotAllowed`.

Switching an existing Cluster to the pgvector image of the same major version
and Debian release keeps the data directory as it is. If the Debian release
changes too (for example bookworm → trixie), see the warning under
[Locale and collation](#locale-and-collation).

While a [physical Backup](backups.md#physical-backups-pgbackrest) names the
Cluster, the official `postgres:<major>` image (16, 17, 18) is replaced by
pgop's Postgres+pgBackRest image `ghcr.io/ruckc/pgop-postgres:<major>-<pgbackrest>`;
a custom image must contain pgBackRest itself (see
[Backups → Images](backups.md#images)).

### Private registries

`imagePullPolicy` sets the pull policy of:

- every container and init container of the PostgreSQL pods (`postgresql`,
  `data-layout-check`, `volume-permissions`, the replication bootstrap, the
  pgBackRest sidecar). They run `spec.image`, or pgop's Postgres+pgBackRest
  image while a physical Backup names a Cluster on an official image;
- the containers of backup and restore Jobs that run `spec.image` (`pg_dump`,
  `pg_restore`) or the Backup's pgBackRest image. The S3 tools of logical
  backups and restores (`amazon/aws-cli`) keep the Kubernetes default.

It accepts the three Kubernetes values, `Always`, `IfNotPresent` and `Never`.
Unset, pgop leaves the policy to Kubernetes (`Always` for the tag `latest` or
no tag, `IfNotPresent` otherwise) and never changes a policy it did not set.
Removing the field resets the containers to that default.

`imagePullSecrets` names Secrets of type `kubernetes.io/dockerconfigjson` in
the Cluster's namespace, each once. The list is replaced as a whole, also
by server-side apply. pgop sets them on every pod template it writes for
the Cluster: the StatefulSet, and the backup and restore CronJobs and Jobs.
A pod without pull secrets also gets its ServiceAccount's when it is
created, but an admission policy that checks the StatefulSet or Job
template does not see those. Unset, pgop leaves the pull secrets of the
StatefulSet alone; removing the field clears the ones pgop set.

Example: an image from enzarb.io in an enzarb environment, whose policy wants
`imagePullPolicy: Always` on every enzarb.io container and exactly the pull
Secret `enzarb-registry` on the template:

```yaml
apiVersion: pgop.ruck.io/v1alpha1
kind: Cluster
metadata:
  name: app-pg
spec:
  image: enzarb.io/<environment>/app-postgres:18.1-trixie
  postgresMajorVersion: 18    # the tag has no pgNN part pgop can read
  imagePullPolicy: Always     # Always, IfNotPresent or Never
  imagePullSecrets:
    - name: enzarb-registry
```

Setting, changing or removing either field on an existing Cluster changes
its pod template if that changes its containers or pull secrets: the pods
restart once. Left unset, they change nothing. Remove them before
downgrading pgop (see [Upgrading](../upgrading.md)).

## Moving to a new major version

pgop does not run `pg_upgrade`, and refuses a spec that would start another
major version on a Cluster's data (see [Pod security](#pod-security)). To move,
for example from 18 to 19, copy the data to a new Cluster:

1. Create a Cluster with the new image (and `postgresMajorVersion`, for tags that
   need it), with the same `initdb`, `storage`, `podSecurity`, `parameters` and
   `rolePolicy` as the old one. Check that your parameters still exist in the
   new version.
2. Create Roles and Databases for it: `clusterRef` can't change, so these are new
   objects (the same `roleName` and `databaseName` are fine). A Database's
   `owner` names a Role object, which must be on the same Cluster. Wait until they
   are ready.
3. Stop the application's writes, then copy each database (no restart of the old
   Cluster). The restore runs in the new pod, with the dump on its data volume
   for a moment, so it can skip the `CREATE SCHEMA` of each schema the new
   Database already created (one `-e " SCHEMA - <name> "` per entry of
   `spec.schemas`; their contents and grants are restored):

   ```sh
   kubectl exec OLD-0 -c postgresql -- pg_dump -U pgop_operator -Fc -d DB > DB.dump
   kubectl exec -i NEW-0 -c postgresql -- sh -c 'set -e; d=/var/lib/postgresql/restore
     mkdir -p $d; trap "rm -rf $d" EXIT; cat > $d/db.dump
     pg_restore -l $d/db.dump | grep -v -e " SCHEMA - extensions " > $d/db.list
     pg_restore -U pgop_operator -d DB --exit-on-error -L $d/db.list $d/db.dump' < DB.dump
   kubectl exec NEW-0 -c postgresql -- vacuumdb -U pgop_operator -d DB --analyze-in-stages
   ```

   (`/var/lib/postgresql` is the volume of PostgreSQL 18 and later; on 16 and
   17 use `/var/lib/postgresql/data`.) Restore as `pgop_operator`: an
   extension that is not trusted (pgvector) can't be created with `--role` or
   by the database owner. Extensions the Database already created are fine:
   `pg_dump` writes `CREATE EXTENSION IF NOT EXISTS`. PostgreSQL recommends the
   newer version's `pg_dump`; running it in the new pod against the old
   Cluster's Service (`-h OLD`, with the operator password) does that.
4. Point the application at the new Roles' Secrets (new names, host and
   passwords) and start it.

The old Cluster and its volume stay as they were: until the application writes
to the new Cluster, going back is pointing it at the old Secrets again. Delete
the old Database, Role and Cluster objects (mind their deletion policies and
`storage.retainPolicy`) once you are sure. You need room for a second volume
and the dump. To rehearse, do the same with a throwaway Cluster and a dump of
the live database.

## Connecting: Endpoint & TLS

- Apps connect through the Service `<cluster-name>.<namespace>.svc.cluster.local`
  on `spec.port` (default `5432`). It always routes to the primary. The same
  value is published on `status.endpoint`.
- With `replicas` > 1, read-only queries can use
  `<cluster-name>-ro.<namespace>.svc.cluster.local`
  (`status.readOnlyEndpoint`), which load-balances over the standbys. See
  [Replication](replication.md).
- The `<cluster-name>-credentials` Secret above holds the **operator** superuser
  (`pgop_operator`). Application workloads should connect using a per-app
  [Role](roles.md)/[Database](databases.md) credentials Secret rather than the
  operator superuser.
- **TLS:** off by default; the operator then connects with `sslmode=disable`.
  Set `spec.tls` to enable it (next section). Each credentials Secret carries
  the `sslmode` clients should use.

## TLS

Setting `spec.tls` turns on TLS for the PostgreSQL server. The server
certificate comes from one of three sources:

| `spec.tls` | Certificate source | Secret mounted into the pod |
|------------|--------------------|-----------------------------|
| `tls: {}` (neither field) | **Self-managed CA**: the operator generates a CA and a server certificate, and renews and rotates them | `<cluster>-server-cert` |
| `issuerRef: {name: …}` | **cert-manager**: the operator creates and owns a `Certificate` `<cluster>-server` | `<cluster>-server-tls` (written by cert-manager) |
| `secretName: …` | **Your own Secret** | the named Secret |

```yaml
spec:
  tls: {}                           # self-managed CA, or:
  # tls:
  #   issuerRef: {name: my-ca-issuer, kind: Issuer}   # cert-manager, or:
  #   secretName: production-db-tls                   # your own Secret
  #   requireTLS: true              # default: reject non-TLS TCP connections
  #   minProtocolVersion: TLSv1.2   # or TLSv1.3
```

`secretName` and `issuerRef` are mutually exclusive (rejected by the API
server). Switching between the sources is allowed: the pod restarts once onto
the new certificate, and the resources the operator created for the previous
source (the `Certificate` and its Secret, or the self-managed Secrets) are
deleted afterwards.

**Clusters without `spec.tls` are not affected.** `requireTLS` defaults to
`true`, but the default only applies inside a `tls` block: a Cluster that does
not set `spec.tls` keeps running exactly as before (no pod changes, no restart,
`sslmode=disable`). Upgrading the operator therefore never turns TLS on, or
starts rejecting connections, for existing Clusters.

### Self-managed CA

With `tls: {}` the operator needs nothing else (no cert-manager):

- It generates an ECDSA P-256 **CA** valid for 10 years and stores it in the
  Secret `<cluster>-ca` (`tls.crt`/`tls.key`: the CA, `ca.crt`: the trust
  bundle clients use). The CA private key is never mounted into the pod.
- It issues an ECDSA P-256 **server certificate** valid for 90 days for
  `<cluster>.<namespace>.svc.cluster.local`, `<cluster>.<namespace>.svc`,
  `<cluster>.<namespace>` and `<cluster>`, stored in `<cluster>-server-cert`
  (`tls.crt`, `tls.key`, `ca.crt`). With `replicas` > 1 the same four names
  of the read-only Service `<cluster>-ro` are added (the certificate is
  re-issued, without a restart, when the Cluster is scaled across 1).
- Both Secrets are owned by the Cluster and deleted with it (or when the
  Cluster stops using the self-managed CA). A pre-existing Secret of the same
  name that the Cluster does not own is never overwritten; `TLSReady` reports
  `InvalidTLSSecret` instead.
- **Renewal:** the server certificate is renewed 30 days before it expires and
  loaded with `pg_reload_conf()`, without a restart.
- **CA rotation** happens in two steps so that clients never see a server
  certificate from a CA they do not trust yet. Three years before the CA
  expires, a new CA is generated and **added** to the `ca.crt` trust bundle in
  every credentials Secret, while the server certificate is still issued by
  the old CA. One year before expiry the new CA takes over and a new server
  certificate is issued from it. The old CA stays in the bundle until it
  expires, so the operator verifies (and reloads) the server throughout: no
  restart. Clients that mount `ca.crt` from a credentials Secret (see
  [Client configuration](#client-configuration)) pick up the new CA through
  kubelet's Secret refresh, two years before they need it.
- If `<cluster>-ca` is deleted, a new CA and server certificate are generated.
  The old CA is not trusted any more, so the operator restarts the pod (see
  [Certificate rotation](#certificate-rotation)) and clients must pick up the
  new `ca.crt`.

### cert-manager (`issuerRef`)

```yaml
spec:
  tls:
    issuerRef:
      name: my-ca-issuer     # an Issuer in the Cluster namespace
      kind: Issuer           # default; or ClusterIssuer, or an external issuer kind
      # group: cert-manager.io   # default; set it for external issuers
```

The operator creates a cert-manager `Certificate` named `<cluster>-server`,
owned by the Cluster, for the same DNS names as the self-managed
certificate, with `secretName: <cluster>-server-tls`. cert-manager issues and
renews it; the Secret then goes through the same validation, mounting and
reload as a Secret you provide. The operator adds an owner reference to that
Secret so it is deleted with the Cluster (cert-manager does not delete the
Secrets of deleted Certificates by default).

- **The issuer must populate `ca.crt`** (CA, Vault and self-signed issuers
  do; ACME issuers do not).
- While the certificate is not issued yet, `TLSReady` is `False` with reason
  `CertificatePending` and the Certificate's `Ready` condition in the message;
  the StatefulSet is not touched until the Secret exists.
- **Without cert-manager** (the `cert-manager.io/v1` `Certificate` API is not
  installed), `TLSReady` is `False` with reason `CertManagerUnavailable`; the
  Cluster keeps running as before and is retried every minute, so installing
  cert-manager later picks it up. The operator itself starts and runs normally
  without cert-manager.
- A `Certificate` named `<cluster>-server` that the Cluster does not own is
  never modified (`CertificatePending` with an explanation).
- RBAC: the operator's ClusterRole includes `certificates.cert-manager.io`
  (create, get, list, watch, update, patch, delete).

### Your own Secret (`secretName`)

`secretName` names a Secret in the Cluster's namespace in the
`kubernetes.io/tls` layout:

| Key | Content |
|-----|---------|
| `tls.crt` | Server certificate (PEM), optionally followed by intermediates |
| `tls.key` | Private key (PEM) |
| `ca.crt` | CA that issued `tls.crt` (PEM). Required: the operator and clients verify against it |

The certificate must be valid for `<cluster>.<namespace>.svc.cluster.local`
(the operator and the standbys connect with `sslmode=verify-full` to that
name) and allow server authentication. Add any other names your clients use,
such as `<cluster>.<namespace>.svc` and `<cluster>`, and, for clients of the
standbys, `<cluster>-ro.<namespace>.svc.cluster.local`. Every instance serves
the same certificate.

A cert-manager `Certificate` produces exactly this layout (or let the
operator create it with [`issuerRef`](#cert-manager-issuerref)). Example with a
namespace-local CA:

```yaml
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: production-db-tls
  namespace: databases
spec:
  secretName: production-db-tls
  dnsNames:
    - production-db.databases.svc.cluster.local
    - production-db.databases.svc
    - production-db
  usages: [server auth, digital signature, key encipherment]
  issuerRef:
    name: my-ca-issuer     # a CA Issuer, so that ca.crt is populated
    kind: Issuer
```

Issuers that do not populate `ca.crt` (for example ACME) are not supported.

### What the operator does

1. **Validates the Secret** (whichever source it comes from) before touching
   the pod: all three keys present,
   `tls.crt`/`tls.key` form a key pair, and the certificate chains to `ca.crt`,
   is currently valid and names the Service host. On failure the `TLSReady`
   condition is `False` with reason `InvalidTLSSecret`, an `InvalidTLSSecret`
   Warning event is recorded, and the StatefulSet is **left unchanged** (for a
   new Cluster it is not created until the Secret is fixed). The Secret is
   watched, so fixing it resumes reconciliation.
2. **Configures the server:** mounts the Secret read-only at `/etc/pgop/tls`
   (mode `0640`, readable by the postgres group through `fsGroup`) and starts
   PostgreSQL with `ssl=on`, `ssl_cert_file`, `ssl_key_file` and
   `ssl_min_protocol_version`.
3. **Requires TLS** (`requireTLS: true`): creates a ConfigMap `<cluster>-hba`
   (owned by the Cluster) and starts PostgreSQL with `hba_file` pointing at it:

    ```
    local     all  all              trust
    hostssl   all  all  0.0.0.0/0   scram-sha-256
    hostssl   all  all  ::/0        scram-sha-256
    hostnossl all  all  all         reject
    ```

    Unix-socket connections (probes, the password-sync hook) are unaffected.
    `$PGDATA/pg_hba.conf` is never modified. With `requireTLS: false` the
    image's own `pg_hba.conf` is used and plaintext connections keep working.
    Clusters with standbys always use a managed `pg_hba.conf`, which also
    allows replication connections of `pgop_replicator` (over TLS when
    `requireTLS` is set); see [Replication](replication.md#pg_hbaconf).
4. **Confirms TLS is live:** once the pods are ready, the operator performs a
   TLS handshake against the Service (and against each standby pod) and checks
   that the server presents the certificate from the Secret. Then `TLSReady` becomes `True` (reason
   `TLSActive`) and `status.tlsSecretHash` is set.
5. **Connects securely:** while `TLSReady` is `True` the Role and Database
   controllers connect with `sslmode=verify-full`, verifying against `ca.crt`.
   While TLS is enabled but not yet confirmed (the pod is restarting onto TLS,
   or a rotated certificate is not loaded yet) they use `sslmode=prefer`, which
   still negotiates TLS when the server offers it.
6. **Publishes client settings:** the Cluster, Role and Database credentials
   Secrets get `sslmode` (`verify-full` while `TLSReady` is `True`, `prefer`
   while TLS is pending, `disable` without `spec.tls`), `ca.crt` (only while
   `TLSReady` is `True`) and a `uri`. Existing Secrets are updated in place;
   passwords are not changed.

Enabling or disabling TLS (or changing `requireTLS` / `minProtocolVersion`)
changes the pod template, so the PostgreSQL pods **restart** once (standbys
first, the primary last).

### Client configuration

A URI cannot carry the CA, so clients using `verify-full` mount `ca.crt` from
their credentials Secret and point libpq at it:

<!-- pgop-validate: skip (container spec excerpt) -->
```yaml
env:
  - name: DATABASE_URL
    valueFrom: { secretKeyRef: { name: myapp-app-user-credentials, key: uri } }
  - name: PGSSLROOTCERT
    value: /etc/pgop-ca/ca.crt
volumeMounts:
  - name: pg-ca
    mountPath: /etc/pgop-ca
    readOnly: true
volumes:
  - name: pg-ca
    secret:
      secretName: myapp-app-user-credentials
      items: [{ key: ca.crt, path: ca.crt }]
```

`ca.crt` only exists while TLS is active; mark the volume `optional: true` if
the pod may start before that.

### Certificate rotation

Renewing a certificate does not restart the pod. When the Secret changes
(cert-manager and the self-managed CA renew certificates automatically), the
operator re-validates it and, if the running server still presents the old
certificate, runs `SELECT pg_reload_conf()`; PostgreSQL re-reads the
certificate files on reload. Standbys are checked and reloaded the same way,
each through its pod address (the certificate is still verified for the
Service name). Kubelet propagates Secret updates into the pod
with a delay of up to about a minute, so `TLSReady` is briefly `False` (reason
`CertificateReloading`) and the operator retries until the new certificate is
served.

The reload connection is verified against the **current** `ca.crt`, and the
operator never falls back to an unverified connection. If the old certificate
does not verify against the new `ca.crt` (the CA was replaced without an
overlap, or the old certificate already expired), a reload is impossible, so
the operator **restarts the pod** instead: it sets the pod template annotation
`pgop.ruck.io/tls-restart` to the hash of the new certificate, which rolls the
StatefulSet once. The restart happens at most once per certificate, so a
server that keeps presenting an unexpected certificate does not cause a
restart loop. The self-managed CA always overlaps old and new CAs and never
needs this restart, except after `<cluster>-ca` was deleted.

To replace a CA without a restart when you manage the certificate yourself,
put both the old and the new CA into `ca.crt` first, then switch `tls.crt` to
a certificate from the new CA.

### Turning TLS off

Removing `spec.tls` restarts the pod without `ssl=on` and without `hba_file`,
so PostgreSQL uses the `pg_hba.conf` in its data directory again (the image
default: password authentication over any address). The `<cluster>-hba`
ConfigMap is deleted, the `TLSReady` condition is removed, and the credentials
Secrets switch back to `sslmode=disable` and lose `ca.crt`. The operator's
`Certificate` (issuerRef) or self-managed CA and server Secrets are deleted;
turning the self-managed CA on again generates a new CA.

### Backups and restores

Logical backup Jobs (`pg_dump`, created from the `Backup` CronJobs) and logical
restore Jobs (`pg_restore`) connect the same way the operator does. They read
the Cluster credentials Secret when the Job pod starts:

- `PGSSLMODE` comes from the Secret's `sslmode` key: `verify-full` while
  `TLSReady` is `True`, `prefer` while TLS is pending, and `disable` without
  `spec.tls`;
- the Secret's `ca.crt` (the server CA) is mounted at `/etc/pgop/pg-ca/ca.crt`
  and `PGSSLROOTCERT` points to it;
- `PGHOST` is the Service name `<cluster>.<namespace>.svc.cluster.local`, which
  is the name `verify-full` checks against the certificate, and which only
  routes to the primary.

None of this is written into the CronJob, so turning TLS on or off, renewing
the certificate or rotating the CA needs no CronJob change: the next Job
simply uses the current settings. Each Job logs the `sslmode` it used
(`pg_dump: host=… sslmode=verify-full`).

The operator also keeps the backup CronJobs in step with what it generates.
CronJobs created by an older pgop version are updated when the operator
starts, and changes to the Cluster spec (for example its image or port) are
applied to its backup CronJobs. `spec.suspend` is left as you set it.

Physical (pgBackRest) backups and restores do not use libpq over the network,
so `spec.tls` does not change them:

- The backup Job reaches the data directory through the pgBackRest TLS server
  in the Cluster pod, with mutual TLS from a separate, operator-managed CA
  (see [Backups → pgBackRest TLS](backups.md#pgbackrest-tls)). pgBackRest
  itself connects to PostgreSQL over the pod's Unix socket.
- `pgbackrest restore` writes the data directory directly and opens no
  database connection.

The S3 repository connection always uses HTTPS and verifies the endpoint's
certificate (`caSecretRef` adds a private CA).

### Limitations

- While TLS is enabled but not yet confirmed (for example during the restart
  onto TLS), backup and restore Jobs use `sslmode=prefer`. The connection is
  encrypted but the server certificate is not verified, just as for the
  operator's own connections.
- An operator running outside the cluster (`make run`) cannot reach the
  Service DNS name, so `TLSReady` stays `False` (`WaitingForServer`).
- The self-managed CA's lifetimes (10 year CA, 90 day server certificate)
  and the requested DNS names are not configurable. Use `issuerRef` or
  `secretName` for other names (for example an external load balancer).

### FIPS

pgop does not configure FIPS mode itself. For a FIPS 140 deployment:

- **Operator:** build the operator binary with the Go FIPS 140 module
  (`GOFIPS140=v1.0.0` at build time, or `GODEBUG=fips140=on`/`only` at run
  time). The operator's TLS (verify-full connections and the certificate
  probe) then uses FIPS-approved algorithms only.
- **Server:** TLS on the server is provided by the PostgreSQL image's OpenSSL.
  Use an image whose OpenSSL runs a validated FIPS provider in FIPS mode.
- **Certificates:** use FIPS-approved key types and sizes (RSA ≥ 2048 or ECDSA
  P-256/P-384) and set `minProtocolVersion` to `TLSv1.2` or higher.
- **Authentication:** password authentication over TCP uses `scram-sha-256`.
  Avoid `md5` password hashes (not FIPS-approved); PostgreSQL 14+ defaults to
  SCRAM.
