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
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

const (
	databaseFinalizer = "pgop.ruck.io/database-finalizer"
)

// DatabaseReconciler reconciles a Database object
type DatabaseReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// APIReader reads the Database uncached when the record of a database
	// pgop just created cannot be saved on a stale copy (recordCreated).
	APIReader client.Reader
}

// statusSaver returns the saver the grant reconcilers record their intended
// additions with: a status write that never drops ledger entries.
func (r *DatabaseReconciler) statusSaver(database *postgresv1alpha1.Database) statusSaver {
	return func(ctx context.Context) error { return r.saveStatus(ctx, database) }
}

// +kubebuilder:rbac:groups=pgop.ruck.io,resources=databases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=databases/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=databases/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=pgop.ruck.io,resources=roles,verbs=get;list;watch

func (r *DatabaseReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := logf.FromContext(ctx)

	// Fetch the Database instance
	database := &postgresv1alpha1.Database{}
	err := r.Get(ctx, req.NamespacedName, database)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Handle deletion before attempting cluster connection
	if database.DeletionTimestamp != nil {
		if controllerutil.ContainsFinalizer(database, databaseFinalizer) {
			cluster, err := r.getCluster(ctx, database)
			if err != nil && !apierrors.IsNotFound(err) {
				log.Error(err, "Failed to get Cluster during deletion")
				return ctrl.Result{}, err
			}
			if err == nil {
				if err := r.dropPostgresDatabase(ctx, cluster, database); err != nil {
					log.Error(err, "Failed to drop database")
					return ctrl.Result{}, err
				}
			} else {
				log.Info("Cluster not found during deletion, skipping PG cleanup")
			}

			base := database.DeepCopy()
			controllerutil.RemoveFinalizer(database, databaseFinalizer)
			if err := r.Patch(ctx, database, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// The maintenance and template databases are never managed (owning
	// template1 would let the owner plant objects in every future database),
	// and of two Databases of a Cluster that resolve to the same PostgreSQL
	// name only the older one is reconciled.
	pgName := database.PostgresName()
	if err := r.checkSpec(ctx, database, pgName); err != nil {
		return r.updateStatus(ctx, database, false, nil, err)
	}

	// Get the referenced cluster
	cluster, err := r.getCluster(ctx, database)
	if err != nil {
		log.Error(err, "Failed to get Cluster")
		return r.updateStatus(ctx, database, false, nil, err)
	}

	// Check if cluster is ready
	if !cluster.Status.Ready {
		log.Info("Cluster not ready, requeuing")
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Resolve spec.owner (a Role resource name) to its PostgreSQL role name.
	// Done before connecting so a missing/unready owner is reported cheaply.
	ownerRole, err := r.resolveOwnerRole(ctx, database)
	if err != nil {
		log.Info("Owner role not available", "reason", err.Error())
		return r.updateStatus(ctx, database, false, nil, err)
	}
	ownerPGName := ""
	if ownerRole != nil {
		ownerPGName = ownerRole.PostgresName()
	}

	// Get operator credentials for admin connection
	adminClient, err := newOperatorClient(ctx, r.Client, cluster, defaultDatabaseName)
	if err != nil {
		log.Error(err, "Failed to create PostgreSQL admin client")
		return r.updateStatus(ctx, database, false, nil, err)
	}
	defer func() { _ = adminClient.Close() }()

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(database, databaseFinalizer) {
		base := database.DeepCopy()
		controllerutil.AddFinalizer(database, databaseFinalizer)
		if err := r.Patch(ctx, database, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Create the database, or update the owner of one this Database owns
	// (it carries the Database's signed ownership marker).
	signer, err := loadMarkerSigner(ctx, r.Client, cluster)
	if err != nil {
		return r.updateStatus(ctx, database, false, nil, err)
	}
	recorded, err := r.databaseRecorded(ctx, database, cluster, pgName)
	if err != nil {
		return r.updateStatus(ctx, database, false, nil, err)
	}
	if err := ensureDatabase(ctx, adminClient, database, cluster, signer, pgName, ownerPGName, recorded,
		func(ctx context.Context) error {
			return recordCreated(ctx, r.Status(), r.APIReader, database,
				statusRecord{nameField: "databaseName", name: pgName, clusterUID: string(cluster.UID)})
		}); err != nil {
		log.Error(err, "Failed to create database")
		return r.updateStatus(ctx, database, false, nil, err)
	}

	// Settings, database grants and PUBLIC's database privileges. A problem
	// with them (a grantee that does not exist yet or is not allowed, a
	// setting that is not allowed) does not hold up the extensions, schemas
	// and credentials below: it is reported once those are done, and the
	// Database stays not ready until it is fixed.
	checker, accessErr, err := r.reconcileDatabaseAccess(ctx, adminClient, database, cluster, signer, pgName)
	if err != nil {
		return r.updateStatus(ctx, database, false, nil, err)
	}

	// Get a connection to the new database to install extensions and create
	// schemas. Its owner can turn connections off, for superusers too.
	if allow, err := adminClient.DatabaseAllowsConnections(ctx, pgName); err != nil || !allow {
		if err == nil {
			err = &conditionError{reason: ReasonDatabaseNotConnectable, err: fmt.Errorf(
				"the database %s does not allow connections (ALTER DATABASE %s WITH ALLOW_CONNECTIONS true); "+
					"its extensions and schemas cannot be reconciled", pgName, pgName)}
		}
		return r.updateStatus(ctx, database, false, nil, errors.Join(err, accessErr))
	}
	dbClient, err := newOperatorClient(ctx, r.Client, cluster, pgName)
	if err != nil {
		log.Error(err, "Failed to create PostgreSQL database client")
		return r.updateStatus(ctx, database, false, nil, err)
	}
	defer func() { _ = dbClient.Close() }()

	// Create the schemas first (extensions may be installed into them),
	// then install and update the extensions (only trusted ones and those
	// the Cluster's rolePolicy allows, and only into schemas no untrusted
	// role can write to), then apply the schema and extension grants.
	// Refused schemas, extensions and grants are reported once the rest is
	// done.
	createdSchemas, refusedErr, err := reconcileSchemas(ctx, dbClient, database, ownerPGName, checker)
	if err != nil {
		log.Error(err, "Failed to reconcile schemas")
		return r.updateStatus(ctx, database, false, createdSchemas, err)
	}
	accessErr = errors.Join(refusedErr, accessErr)
	extStates, extErr := reconcileExtensions(ctx, dbClient, database, cluster.Spec.RolePolicy, createdSchemas, r.statusSaver(database))
	if extErr != nil {
		log.Error(extErr, "Failed to reconcile extensions")
	}
	// Schema grants and PUBLIC's privileges on the schema public, once every
	// schema exists, then the grants on the extensions' objects, then the
	// grants on the schemas' objects and the default privileges. Like the
	// database grants, a problem here is reported after the credentials
	// Secret is reconciled.
	accessErr = errors.Join(extErr, accessErr,
		reconcileSchemaAccess(ctx, dbClient, database, pgName, createdSchemas, checker, r.statusSaver(database)),
		reconcileExtensionAccess(ctx, dbClient, database, extStates, checker, r.statusSaver(database)),
		reconcileObjectAccess(ctx, dbClient, dbClient.ServerVersionNum, database, createdSchemas, checker, r.statusSaver(database)))

	if err := r.reconcileCredentialsSecret(ctx, database, ownerRole, cluster); err != nil {
		log.Error(err, "Failed to reconcile database credentials secret")
		return r.updateStatus(ctx, database, false, createdSchemas, err)
	}

	if accessErr != nil {
		return r.updateStatus(ctx, database, false, createdSchemas, accessErr)
	}

	log.Info("Database reconciled successfully")
	return r.updateStatus(ctx, database, true, createdSchemas, nil)
}

// schemaClient is the subset of *postgres.Client used to create schemas and
// decide which existing schemas a Database manages.
type schemaClient interface {
	SchemaOwner(ctx context.Context, name string) (info postgres.SchemaInfo, exists bool, err error)
	CurrentDatabaseOwner(ctx context.Context) (string, error)
	CreateSchema(ctx context.Context, name, owner string) error
	AlterSchemaOwner(ctx context.Context, name, owner string) error
	LookupRole(ctx context.Context, name string) (*postgres.ReachableRole, error)
}

var _ schemaClient = (*postgres.Client)(nil)

// pgDatabaseOwnerRole is the predefined role that stands for the owner of
// the current database (it owns the schema public since PostgreSQL 15).
const pgDatabaseOwnerRole = "pg_database_owner"

// schemaOwnerProblem checks the declared owner of schema with the grantee
// policy (owners; nil skips the check). It returns a message when the owner is
// refused, or one when it is missing or being deleted (to retry); both are
// empty when the owner is allowed or undeclared.
func schemaOwnerProblem(ctx context.Context, owners *granteeChecker, schema postgresv1alpha1.SchemaSpec,
) (refused, pending string, err error) {
	if owners == nil || schema.Owner == "" {
		return "", "", nil
	}
	res, err := owners.checkOwner(ctx, schema.Owner)
	if err != nil {
		return "", "", err
	}
	field := fmt.Sprintf("schemas[%s].owner", schema.Name)
	switch res.verdict {
	case granteeRefused:
		refused = fmt.Sprintf("%s: %s %s", field, schema.Owner, res.problem)
	case granteeMissing:
		pending = fmt.Sprintf("%s: PostgreSQL role %q does not exist yet", field, schema.Owner)
	case granteePaused:
		pending = fmt.Sprintf("%s: %s: the Role is being deleted", field, schema.Owner)
	}
	return refused, pending, nil
}

// reconcileSchemas creates the Database's schemas and sets the owner of the
// ones it manages (their grants are applied by reconcileSchemaGrants). A
// schema is managed when the Database created it (it is recorded in
// status.createdSchemas) or, for an existing schema, when it is owned by a
// role that is not a superuser and is the schema's declared owner, the
// database's owner when it is the owner Role the Database declares
// (ownerPGName; a database adopted without spec.owner may keep an owner no
// Role manages), or pg_database_owner. Any other existing schema (one an
// extension script, the operator or another role created) is left alone:
// its owner is not changed and no grants are applied on it (reason
// SchemaNotManaged), except the schema public owned by the bootstrap
// superuser (databases created before PostgreSQL 15), which is managed for
// grants but never re-owned. System schemas are refused (SchemaNotAllowed). A schema
// without a declared owner is created owned by the database's owner. A
// declared owner is checked with the grantee policy (owners; nil skips the
// check): a schema whose owner is refused is neither created nor re-owned
// (reason GranteeNotAllowed), and one whose owner is missing or being
// deleted is retried. It returns the managed schemas, an error listing the refused ones (nil when
// none) and the error that stopped it.
type schemaState struct {
	managed    bool
	refused    string
	pending    string
	notManaged string
}

func reconcileSchema(ctx context.Context, pg schemaClient, ownerPGName, dbOwner string,
	owners *granteeChecker, schema postgresv1alpha1.SchemaSpec, recorded map[string]bool) (schemaState, error) {
	state := schemaState{}
	refused, pending, err := schemaOwnerProblem(ctx, owners, schema)
	if err != nil {
		return state, err
	}
	if refused != "" || pending != "" {
		if refused != "" {
			state.refused = refused
		} else {
			state.pending = pending
		}
		if recorded[schema.Name] {
			state.managed = true
		}
		return state, nil
	}
	info, exists, err := pg.SchemaOwner(ctx, schema.Name)
	if err != nil {
		return state, err
	}
	if !exists {
		createAs := schema.Owner
		if createAs == "" {
			createAs = dbOwner
		}
		if err := pg.CreateSchema(ctx, schema.Name, createAs); err != nil {
			if errors.Is(err, postgres.ErrObjectExists) {
				state.notManaged = schema.Name + " (created by someone else meanwhile)"
				return state, nil
			}
			return state, fmt.Errorf("schema %q: %w", schema.Name, err)
		}
		state.managed = true
		return state, nil
	}
	if schema.Name == publicSchemaName && info.OwnerIsBootstrap {
		// Before PostgreSQL 15 every database's schema public is owned by
		// the bootstrap superuser (and PUBLIC may create in it). It is
		// managed for grants only: pgop never changes its owner.
		state.managed = true
		return state, nil
	}
	owner := info.Owner
	allowed := recorded[schema.Name]
	ownedByDeclaredDBOwner := owner == dbOwner && ownerPGName != "" && dbOwner == ownerPGName
	if !allowed && (owner == schema.Owner || ownedByDeclaredDBOwner || owner == pgDatabaseOwnerRole) {
		r, err := pg.LookupRole(ctx, owner)
		if err != nil {
			return state, err
		}
		allowed = r != nil && !r.Superuser
	}
	if !allowed {
		state.notManaged = fmt.Sprintf("%s (owned by %s)", schema.Name, owner)
		return state, nil
	}
	if schema.Owner != "" && owner != schema.Owner {
		if err := pg.AlterSchemaOwner(ctx, schema.Name, schema.Owner); err != nil {
			return state, fmt.Errorf("schema %q: %w", schema.Name, err)
		}
	}
	state.managed = true
	return state, nil
}

func reconcileSchemas(ctx context.Context, pg schemaClient, database *postgresv1alpha1.Database, ownerPGName string,
	owners *granteeChecker) (managed []string, refusedErr, err error) {
	recorded := map[string]bool{}
	for _, s := range database.Status.CreatedSchemas {
		recorded[s] = true
	}
	managed = make([]string, 0, len(database.Spec.Schemas))
	// On an error, schemas not reached yet keep their record.
	keepRecorded := func(from int) []string {
		for _, s := range database.Spec.Schemas[from:] {
			if recorded[s.Name] {
				managed = append(managed, s.Name)
			}
		}
		return managed
	}
	dbOwner, err := pg.CurrentDatabaseOwner(ctx)
	if err != nil {
		return keepRecorded(0), nil, err
	}
	var system, notManaged, ownerRefused, ownerPending []string
	for i, schema := range database.Spec.Schemas {
		if systemSchemaName(schema.Name) {
			system = append(system, schema.Name)
			continue
		}
		state, err := reconcileSchema(ctx, pg, ownerPGName, dbOwner, owners, schema, recorded)
		if err != nil {
			return keepRecorded(i), nil, err
		}
		switch {
		case state.refused != "":
			ownerRefused = append(ownerRefused, state.refused)
			if recorded[schema.Name] {
				managed = append(managed, schema.Name)
			}
		case state.pending != "":
			ownerPending = append(ownerPending, state.pending)
			if recorded[schema.Name] {
				managed = append(managed, schema.Name)
			}
		case state.notManaged != "":
			notManaged = append(notManaged, state.notManaged)
		case state.managed:
			managed = append(managed, schema.Name)
		}
	}
	var errs []error
	if len(system) > 0 {
		errs = append(errs, &conditionError{reason: ReasonSchemaNotAllowed, err: fmt.Errorf(
			"system schemas cannot be managed: %s", strings.Join(system, ", "))})
	}
	if len(ownerRefused) > 0 {
		errs = append(errs, &conditionError{reason: ReasonGranteeNotAllowed, err: fmt.Errorf(
			"schema owners not allowed (those schemas are neither created nor re-owned): %s",
			strings.Join(ownerRefused, "; "))})
	}
	if len(ownerPending) > 0 {
		errs = append(errs, errors.New(strings.Join(ownerPending, "; ")))
	}
	if len(notManaged) > 0 {
		errs = append(errs, &conditionError{reason: ReasonSchemaNotManaged, err: fmt.Errorf(
			"existing schemas this Database did not create and that are not owned by the declared owner or the "+
				"database owner (or are owned by a superuser) are left alone, without owner change or grants: %s",
			strings.Join(notManaged, ", "))})
	}
	return managed, errors.Join(errs...), nil
}

// databaseOwnershipClient is the subset of *postgres.Client used to create a
// database and keep track of who owns it.
type databaseOwnershipClient interface {
	DatabaseComment(ctx context.Context, name string) (exists bool, comment string, err error)
	CommentOnDatabase(ctx context.Context, name, comment string) error
	CreateDatabase(ctx context.Context, name, owner string, createOnly bool) error
}

// ensureDatabase creates the PostgreSQL database pgName with the Database's
// signed ownership marker, or updates the owner of a database the Database
// owns (see decideOwnership): one recorded in status.databaseName, or one a
// Cluster editor allowlisted in rolePolicy.adoptableDatabases. Any other
// existing database is left alone (reason DatabaseNotManaged). It records
// pgName in status.databaseName once the database exists.
func ensureDatabase(ctx context.Context, pg databaseOwnershipClient, database *postgresv1alpha1.Database,
	cluster *postgresv1alpha1.Cluster, signer markerSigner, pgName, owner string, recorded bool, record statusSaver) error {
	marker := signer.marker(markerKindDatabase, database.Name)
	exists, comment, err := pg.DatabaseComment(ctx, pgName)
	if err != nil {
		return err
	}
	decision := decideOwnership(signer, markerKindDatabase, database.Name, exists, comment, recorded,
		cluster.Spec.RolePolicy.AllowsAdoptingDatabase(pgName))
	if decision == notOwned {
		return &conditionError{reason: ReasonDatabaseNotManaged, err: errors.New(notManagedMessage("database", pgName, recorded))}
	}
	// A database pgop decided to create is only ever created: if someone
	// created it in the meantime, pgop does not change its owner.
	if err := pg.CreateDatabase(ctx, pgName, owner, decision == ownedAbsent); err != nil {
		if errors.Is(err, postgres.ErrObjectExists) {
			return &conditionError{reason: ReasonDatabaseNotManaged, err: fmt.Errorf(
				"the PostgreSQL database %s was created by someone else while pgop was creating it; "+
					"pgop does not take it over: %w", pgName, err)}
		}
		return err
	}
	// Record the name (and Cluster) now, so a failed COMMENT is retried as
	// a recorded database and deletion still finds it.
	database.Status.DatabaseName = pgName
	database.Status.ClusterUID = string(cluster.UID)
	if !recorded && record != nil {
		// On failure the status write at the end of the reconcile tries
		// again; stopping here would leave the database unrecorded for sure.
		// CREATE DATABASE cannot share a transaction with this write (nor
		// with the COMMENT), so an operator crash right between the two
		// still leaves an unrecorded database (DatabaseNotManaged, remedy:
		// rolePolicy.adoptableDatabases); the window is this one call.
		if err := record(ctx); err != nil {
			logf.FromContext(ctx).Error(err, "Failed to save the record of the new database; retrying with the status", "database", pgName)
		}
	}
	if comment != marker {
		return pg.CommentOnDatabase(ctx, pgName, marker)
	}
	return nil
}

// databaseRecorded reports whether database's status records pgName as
// created or adopted on cluster, the Cluster it references now (see
// roleRecorded). A status written before clusterUID existed counts only when
// the Database's credentials Secret exists, is controlled by the Database and
// points at this Cluster's host.
func (r *DatabaseReconciler) databaseRecorded(ctx context.Context, database *postgresv1alpha1.Database,
	cluster *postgresv1alpha1.Cluster, pgName string) (bool, error) {
	if pgName == "" || database.Status.DatabaseName != pgName {
		return false, nil
	}
	if database.Status.ClusterUID != "" {
		return database.Status.ClusterUID == string(cluster.UID), nil
	}
	if database.Spec.Owner == "" {
		return false, nil
	}
	secret := &corev1.Secret{}
	err := r.Get(ctx, types.NamespacedName{Name: database.Name + "-" + database.Spec.Owner + "-credentials",
		Namespace: database.Namespace}, secret)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return metav1.IsControlledBy(secret, database) && string(secret.Data[SecretKeyHost]) == clusterHost(cluster), nil
}

// checkDatabaseName returns a ReservedName error for a reserved PostgreSQL
// database name and a DuplicateDatabaseName error when an older Database of
// the same Cluster resolves to the same PostgreSQL name.
func (r *DatabaseReconciler) checkDatabaseName(ctx context.Context, database *postgresv1alpha1.Database, pgName string) error {
	if reason := reservedDatabaseName(pgName); reason != "" {
		return &conditionError{reason: ReasonReservedName, err: errors.New(reason)}
	}
	databases := &postgresv1alpha1.DatabaseList{}
	if err := r.List(ctx, databases, client.InNamespace(database.Namespace)); err != nil {
		return fmt.Errorf("failed to list Databases: %w", err)
	}
	for i := range databases.Items {
		other := &databases.Items[i]
		if other.UID != database.UID && other.Spec.ClusterRef.Name == database.Spec.ClusterRef.Name &&
			other.PostgresName() == pgName && createdBefore(other, database) {
			return &conditionError{reason: ReasonDuplicateDatabaseName, err: fmt.Errorf(
				"the Database %q already manages the PostgreSQL database %s on Cluster %q; pick another databaseName",
				other.Name, pgName, database.Spec.ClusterRef.Name)}
		}
	}
	return nil
}

// dropPostgresDatabase drops the Database's PostgreSQL database during
// deletion: exactly the one recorded in status.databaseName, and only when it
// carries this Database's ownership marker (or no comment, for a database an
// earlier pgop created). Nothing is dropped for a reserved name, for a
// Database that lost a name collision, or for a database someone else owns.
func (r *DatabaseReconciler) dropPostgresDatabase(ctx context.Context, cluster *postgresv1alpha1.Cluster, database *postgresv1alpha1.Database) error {
	log := logf.FromContext(ctx)
	pgName := database.Status.DatabaseName
	recorded, err := r.databaseRecorded(ctx, database, cluster, pgName)
	if err != nil {
		return err
	}
	if pgName == "" || !recorded {
		log.Info("No PostgreSQL database recorded for this Database on this Cluster, nothing to drop")
		return nil
	}
	if err := r.checkDatabaseName(ctx, database, pgName); err != nil {
		log.Info("Not dropping the database", "reason", err.Error())
		return nil
	}
	adminClient, err := newOperatorClient(ctx, r.Client, cluster, defaultDatabaseName)
	if err != nil {
		return err
	}
	defer func() { _ = adminClient.Close() }()
	exists, comment, err := adminClient.DatabaseComment(ctx, pgName)
	if err != nil || !exists {
		return err
	}
	signer, err := loadMarkerSigner(ctx, r.Client, cluster)
	if err != nil {
		log.Info("Ownership-marker key not available; only unmarked databases can be dropped", "reason", err.Error())
	}
	if o := decideOwnership(signer, markerKindDatabase, database.Name, true, comment, true, false); o != owned && o != ownedRemark {
		log.Info("Not dropping a database this Database does not own", "database", pgName)
		return nil
	}
	return adminClient.DropDatabase(ctx, pgName)
}

// reconcileSettingsAndGrants applies the per-database settings (ALTER
// DATABASE ... SET/RESET; they only affect new sessions, so they are applied
// before the database connection used for extensions is opened), the
// database-level grants and PUBLIC's database privileges. Each is attempted
// even when another fails.
func reconcileSettingsAndGrants(ctx context.Context, pg databaseGrantClient, database *postgresv1alpha1.Database,
	pgName string, policy *postgresv1alpha1.RolePolicySpec, checker *granteeChecker, save statusSaver) error {
	return errors.Join(
		reconcileDatabaseSettings(ctx, pg, database, pgName, policy),
		reconcileDatabaseGrants(ctx, pg, database, pgName, checker, save),
		reconcilePublicPrivileges(ctx, pg, database, pgName, postgres.ObjectDatabase, save),
	)
}

// reconcileDatabaseAccess builds the grantee policy and runs
// reconcileSettingsAndGrants on the admin connection. err is set only when
// the policy cannot be built; accessErr reports problems with the settings
// and grants, which do not hold up the rest of the reconcile.
func (r *DatabaseReconciler) reconcileDatabaseAccess(ctx context.Context, pg *postgres.Client, database *postgresv1alpha1.Database,
	cluster *postgresv1alpha1.Cluster, signer markerSigner, pgName string) (checker *granteeChecker, accessErr, err error) {
	checker, err = r.granteeChecker(ctx, pg, database, cluster, signer)
	if err != nil {
		return nil, nil, err
	}
	accessErr = reconcileSettingsAndGrants(ctx, pg, database, pgName, cluster.Spec.RolePolicy, checker, r.statusSaver(database))
	if accessErr != nil {
		logf.FromContext(ctx).Error(accessErr, "Failed to reconcile database settings or grants")
	}
	return checker, accessErr, nil
}

// setOf returns the elements of s as a set.
func setOf(s []string) map[string]bool {
	out := make(map[string]bool, len(s))
	for _, x := range s {
		out[x] = true
	}
	return out
}

// reconcileSchemaAccess applies the grants on the schemas the Database
// manages and PUBLIC's privileges on the schema public, on a connection to
// the database.
func reconcileSchemaAccess(ctx context.Context, pg *postgres.Client, database *postgresv1alpha1.Database, pgName string,
	managedSchemas []string, checker *granteeChecker, save statusSaver) error {
	err := errors.Join(
		reconcileSchemaGrants(ctx, pg, database, setOf(managedSchemas), checker, save),
		reconcilePublicPrivileges(ctx, pg, database, pgName, postgres.ObjectSchema, save),
	)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to reconcile schema grants")
	}
	return err
}

// granteeChecker returns the grantee policy for the Database's grants: the
// Cluster's rolePolicy, the roles the Cluster's Roles manage, and the Roles
// being deleted (their grants are paused, so they are not re-applied while
// the Role controller revokes them and drops the role).
func (r *DatabaseReconciler) granteeChecker(ctx context.Context, pg granteeClient, database *postgresv1alpha1.Database,
	cluster *postgresv1alpha1.Cluster, signer markerSigner) (*granteeChecker, error) {
	roles, err := listClusterRoles(ctx, r.Client, database.Namespace, database.Spec.ClusterRef.Name)
	if err != nil {
		return nil, err
	}
	deleting := map[string]bool{}
	for _, role := range roles {
		if role.DeletionTimestamp != nil {
			deleting[role.PostgresName()] = true
		}
	}
	return &granteeChecker{
		pg:       pg,
		policy:   cluster.Spec.RolePolicy,
		managed:  managedRolesOf(roles, cluster, signer),
		deleting: deleting,
	}, nil
}

// resolveOwnerRole returns the Role named by spec.owner, or nil when no owner
// is set. It returns an error when the Role does not exist or is not Ready yet,
// since CREATE DATABASE ... OWNER requires the PostgreSQL role to exist.
func (r *DatabaseReconciler) resolveOwnerRole(ctx context.Context, database *postgresv1alpha1.Database) (*postgresv1alpha1.Role, error) {
	if database.Spec.Owner == "" {
		return nil, nil
	}
	role := &postgresv1alpha1.Role{}
	if err := r.Get(ctx, types.NamespacedName{Name: database.Spec.Owner, Namespace: database.Namespace}, role); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("owner Role %q not found in namespace %q", database.Spec.Owner, database.Namespace)
		}
		return nil, fmt.Errorf("failed to get owner Role %q: %w", database.Spec.Owner, err)
	}
	if !role.Status.Ready {
		return nil, fmt.Errorf("owner Role %q is not ready", database.Spec.Owner)
	}
	return role, nil
}

// checkSpec runs the checks that need neither the Cluster nor a connection:
// the database name (checkDatabaseName) and the owner's Cluster
// (checkOwnerCluster). They run before the Cluster is fetched, so a Cluster
// that is missing or not ready does not hold them up.
func (r *DatabaseReconciler) checkSpec(ctx context.Context, database *postgresv1alpha1.Database, pgName string) error {
	if err := r.checkDatabaseName(ctx, database, pgName); err != nil {
		return err
	}
	return r.checkOwnerCluster(ctx, database)
}

// checkOwnerCluster refuses an owner Role of another Cluster (reason
// OwnerOnOtherCluster): its PostgreSQL name is not a role of this Cluster,
// and its password is not this Database's to hand out. First it deletes
// the credentials Secrets this Database wrote for such Roles
// (deleteForeignOwnerSecrets), also after spec.owner has changed.
func (r *DatabaseReconciler) checkOwnerCluster(ctx context.Context, database *postgresv1alpha1.Database) error {
	if err := r.deleteForeignOwnerSecrets(ctx, database); err != nil {
		return err
	}
	if database.Spec.Owner == "" {
		return nil
	}
	role := &postgresv1alpha1.Role{}
	if err := r.Get(ctx, types.NamespacedName{Name: database.Spec.Owner, Namespace: database.Namespace}, role); err != nil {
		// A missing owner is reported by resolveOwnerRole.
		return client.IgnoreNotFound(err)
	}
	if role.Spec.ClusterRef.Name == database.Spec.ClusterRef.Name {
		return nil
	}
	return &conditionError{reason: ReasonOwnerOnOtherCluster, err: fmt.Errorf(
		"owner Role %q is a Role of Cluster %q, not of this Database's Cluster %q: spec.owner names a Role object "+
			"(its metadata.name) of the same Cluster; create a Role for Cluster %q and name it in spec.owner",
		database.Spec.Owner, role.Spec.ClusterRef.Name, database.Spec.ClusterRef.Name, database.Spec.ClusterRef.Name)}
}

// deleteForeignOwnerSecrets deletes the credentials Secrets
// (<database>-<role>-credentials) this Database controls whose Role is a Role
// of another Cluster: pgop v1.8.0 and older wrote them with that Role's
// password. Secrets of a Role of this Cluster (an earlier owner) stay.
// A status from before status.clusterUID that counts the database as
// created through such a Secret (databaseRecorded) is given its Cluster's
// UID first, so pgop keeps track of the database.
func (r *DatabaseReconciler) deleteForeignOwnerSecrets(ctx context.Context, database *postgresv1alpha1.Database) error {
	secrets := &corev1.SecretList{}
	if err := r.List(ctx, secrets, client.InNamespace(database.Namespace)); err != nil {
		return fmt.Errorf("failed to list Secrets: %w", err)
	}
	prefix := database.Name + "-"
	for i := range secrets.Items {
		secret := &secrets.Items[i]
		roleName, ok := strings.CutSuffix(strings.TrimPrefix(secret.Name, prefix), "-credentials")
		if !ok || !strings.HasPrefix(secret.Name, prefix) || roleName == "" || !metav1.IsControlledBy(secret, database) {
			continue
		}
		role := &postgresv1alpha1.Role{}
		if err := r.Get(ctx, types.NamespacedName{Name: roleName, Namespace: database.Namespace}, role); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return err
		}
		if role.Spec.ClusterRef.Name == database.Spec.ClusterRef.Name {
			continue
		}
		if err := r.keepLegacyRecord(ctx, database, secret); err != nil {
			return err
		}
		if err := r.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		logf.FromContext(ctx).Info("Deleted the credentials Secret of an owner Role of another Cluster",
			"secret", secret.Name, "role", roleName, "roleCluster", role.Spec.ClusterRef.Name)
	}
	return nil
}

// keepLegacyRecord sets status.clusterUID when the status predates it and
// counts the database as created because of secret (see databaseRecorded),
// which is about to be deleted. The status is saved with the reconcile.
func (r *DatabaseReconciler) keepLegacyRecord(ctx context.Context, database *postgresv1alpha1.Database, secret *corev1.Secret) error {
	if database.Status.ClusterUID != "" || database.Status.DatabaseName == "" ||
		secret.Name != database.Name+"-"+database.Spec.Owner+"-credentials" {
		return nil
	}
	cluster, err := r.getCluster(ctx, database)
	if err != nil {
		// Without the Cluster pgop cannot tell; the Secret stays until it can.
		return err
	}
	if string(secret.Data[SecretKeyHost]) == clusterHost(cluster) {
		database.Status.ClusterUID = string(cluster.UID)
	}
	return nil
}

// reconcileCredentialsSecret maintains a per-database Secret combining the
// owner role's credentials with the database connection details. It is
// skipped when there is no owner, or when the owner is a NOLOGIN role (which
// has no credentials Secret).
func (r *DatabaseReconciler) reconcileCredentialsSecret(ctx context.Context, database *postgresv1alpha1.Database, ownerRole *postgresv1alpha1.Role, cluster *postgresv1alpha1.Cluster) error {
	if ownerRole == nil || !ownerRole.Spec.IsLogin() {
		return nil
	}

	// Read the role's credentials secret to obtain the password.
	roleSecretName := ownerRole.Status.SecretName
	if roleSecretName == "" {
		roleSecretName = cluster.Name + "-" + ownerRole.Name + "-credentials"
	}
	roleSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Name: roleSecretName, Namespace: database.Namespace}, roleSecret); err != nil {
		return fmt.Errorf("failed to get role credentials secret %s: %w", roleSecretName, err)
	}

	t, err := clusterClientTLS(ctx, r.Client, cluster)
	if err != nil {
		return err
	}

	data := map[string][]byte{
		SecretKeyUsername: roleSecret.Data[SecretKeyUsername],
		SecretKeyPassword: roleSecret.Data[SecretKeyPassword],
		SecretKeyDatabase: []byte(database.PostgresName()),
	}
	applyConnectionInfo(data, clusterHost(cluster), clusterPort(cluster), database.PostgresName(), t)

	secretName := database.Name + "-" + database.Spec.Owner + "-credentials"
	desired := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: database.Namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: data,
	}
	if err := controllerutil.SetControllerReference(database, desired, r.Scheme); err != nil {
		return fmt.Errorf("failed to set owner reference on credentials secret: %w", err)
	}

	existing := &corev1.Secret{}
	err = r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: database.Namespace}, existing)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return fmt.Errorf("failed to get credentials secret: %w", err)
	}
	if !metav1.IsControlledBy(existing, database) {
		return &conditionError{reason: ReasonCredentialsSecretConflict, err: fmt.Errorf(
			"the Secret %s exists and is not this Database's (no controller reference to it); pgop does not overwrite "+
				"it with the owner's credentials. Rename or delete that Secret, or name the Database differently", secretName)}
	}

	// The Secret is fully derived, so its data is replaced wholesale; this
	// also drops keys that no longer apply (ca.crt once TLS is turned off).
	if apiequality.Semantic.DeepEqual(existing.Data, data) {
		return nil
	}
	existing.Data = data
	return r.Update(ctx, existing)
}

func (r *DatabaseReconciler) getCluster(ctx context.Context, database *postgresv1alpha1.Database) (*postgresv1alpha1.Cluster, error) {
	cluster := &postgresv1alpha1.Cluster{}
	err := r.Get(ctx, types.NamespacedName{
		Name:      database.Spec.ClusterRef.Name,
		Namespace: database.Namespace,
	}, cluster)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster: %w", err)
	}

	return cluster, nil
}

func (r *DatabaseReconciler) updateStatus(ctx context.Context, database *postgresv1alpha1.Database, ready bool, schemas []string, reconcileErr error) (ctrl.Result, error) {
	database.Status.Ready = ready
	// nil means the schemas were not reconciled: keep the record of the
	// schemas the Database manages (it decides which existing schemas it may
	// change).
	if schemas != nil {
		database.Status.CreatedSchemas = schemas
	}

	condition := metav1.Condition{
		Type:               ConditionTypeAvailable,
		ObservedGeneration: database.Generation,
		LastTransitionTime: metav1.Now(),
	}

	if ready {
		condition.Status = metav1.ConditionTrue
		condition.Reason = "DatabaseReady"
		condition.Message = "Database has been created with extensions and schemas"
	} else if reconcileErr != nil {
		condition.Status = metav1.ConditionFalse
		condition.Reason = ReasonReconcileError
		if ce, ok := errors.AsType[*conditionError](reconcileErr); ok {
			condition.Reason = ce.reason
		}
		condition.Message = reconcileErr.Error()
	} else {
		condition.Status = metav1.ConditionFalse
		condition.Reason = "DatabaseNotReady"
		condition.Message = "Database is not ready yet"
	}

	meta.SetStatusCondition(&database.Status.Conditions, condition)

	if err := r.saveStatus(ctx, database); err != nil {
		return ctrl.Result{}, err
	}

	if reconcileErr != nil {
		return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

// databasesForOwnerRole maps a Role to the Databases in its namespace whose
// spec.owner names it, or whose spec.grants, spec.extensions[].grants or
// spec.schemas[] grants, object grants or default privileges name its
// PostgreSQL role, so they reconcile when the owner becomes Ready, a grantee
// is created (and recorded, which the grantee policy requires) or deleted.
func (r *DatabaseReconciler) databasesForOwnerRole(ctx context.Context, obj client.Object) []reconcile.Request {
	databases := &postgresv1alpha1.DatabaseList{}
	if err := r.List(ctx, databases, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Databases for owner Role", "role", obj.GetName())
		return nil
	}
	pgName := ""
	if role, ok := obj.(*postgresv1alpha1.Role); ok {
		pgName = role.PostgresName()
	}
	grantsTo := func(db *postgresv1alpha1.Database) bool {
		if pgName == "" {
			return false
		}
		if slices.ContainsFunc(db.Spec.Grants, func(g postgresv1alpha1.DatabaseGrantSpec) bool { return g.Role == pgName }) ||
			extensionsGrantingTo(db, pgName) || objectAccessNames(db, pgName) {
			return true
		}
		return slices.ContainsFunc(db.Spec.Schemas, func(s postgresv1alpha1.SchemaSpec) bool {
			return slices.ContainsFunc(s.Grants, func(g postgresv1alpha1.GrantSpec) bool { return g.Role == pgName })
		})
	}
	var requests []reconcile.Request
	for i := range databases.Items {
		if databases.Items[i].Spec.Owner == obj.GetName() || grantsTo(&databases.Items[i]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&databases.Items[i])})
		}
	}
	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatabaseReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&postgresv1alpha1.Database{}).
		Owns(&corev1.Secret{}).
		Watches(&postgresv1alpha1.Role{}, handler.EnqueueRequestsFromMapFunc(r.databasesForOwnerRole)).
		// The Database Secret copies the owner's password: follow changes to
		// the role credentials Secret (passwordSecretRef updates, rotations).
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.databasesForRoleSecret),
			builder.WithPredicates(predicate.NewPredicateFuncs(isRoleCredentialsSecret))).
		Watches(&postgresv1alpha1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.databasesForCluster),
			builder.WithPredicates(clusterConnectionOrPolicyChanged)).
		Named("database").
		Complete(r)
}

// databasesForCluster maps a Cluster to the Databases in its namespace that
// reference it, so their credentials Secrets follow port and TLS changes.
func (r *DatabaseReconciler) databasesForCluster(ctx context.Context, obj client.Object) []reconcile.Request {
	databases := &postgresv1alpha1.DatabaseList{}
	if err := r.List(ctx, databases, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Databases for Cluster", "cluster", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range databases.Items {
		if databases.Items[i].Spec.ClusterRef.Name == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&databases.Items[i])})
		}
	}
	return requests
}

// isRoleCredentialsSecret reports whether obj is a role credentials Secret
// created by the Role controller.
func isRoleCredentialsSecret(obj client.Object) bool {
	l := obj.GetLabels()
	return l[LabelAppName] == AppNamePostgresqlRole && l[LabelAppManagedBy] == LabelValuePgop &&
		l[LabelAppInstance] != "" && l[LabelCluster] != ""
}

// databasesForRoleSecret maps a role credentials Secret to the Databases owned
// by that Role on the same Cluster, so their credentials Secrets pick up a
// changed password.
func (r *DatabaseReconciler) databasesForRoleSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	if !isRoleCredentialsSecret(obj) {
		return nil
	}
	roleName, clusterName := obj.GetLabels()[LabelAppInstance], obj.GetLabels()[LabelCluster]
	databases := &postgresv1alpha1.DatabaseList{}
	if err := r.List(ctx, databases, client.InNamespace(obj.GetNamespace())); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list Databases for role Secret", "secret", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for i := range databases.Items {
		db := &databases.Items[i]
		if db.Spec.Owner == roleName && db.Spec.ClusterRef.Name == clusterName {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(db)})
		}
	}
	return requests
}
