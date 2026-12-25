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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/lib/pq"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
	"github.com/ruckc/pgop/internal/postgres"
)

const (
	testReplicationNamespace = "default"
	testStandby1Addr         = "10.0.0.11:5432"
	testStandby2Addr         = "10.0.0.12:5432"
)

var _ = Describe("Replication helpers", func() {
	cluster := func(replicas int32, tls *postgresv1alpha1.ClusterTLSSpec) *postgresv1alpha1.Cluster {
		return &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "pg", Namespace: "ns"},
			Spec:       postgresv1alpha1.ClusterSpec{Replicas: replicas, TLS: tls},
		}
	}

	It("parses only canonical ordinals", func() {
		c := cluster(3, nil)
		for name, want := range map[string]int{"pg-0": 0, "pg-1": 1, "pg-12": 12} {
			got, ok := podOrdinal(c, name)
			Expect(ok).To(BeTrue(), name)
			Expect(got).To(Equal(want))
		}
		for _, name := range []string{"pg-", "pg-01", "pg-a", "pg-x-1", "other-1", "pg--1", "pg-+1"} {
			_, ok := podOrdinal(c, name)
			Expect(ok).To(BeFalse(), name)
		}
		got, ok := pvcOrdinal(c, "data-pg-2")
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal(2))
		_, ok = pvcOrdinal(c, "data-pg-other-2")
		Expect(ok).To(BeFalse())
		got, ok = slotOrdinal("pgop_replica_4")
		Expect(ok).To(BeTrue())
		Expect(got).To(Equal(4))
		_, ok = slotOrdinal("user_slot")
		Expect(ok).To(BeFalse())
		Expect(podRole(0)).To(Equal(LabelRolePrimary))
		Expect(podRole(2)).To(Equal(LabelRoleReplica))
	})

	It("defaults max_slot_wal_keep_size to a quarter of the volume", func() {
		c := cluster(2, nil)
		Expect(defaultMaxSlotWALKeepSize(c)).To(Equal("256MB"))
		c.Spec.Storage.Size = "20Gi"
		Expect(defaultMaxSlotWALKeepSize(c)).To(Equal("5120MB"))
		c.Spec.Storage.Size = "100Mi"
		Expect(defaultMaxSlotWALKeepSize(c)).To(Equal("64MB"))
		c.Spec.Storage.Size = "bogus"
		Expect(defaultMaxSlotWALKeepSize(c)).To(Equal("64MB"))
	})

	It("builds primary_conninfo against the read-write Service", func() {
		Expect(primaryConnInfo(cluster(2, nil))).To(Equal(
			"host=pg.ns.svc.cluster.local port=5432 user=pgop_replicator passfile=/run/pgop/replication.pgpass " +
				"application_name=$(POD_NAME) sslmode=disable"))
		Expect(primaryConnInfo(cluster(2, &postgresv1alpha1.ClusterTLSSpec{}))).To(HaveSuffix(
			"sslmode=verify-full sslrootcert=/etc/pgop/tls/ca.crt"))
	})

	It("adds hba_file only when spec.tls.requireTLS does not already load it", func() {
		args := replicationServerArgs(cluster(2, nil))
		Expect(args).To(ContainElement("hba_file=/etc/pgop/hba/pg_hba.conf"))
		Expect(args).To(ContainElement("max_slot_wal_keep_size=256MB"))

		tlsArgs := replicationServerArgs(cluster(2, &postgresv1alpha1.ClusterTLSSpec{}))
		Expect(tlsArgs).NotTo(ContainElement(ContainSubstring("hba_file")))

		withParam := cluster(2, nil)
		withParam.Spec.Parameters = map[string]string{"Max_Slot_WAL_Keep_Size": "-1"}
		Expect(replicationServerArgs(withParam)).NotTo(ContainElement(ContainSubstring("max_slot_wal_keep_size")))
	})

	It("renders pg_hba with a replication-only replicator", func() {
		Expect(renderPgHBA(cluster(1, &postgresv1alpha1.ClusterTLSSpec{}), false)).To(Equal(managedPgHBA))

		plain := renderPgHBA(cluster(2, nil), true)
		Expect(plain).To(MatchRegexp(`(?m)^local\s+all\s+all\s+trust$`))
		Expect(plain).To(MatchRegexp(`(?m)^host\s+replication\s+pgop_replicator\s+0\.0\.0\.0/0\s+scram-sha-256$`))
		Expect(plain).To(MatchRegexp(`(?m)^host\s+all\s+pgop_replicator\s+all\s+reject$`))
		Expect(plain).To(MatchRegexp(`(?m)^host\s+all\s+all\s+::/0\s+scram-sha-256$`))
		Expect(plain).NotTo(ContainSubstring("hostssl"))
		// The replicator's reject comes before the catch-all rule.
		Expect(strings.Index(plain, "pgop_replicator  all")).To(BeNumerically("<", strings.Index(plain, "all         all             0.0.0.0/0")))

		tls := renderPgHBA(cluster(2, &postgresv1alpha1.ClusterTLSSpec{}), true)
		Expect(tls).To(MatchRegexp(`(?m)^hostssl\s+replication\s+pgop_replicator\s+::/0\s+scram-sha-256$`))
		Expect(tls).To(MatchRegexp(`(?m)^hostnossl\s+all\s+all\s+all\s+reject$`))
		Expect(tls).To(MatchRegexp(`(?m)^hostnossl\s+replication\s+all\s+all\s+reject$`))
		Expect(tls).NotTo(MatchRegexp(`(?m)^host\s+replication`))

		noRequire := renderPgHBA(cluster(2, &postgresv1alpha1.ClusterTLSSpec{RequireTLS: new(false)}), true)
		Expect(noRequire).To(MatchRegexp(`(?m)^host\s+replication\s+pgop_replicator`))
		Expect(noRequire).NotTo(ContainSubstring("hostnossl"))
	})

	It("guards the password-sync hook against recovery", func() {
		cmd := strings.Join(operatorPasswordSyncLifecycle().PostStart.Exec.Command, " ")
		Expect(cmd).To(ContainSubstring(`[ -e "$PGDATA/standby.signal" ]`))
		Expect(cmd).To(ContainSubstring(`[ -e "$PGDATA/recovery.signal" ]`))
		Expect(cmd).To(ContainSubstring("pg_is_in_recovery()"))
		Expect(cmd).To(ContainSubstring("pg_isready -q -U"))
		// The guard comes before ALTER ROLE.
		Expect(strings.Index(cmd, "pg_is_in_recovery()")).To(BeNumerically("<", strings.Index(cmd, "ALTER ROLE")))
	})

	It("pins the password-sync hook script (golden)", func() {
		// The hook is part of every pod template: any change to it restarts
		// every Cluster's pods on operator upgrade. Update the hash only on
		// purpose (and note the restart in docs/upgrading.md).
		cmd := operatorPasswordSyncLifecycle().PostStart.Exec.Command
		Expect(cmd).To(Equal([]string{"sh", "-c", passwordSyncScript}))
		sum := sha256.Sum256([]byte(passwordSyncScript))
		Expect(hex.EncodeToString(sum[:])).To(Equal("554f0ed411eb953b6639e8d32a8b7569e3223f7a3ba74a3fff1b2b7824799341"))
	})

	Describe("the password-sync hook script", func() {
		const password = "it's \"x\" $HOME `id` \\ ;--\n"
		// runHook runs the script with stub pg_isready and psql binaries:
		// psql -V reports version, the recovery query prints recovery (or
		// fails when it is empty), and any other psql call records its stdin.
		// Returns the recorded psql arguments and stdin ("" when no SQL was
		// sent).
		runHook := func(version, recovery string, signal bool, alterFails ...int) (argv, stdin string) {
			dir := GinkgoT().TempDir()
			bin := filepath.Join(dir, "bin")
			pgdata := filepath.Join(dir, "pgdata")
			Expect(os.MkdirAll(bin, 0o755)).To(Succeed())
			Expect(os.MkdirAll(pgdata, 0o755)).To(Succeed())
			if signal {
				Expect(os.WriteFile(filepath.Join(pgdata, "recovery.signal"), nil, 0o600)).To(Succeed())
			}
			Expect(os.WriteFile(filepath.Join(bin, "pg_isready"), []byte("#!/bin/sh\nexit 0\n"), 0o755)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755)).To(Succeed())
			fails := 0
			if len(alterFails) > 0 {
				fails = alterFails[0]
			}
			Expect(os.WriteFile(filepath.Join(bin, "psql"), []byte(`#!/bin/sh
for a in "$@"; do printf '%s\n' "$a" >> "$FAKE_DIR/argv"; done
case " $* " in
*" -V "*) echo "psql (PostgreSQL) $FAKE_VERSION (Debian $FAKE_VERSION-1)"; exit 0 ;;
*" -tAc "*) [ -n "$FAKE_RECOVERY" ] || exit 2; printf '%s\n' "$FAKE_RECOVERY"; exit 0 ;;
esac
cat > "$FAKE_DIR/stdin"
n=$(cat "$FAKE_DIR/alters" 2>/dev/null || echo 0); echo $((n + 1)) > "$FAKE_DIR/alters"
[ "$n" -ge "$FAKE_ALTER_FAILS" ]
`), 0o755)).To(Succeed())
			cmd := exec.Command("/bin/sh", "-c", passwordSyncScript)
			cmd.Env = []string{
				"PATH=" + bin + ":" + os.Getenv("PATH"),
				"PGDATA=" + pgdata,
				"POSTGRES_USER=pgop",
				"POSTGRES_PASSWORD=" + password,
				"FAKE_DIR=" + dir,
				"FAKE_VERSION=" + version,
				"FAKE_RECOVERY=" + recovery,
				fmt.Sprintf("FAKE_ALTER_FAILS=%d", fails),
			}
			out, err := cmd.CombinedOutput()
			if fails >= 30 {
				Expect(err).To(HaveOccurred(), "gives up after 30 failed attempts")
			} else {
				Expect(err).NotTo(HaveOccurred(), string(out))
			}
			a, _ := os.ReadFile(filepath.Join(dir, "argv"))
			in, _ := os.ReadFile(filepath.Join(dir, "stdin"))
			return string(a), string(in)
		}

		It("reads the password inside psql 15+, never from argv or SQL text", func() {
			for _, version := range []string{"15.8", "16.4", "17.2", "18.0"} {
				argv, stdin := runHook(version, "f", false)
				Expect(argv).NotTo(ContainSubstring("it's"), version)
				Expect(argv).To(ContainSubstring("-X\n"), version)
				Expect(stdin).To(Equal("SET log_statement = 'none';\n"+
					"SET log_min_duration_statement = -1;\n"+
					"SET log_min_error_statement = 'panic';\n"+
					"\\getenv pgop_password POSTGRES_PASSWORD\n"+
					"\\getenv pgop_user POSTGRES_USER\n"+
					"ALTER ROLE :\"pgop_user\" WITH PASSWORD :'pgop_password';\n"), version)
			}
		})

		It("quotes the password in the shell on psql 14 and older, through stdin only", func() {
			for _, version := range []string{"14.11", "13.16", "10.23", "9.6.24"} {
				argv, stdin := runHook(version, "f", false)
				Expect(argv).NotTo(ContainSubstring("it's"), version)
				Expect(stdin).To(Equal("SET log_statement = 'none';\n"+
					"SET log_min_duration_statement = -1;\n"+
					"SET log_min_error_statement = 'panic';\n"+
					"ALTER ROLE \"pgop\" WITH PASSWORD 'it''s \"x\" $HOME `id` \\ ;--\n';\n"), version)
			}
		})

		It("retries an ALTER ROLE that fails while a temporary server shuts down, and gives up after 30", func() {
			dirOf := func(argv string) int { return strings.Count(argv, "pg_is_in_recovery()") }
			argv, stdin := runHook("17.2", "f", false, 2)
			Expect(stdin).To(ContainSubstring("ALTER ROLE"))
			Expect(dirOf(argv)).To(Equal(3), "the recovery check runs again before each retry")
			argv, _ = runHook("17.2", "f", false, 30)
			Expect(dirOf(argv)).To(Equal(30))
		})

		It("changes nothing unless the server reports it is not in recovery", func() {
			for _, recovery := range []string{"t", "", "f\nf", "F"} {
				_, stdin := runHook("17.2", recovery, false)
				Expect(stdin).To(BeEmpty(), "recovery output %q", recovery)
			}
			argv, stdin := runHook("17.2", "f", true)
			Expect(argv).To(BeEmpty(), "with recovery.signal psql is not even started")
			Expect(stdin).To(BeEmpty())
		})
	})

	It("clones standbys through a staging directory and a slot", func() {
		Expect(bootstrapScript).To(ContainSubstring(`slot="pgop_replica_$ordinal"`))
		Expect(bootstrapScript).To(ContainSubstring(`pg_basebackup -D "$staging" -X stream -S "$slot"`))
		Expect(bootstrapScript).To(ContainSubstring(`touch "$staging/standby.signal"`))
		Expect(bootstrapScript).To(ContainSubstring("primary_slot_name"))
		Expect(bootstrapScript).To(ContainSubstring("refusing to initialize an empty primary"))
		Expect(bootstrapScript).NotTo(ContainSubstring(" -R"))
		rm := strings.Index(bootstrapScript, `rm -f "$staging/`+walDropMarkerFile+`"`)
		mv := strings.Index(bootstrapScript, `-exec mv {} "$PGDATA"/`)
		Expect(rm).To(BeNumerically(">", 0), "the primary's WAL-drop marker is not cloned")
		Expect(rm).To(BeNumerically("<", mv))
	})

	It("keeps a single instance until the primary runs the replication template", func() {
		c := cluster(3, nil)
		Expect(statefulSetReplicas(c, nil)).To(Equal(int32(3)))

		sts := &appsv1.StatefulSet{}
		sts.Generation = 2
		sts.Spec.Replicas = new(int32(1))
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(1)))

		sts.Spec.Template.Spec.InitContainers = []corev1.Container{{Name: bootstrapContainerName}}
		sts.Status = appsv1.StatefulSetStatus{ObservedGeneration: 2, CurrentRevision: "a", UpdateRevision: "b", ReadyReplicas: 1}
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(1)))

		sts.Status.UpdateRevision = "a"
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(3)))

		sts.Status.ObservedGeneration = 1
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(1)))

		// Already scaled: further changes apply directly.
		sts.Spec.Replicas = new(int32(2))
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(3)))
		Expect(statefulSetReplicas(cluster(1, nil), sts)).To(Equal(int32(1)))

		By("a StatefulSet scaled to 0 by hand is restored")
		sts.Spec.Replicas = new(int32(0))
		Expect(statefulSetReplicas(c, sts)).To(Equal(int32(1)))
	})

	Context("bootstrap script", func() {
		// run executes bootstrapScript for pod ordinal 0 in a temp dir.
		run := func(marker bool, pgVersion bool) (string, error) {
			dir := GinkgoT().TempDir()
			pgdata := filepath.Join(dir, "data")
			if pgVersion {
				Expect(os.MkdirAll(pgdata, 0o700)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(pgdata, "PG_VERSION"), []byte("18\n"), 0o600)).To(Succeed())
			}
			markerPath := filepath.Join(dir, "hba", initializedMarkerKey)
			if marker {
				Expect(os.MkdirAll(filepath.Dir(markerPath), 0o755)).To(Succeed())
				Expect(os.WriteFile(markerPath, []byte(initializedMarkerValue), 0o600)).To(Succeed())
			}
			cmd := exec.Command(shBin, "-c", bootstrapScript)
			cmd.Env = []string{
				"PATH=" + os.Getenv("PATH"),
				"POD_NAME=pg-0",
				"PGDATA=" + pgdata,
				"PGUSER=pgop_replicator",
				"PGPASSWORD=pa:ss\\word",
				"PGPORT=5432",
				"PGCONNECT_TIMEOUT=1",
				"PGOP_READ_ONLY_HOST=pgop-test.invalid",
				"PGOP_PASSFILE=" + filepath.Join(dir, "run", "replication.pgpass"),
				"PGOP_INITIALIZED_MARKER=" + markerPath,
			}
			out, err := cmd.CombinedOutput()
			if err == nil {
				pass, readErr := os.ReadFile(filepath.Join(dir, "run", "replication.pgpass"))
				Expect(readErr).NotTo(HaveOccurred())
				Expect(string(pass)).To(Equal("*:*:*:pgop_replicator:pa\\:ss\\\\word\n"), "':' and '\\' are escaped")
			}
			return string(out), err
		}

		It("refuses to initialize an empty primary once the Cluster held data", func() {
			out, err := run(true, false)
			Expect(err).To(HaveOccurred())
			Expect(out).To(ContainSubstring("refusing to initialize an empty primary data directory"))
			Expect(out).To(ContainSubstring("pgop.ruck.io/allow-primary-init"))
		})

		It("lets an empty primary initialize without the marker", func() {
			out, err := run(false, false)
			Expect(err).NotTo(HaveOccurred(), out)
		})

		It("starts an existing data directory even with the marker", func() {
			out, err := run(true, true)
			Expect(err).NotTo(HaveOccurred(), out)
			Expect(out).To(ContainSubstring("using the existing data directory"))
		})
	})

	It("adds -ro names to operator-requested certificates only with standbys", func() {
		Expect(serverDNSNames(cluster(1, nil))).NotTo(ContainElement(ContainSubstring("-ro")))
		Expect(serverDNSNames(cluster(2, nil))).To(ContainElements("pg-ro.ns.svc.cluster.local", "pg-ro"))
		Expect(serverDNSNames(cluster(2, nil))[0]).To(Equal("pg.ns.svc.cluster.local"))
	})
})

// ensureSTSPod creates (or updates) pod <sts>-<ordinal> owned by the
// StatefulSet, as the StatefulSet controller and kubelet would, ready or not.
func ensureSTSPod(sts *appsv1.StatefulSet, ordinal int, ready bool) *corev1.Pod {
	name := fmt.Sprintf("%s-%d", sts.Name, ordinal)
	pod := &corev1.Pod{}
	err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: sts.Namespace}, pod)
	if apierrors.IsNotFound(err) {
		pod = &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: sts.Namespace,
				Labels: map[string]string{
					LabelAppName:            AppNamePostgresql,
					LabelAppInstance:        sts.Name,
					LabelAppManagedBy:       LabelValuePgop,
					LabelStatefulSetPodName: name,
				},
				OwnerReferences: []metav1.OwnerReference{{
					APIVersion: "apps/v1", Kind: "StatefulSet", Name: sts.Name, UID: sts.UID,
					Controller: new(true),
				}},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: AppNamePostgresql, Image: DefaultPostgresImage}}},
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
	} else {
		Expect(err).NotTo(HaveOccurred())
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	pod.Status.PodIP = fmt.Sprintf("10.0.0.%d", ordinal+10)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: status}}
	Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	return pod
}

// fakeReplicationServer stands in for the primary in envtest.
type fakeReplicationServer struct {
	inRecovery  bool
	roleExists  bool
	createdRole []postgres.RoleOptions
	slots       []postgres.ReplicationSlot
	created     []string
	reserved    []bool
	dropped     []string
	standbys    []postgres.StandbyStatus
	err         error
}

func (f *fakeReplicationServer) InRecovery(context.Context) (bool, error) { return f.inRecovery, f.err }
func (f *fakeReplicationServer) RoleExists(context.Context, string) (bool, error) {
	return f.roleExists, f.err
}
func (f *fakeReplicationServer) CreateRole(_ context.Context, name string, opts postgres.RoleOptions) error {
	if name != ReplicationUsername {
		return fmt.Errorf("unexpected role %q", name)
	}
	f.createdRole = append(f.createdRole, opts)
	f.roleExists = true
	return nil
}
func (f *fakeReplicationServer) ReplicationSlots(context.Context) ([]postgres.ReplicationSlot, error) {
	return slices.Clone(f.slots), f.err
}
func (f *fakeReplicationServer) CreatePhysicalReplicationSlot(_ context.Context, name string, reserve bool) error {
	f.created = append(f.created, name)
	f.reserved = append(f.reserved, reserve)
	f.slots = append(f.slots, postgres.ReplicationSlot{Name: name, Physical: true})
	return nil
}
func (f *fakeReplicationServer) DropReplicationSlot(_ context.Context, name string) error {
	for _, s := range f.slots {
		if s.Name == name && s.Active {
			return errors.New("slot is active")
		}
	}
	f.dropped = append(f.dropped, name)
	f.slots = slices.DeleteFunc(f.slots, func(s postgres.ReplicationSlot) bool { return s.Name == name })
	return nil
}
func (f *fakeReplicationServer) ReplicationStatus(context.Context) ([]postgres.StandbyStatus, error) {
	return f.standbys, f.err
}
func (f *fakeReplicationServer) Close() error { return nil }

var _ = Describe("Cluster replication", func() {
	var (
		name string
		fake *fakeReplicationServer
	)

	BeforeEach(func() {
		name = fmt.Sprintf("repl-%d", time.Now().UnixNano())
		fake = &fakeReplicationServer{}
	})

	key := func(n string) types.NamespacedName {
		return types.NamespacedName{Name: n, Namespace: testReplicationNamespace}
	}
	newCluster := func(replicas int32) *postgresv1alpha1.Cluster {
		return &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testReplicationNamespace},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage, Replicas: replicas},
		}
	}
	create := func(c *postgresv1alpha1.Cluster) {
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() {
			got := &postgresv1alpha1.Cluster{}
			if k8sClient.Get(ctx, key(name), got) == nil {
				got.Finalizers = nil
				_ = k8sClient.Update(ctx, got)
				_ = k8sClient.Delete(ctx, got)
			}
		})
	}
	getCluster := func() *postgresv1alpha1.Cluster {
		c := &postgresv1alpha1.Cluster{}
		Expect(k8sClient.Get(ctx, key(name), c)).To(Succeed())
		return c
	}
	setReplicas := func(n int32) {
		c := getCluster()
		c.Spec.Replicas = n
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
	}
	getSTS := func() *appsv1.StatefulSet {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, key(name), sts)).To(Succeed())
		return sts
	}
	// markRolledOut fakes the StatefulSet controller: every pod runs the
	// current template and is ready.
	markRolledOut := func() {
		sts := getSTS()
		sts.Status.ObservedGeneration = sts.Generation
		sts.Status.Replicas = *sts.Spec.Replicas
		sts.Status.ReadyReplicas = *sts.Spec.Replicas
		sts.Status.CurrentRevision = fmt.Sprintf("rev-%d", sts.Generation)
		sts.Status.UpdateRevision = sts.Status.CurrentRevision
		Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
	}
	newReconciler := func() *ClusterReconciler {
		return &ClusterReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			ConnectReplicationServer: func(context.Context, postgres.ConnectionConfig) (ReplicationServer, error) {
				return fake, nil
			},
		}
	}
	reconcileOnce := func(r *ClusterReconciler) time.Duration {
		res, err := r.Reconcile(ctx, reconcileRequest(getCluster()))
		Expect(err).NotTo(HaveOccurred())
		return res.RequeueAfter
	}
	getService := func(n string) (*corev1.Service, error) {
		svc := &corev1.Service{}
		return svc, k8sClient.Get(ctx, key(n), svc)
	}
	// createPod creates pod <name>-<ordinal> owned by the StatefulSet, as the
	// StatefulSet controller would.
	createPod := func(ordinal int, ready bool) *corev1.Pod {
		pod := ensureSTSPod(getSTS(), ordinal, ready)
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
		return pod
	}
	createPVC := func(ordinal int) *corev1.PersistentVolumeClaim {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("data-%s-%d", name, ordinal),
				Namespace: testReplicationNamespace,
				Labels:    map[string]string{LabelAppName: AppNamePostgresql, LabelAppInstance: name},
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
				},
			},
		}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		DeferCleanup(func() {
			// envtest runs no PVC protection controller; drop its finalizer.
			got := &corev1.PersistentVolumeClaim{}
			if k8sClient.Get(ctx, key(pvc.Name), got) == nil {
				got.Finalizers = nil
				_ = k8sClient.Update(ctx, got)
				_ = k8sClient.Delete(ctx, got)
			}
		})
		return pvc
	}
	pvcGone := func(n string) bool {
		got := &corev1.PersistentVolumeClaim{}
		err := k8sClient.Get(ctx, key(n), got)
		return apierrors.IsNotFound(err) || (err == nil && got.DeletionTimestamp != nil)
	}
	condition := func() *metav1.Condition {
		return meta.FindStatusCondition(getCluster().Status.Conditions, ConditionTypeReplicationHealthy)
	}

	Context("validation", func() {
		It("accepts up to 10 instances and rejects more", func() {
			c := newCluster(10)
			Expect(k8sClient.Create(ctx, c)).To(Succeed())
			Expect(k8sClient.Delete(ctx, c)).To(Succeed())
			err := k8sClient.Create(ctx, newCluster(11))
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "got %v", err)
		})
	})

	It("leaves the pod template of a single-instance Cluster unchanged", func() {
		create(newCluster(1))
		r := newReconciler()
		reconcileOnce(r)

		sts := getSTS()
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(BeEmpty())
		Expect(withoutWritable(sts.Spec.Template.Spec.Volumes)).To(BeEmpty())
		c := sts.Spec.Template.Spec.Containers[0]
		Expect(c.Args).To(BeNil())
		Expect(c.Lifecycle).To(Equal(operatorPasswordSyncLifecycle()))
		Expect(c.Env).NotTo(ContainElement(HaveField("Name", envPodName)))
		Expect(sts.Spec.PersistentVolumeClaimRetentionPolicy.WhenScaled).
			To(Equal(appsv1.RetainPersistentVolumeClaimRetentionPolicyType))

		svc, err := getService(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(svc.Spec.Selector).To(Equal(map[string]string{
			LabelAppName: AppNamePostgresql, LabelAppInstance: name, LabelStatefulSetPodName: name + "-0",
		}))
		_, err = getService(name + "-ro")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, key(name+"-hba"), &corev1.ConfigMap{})).NotTo(Succeed())

		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key(name+"-credentials"), secret)).To(Succeed())
		Expect(secret.Data[SecretKeyReplicationPassword]).To(HaveLen(32))

		got := getCluster()
		Expect(got.Status.CurrentPrimary).To(Equal(name + "-0"))
		Expect(got.Status.ReadOnlyEndpoint).To(BeEmpty())
		Expect(meta.FindStatusCondition(got.Status.Conditions, ConditionTypeReplicationHealthy)).To(BeNil())

		By("a second reconcile does not touch the StatefulSet")
		rv := sts.ResourceVersion
		reconcileOnce(r)
		Expect(getSTS().ResourceVersion).To(Equal(rv))
	})

	It("creates a replication-enabled StatefulSet and both Services for several instances", func() {
		create(newCluster(3))
		r := newReconciler()
		reconcileOnce(r)

		sts := getSTS()
		Expect(*sts.Spec.Replicas).To(Equal(int32(3)))
		Expect(withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)).To(HaveLen(1))
		init := withoutLayoutCheck(sts.Spec.Template.Spec.InitContainers)[0]
		Expect(init.Name).To(Equal(bootstrapContainerName))
		Expect(init.Image).To(Equal(DefaultPostgresImage))
		Expect(init.Command).To(Equal([]string{shBin, "-c", bootstrapScript}))
		Expect(init.Env).To(ContainElement(HaveField("Name", "PGPASSWORD")))
		Expect(init.Env).To(ContainElement(corev1.EnvVar{Name: envPGHost, Value: name + ".default.svc.cluster.local"}))
		Expect(init.Env).To(ContainElement(corev1.EnvVar{Name: "PGOP_READ_ONLY_HOST", Value: name + "-ro.default.svc.cluster.local"}))
		Expect(init.VolumeMounts).To(ContainElement(HaveField("Name", dataVolumeName)))

		c := sts.Spec.Template.Spec.Containers[0]
		Expect(c.Args[0]).To(Equal(postgresBinary))
		Expect(c.Args).To(ContainElement("hba_file=/etc/pgop/hba/pg_hba.conf"))
		Expect(c.Args).To(ContainElement(HavePrefix("primary_conninfo=host=" + name + ".default.svc.cluster.local ")))
		Expect(c.Env).To(ContainElement(HaveField("Name", envPodName)))
		Expect(c.Lifecycle).To(Equal(operatorPasswordSyncLifecycle()))
		Expect(c.VolumeMounts).To(ContainElements(HaveField("Name", hbaVolumeName), HaveField("Name", runVolumeName)))
		Expect(sts.Spec.Template.Spec.Volumes).To(ContainElements(HaveField("Name", hbaVolumeName), HaveField("Name", runVolumeName)))

		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key(name+"-hba"), cm)).To(Succeed())
		Expect(cm.Data[hbaFileName]).To(ContainSubstring("pgop_replicator"))

		ro, err := getService(name + "-ro")
		Expect(err).NotTo(HaveOccurred())
		Expect(ro.Spec.Selector).To(HaveKeyWithValue(LabelRole, LabelRoleReplica))
		Expect(ro.Spec.Ports[0].Port).To(Equal(int32(5432)))
		Expect(metav1.IsControlledBy(ro, getCluster())).To(BeTrue())
		rw, err := getService(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(rw.Spec.Selector).To(HaveKeyWithValue(LabelStatefulSetPodName, name+"-0"))
		Expect(rw.Spec.Selector).NotTo(HaveKey(LabelRole))

		Expect(getCluster().Status.ReadOnlyEndpoint).To(Equal(name + "-ro.default.svc.cluster.local:5432"))

		By("a second reconcile does not touch the StatefulSet (no diff against server defaults)")
		rv := getSTS().ResourceVersion
		reconcileOnce(r)
		Expect(getSTS().ResourceVersion).To(Equal(rv))
	})

	It("passes TLS settings to replication and does not load pg_hba twice", func() {
		c := newCluster(2)
		c.Spec.TLS = &postgresv1alpha1.ClusterTLSSpec{SecretName: name + "-tls"}
		create(c)
		// The TLS Secret is missing: the StatefulSet is not created. Build the
		// pod template directly instead.
		layout, err := resolvePostgresLayout(c)
		Expect(err).NotTo(HaveOccurred())
		main := buildPostgresContainer(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials"}},
			DefaultPostgresImage, 5432, corev1.ResourceRequirements{}, layout)
		volumes, mounts := postgresTLSVolumes(c)
		main.VolumeMounts = append(main.VolumeMounts, mounts...)
		main.Args = postgresServerArgs(c)
		inits, volumes := applyReplicationTemplate(c, name+"-credentials", layout, &main, volumes)

		hbaArgs := 0
		for _, a := range main.Args {
			if strings.HasPrefix(a, "hba_file=") {
				hbaArgs++
			}
		}
		Expect(hbaArgs).To(Equal(1))
		hbaVolumes := 0
		for _, v := range volumes {
			if v.Name == hbaVolumeName {
				hbaVolumes++
			}
		}
		Expect(hbaVolumes).To(Equal(1))
		Expect(main.Args).To(ContainElement(ContainSubstring("sslmode=verify-full sslrootcert=/etc/pgop/tls/ca.crt")))
		Expect(inits[0].Env).To(ContainElements(
			corev1.EnvVar{Name: "PGSSLMODE", Value: postgres.SSLModeVerifyFull},
			corev1.EnvVar{Name: "PGSSLROOTCERT", Value: "/etc/pgop/tls/ca.crt"}))
		Expect(inits[0].VolumeMounts).To(ContainElement(HaveField("Name", tlsVolumeName)))
		Expect(renderPgHBA(c, true)).To(ContainSubstring("hostssl   replication"))
	})

	It("narrows the selector of a pre-upgrade Service in place", func() {
		create(newCluster(1))
		old := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testReplicationNamespace},
			Spec: corev1.ServiceSpec{
				Selector: map[string]string{LabelAppName: AppNamePostgresql, LabelAppInstance: name},
				Ports:    servicePorts(getCluster()),
			},
		}
		Expect(k8sClient.Create(ctx, old)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, old) })

		reconcileOnce(newReconciler())
		svc, err := getService(name)
		Expect(err).NotTo(HaveOccurred())
		Expect(svc.UID).To(Equal(old.UID))
		Expect(svc.Spec.Selector).To(HaveKeyWithValue(LabelStatefulSetPodName, name+"-0"))
	})

	It("scales up from one instance only after the primary runs the replication template", func() {
		create(newCluster(1))
		r := newReconciler()
		reconcileOnce(r)
		markRolledOut()

		setReplicas(2)
		reconcileOnce(r)
		sts := getSTS()
		Expect(hasReplicationTemplate(sts)).To(BeTrue())
		Expect(*sts.Spec.Replicas).To(Equal(int32(1)), "the primary must restart onto the template first")

		By("the primary rolled out with the replication template")
		markRolledOut()
		reconcileOnce(r)
		Expect(*getSTS().Spec.Replicas).To(Equal(int32(2)))

		By("scaling back to one instance keeps the template (no second restart)")
		setReplicas(1)
		reconcileOnce(r)
		sts = getSTS()
		Expect(*sts.Spec.Replicas).To(Equal(int32(1)))
		Expect(hasReplicationTemplate(sts)).To(BeTrue())
		_, err := getService(name + "-ro")
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		Expect(k8sClient.Get(ctx, key(name+"-hba"), &corev1.ConfigMap{})).To(Succeed())
		Expect(condition()).To(BeNil())
	})

	It("labels pods primary and replica", func() {
		create(newCluster(3))
		r := newReconciler()
		reconcileOnce(r)
		p0 := createPod(0, false)
		p1 := createPod(1, false)
		reconcileOnce(r)

		got := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, key(p0.Name), got)).To(Succeed())
		Expect(got.Labels).To(HaveKeyWithValue(LabelRole, LabelRolePrimary))
		Expect(k8sClient.Get(ctx, key(p1.Name), got)).To(Succeed())
		Expect(got.Labels).To(HaveKeyWithValue(LabelRole, LabelRoleReplica))
		Expect(condition().Reason).To(Equal(ReasonWaitingForPrimary))
	})

	It("manages the replication role, slots and health on the primary", func() {
		create(newCluster(3))
		r := newReconciler()
		reconcileOnce(r)
		markRolledOut()
		createPod(0, true)
		createPod(1, true)
		createPod(2, true)
		fake.slots = []postgres.ReplicationSlot{{Name: "user_slot", Physical: false}}

		reconcileOnce(r)
		Expect(fake.createdRole).To(HaveLen(1))
		opts := fake.createdRole[0]
		Expect(opts.Login).To(BeTrue())
		Expect(opts.Replication).To(BeTrue())
		Expect(opts.ConnectionLimit).To(Equal(int32(-1)))
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key(name+"-credentials"), secret)).To(Succeed())
		Expect(opts.Password).To(Equal(string(secret.Data[SecretKeyReplicationPassword])))
		Expect(secret.Annotations).To(HaveKey(AnnotationReplicationPasswordFingerprint))
		Expect(fake.created).To(ConsistOf("pgop_replica_1", "pgop_replica_2"))
		Expect(fake.dropped).To(BeEmpty())
		cond := condition()
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(ReasonStandbyNotStreaming))
		Expect(cond.Message).To(ContainSubstring(name + "-1"))

		By("every standby streams")
		fake.standbys = []postgres.StandbyStatus{
			{ApplicationName: name + "-1", State: walSenderStreaming},
			{ApplicationName: name + "-2", State: walSenderStreaming},
			{ApplicationName: "pgop-bootstrap", State: "backup"},
		}
		requeue := reconcileOnce(r)
		Expect(condition().Status).To(Equal(metav1.ConditionTrue))
		Expect(condition().Reason).To(Equal(ReasonStreaming))
		Expect(requeue).To(BeNumerically(">", 0))
		Expect(fake.createdRole).To(HaveLen(1), "the password is not re-sent while the fingerprint matches")
		Expect(fake.created).To(HaveLen(2))
		got := getCluster()
		Expect(got.Status.ReadyInstances).To(Equal(int32(3)))
		Expect(got.Status.Ready).To(BeTrue())

		By("an edited replication password is re-sent")
		Expect(k8sClient.Get(ctx, key(name+"-credentials"), secret)).To(Succeed())
		secret.Data[SecretKeyReplicationPassword] = []byte("changed-password")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		reconcileOnce(r)
		Expect(fake.createdRole).To(HaveLen(2))
		Expect(fake.createdRole[1].Password).To(Equal("changed-password"))
	})

	It("reports an error instead of managing slots on an instance in recovery", func() {
		create(newCluster(2))
		r := newReconciler()
		reconcileOnce(r)
		createPod(0, true)
		fake.inRecovery = true
		reconcileOnce(r)
		Expect(condition().Reason).To(Equal(ReasonReplicationError))
		Expect(condition().Message).To(ContainSubstring("in recovery"))
		Expect(fake.created).To(BeEmpty())
		Expect(fake.createdRole).To(BeEmpty())
	})

	It("removes the volume and slot of a scaled-away standby, never the primary's", func() {
		create(newCluster(3))
		r := newReconciler()
		reconcileOnce(r)
		markRolledOut()
		createPod(0, true)
		createPod(1, true)
		p2 := createPod(2, true)
		pvc0, pvc1, pvc2 := createPVC(0), createPVC(1), createPVC(2)
		reconcileOnce(r)
		Expect(fake.created).To(ConsistOf("pgop_replica_1", "pgop_replica_2"))

		By("scaling to 2 while pod 2 is still running keeps its volume and slot")
		setReplicas(2)
		fake.slots[1].Active = true // pgop_replica_2 still streaming
		reconcileOnce(r)
		Expect(*getSTS().Spec.Replicas).To(Equal(int32(2)))
		Expect(pvcGone(pvc2.Name)).To(BeFalse())
		Expect(fake.dropped).To(BeEmpty())

		By("once pod 2 is gone its volume and then its slot are removed")
		Expect(k8sClient.Delete(ctx, p2, client.GracePeriodSeconds(0))).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, key(p2.Name), &corev1.Pod{}))
		}).Should(BeTrue())
		fake.slots[1].Active = false
		reconcileOnce(r)
		Expect(pvcGone(pvc2.Name)).To(BeTrue())
		Expect(pvcGone(pvc1.Name)).To(BeFalse())
		Expect(pvcGone(pvc0.Name)).To(BeFalse())
		Expect(fake.dropped).To(ConsistOf("pgop_replica_2"))

		By("scaling to a single instance never touches the primary's volume")
		setReplicas(1)
		reconcileOnce(r)
		Expect(pvcGone(pvc0.Name)).To(BeFalse())
		Expect(pvcGone(pvc1.Name)).To(BeFalse(), "pod 1 is still running")
		Expect(fake.created).To(HaveLen(2))
	})

	Context("standbys and reloads", func() {
		var pods []corev1.Pod
		BeforeEach(func() {
			create(newCluster(4))
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-credentials", Namespace: testReplicationNamespace},
				Data: map[string][]byte{
					SecretKeyUsername: []byte(DefaultOperatorUsername), SecretKeyPassword: []byte("pw"),
				},
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })
			pod := func(ordinal int, ready bool) corev1.Pod {
				p := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, ordinal)}}
				p.Status.PodIP = fmt.Sprintf("10.0.0.%d", 10+ordinal)
				if ready {
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				}
				return p
			}
			pods = []corev1.Pod{pod(0, true), pod(1, true), pod(2, true), pod(3, false)}
		})

		It("lists only ready standbys by pod address", func() {
			Expect(readyStandbyAddresses(getCluster(), pods)).To(Equal(map[string]string{
				name + "-1": testStandby1Addr,
				name + "-2": testStandby2Addr,
			}))
		})

		It("reloads standbys that present an outdated certificate", func() {
			host := name + ".default.svc.cluster.local"
			ca := newTestCA()
			current, old := ca.issueFor(host), ca.issueFor(host)
			material, err := parseTLSMaterial(current, host, time.Now())
			Expect(err).NotTo(HaveOccurred())
			presented := map[string][]byte{
				testStandby1Addr: leafDER(current),
				testStandby2Addr: leafDER(old),
			}
			probe := func(_ context.Context, addr, serverName string) ([]byte, error) {
				Expect(serverName).To(Equal(host))
				return presented[addr], nil
			}
			var reloads []postgres.ConnectionConfig
			r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
				ReloadServerConfig: func(_ context.Context, cfg postgres.ConnectionConfig) error {
					reloads = append(reloads, cfg)
					return nil
				}}

			pending, msg := r.reconcileStandbyCertificates(ctx, getCluster(), material, pods, probe)
			Expect(pending).To(BeTrue())
			Expect(msg).To(ContainSubstring(name + "-2"))
			Expect(msg).NotTo(ContainSubstring(name + "-1 "))
			Expect(reloads).To(HaveLen(1))
			Expect(reloads[0].DialAddress).To(Equal(testStandby2Addr))
			Expect(reloads[0].Host).To(Equal(host))
			Expect(reloads[0].SSLMode).To(Equal(postgres.SSLModeVerifyFull))

			By("all standbys present the current certificate")
			presented[testStandby2Addr] = leafDER(current)
			pending, _ = r.reconcileStandbyCertificates(ctx, getCluster(), material, pods, probe)
			Expect(pending).To(BeFalse())

			By("a certificate from another CA is not reloaded over an unverified connection")
			presented[testStandby2Addr] = leafDER(newTestCA().issueFor(host))
			pending, msg = r.reconcileStandbyCertificates(ctx, getCluster(), material, pods, probe)
			Expect(pending).To(BeTrue())
			Expect(msg).To(ContainSubstring("does not verify"))
			Expect(reloads).To(HaveLen(1))
		})

		It("reloads spec.parameters on the primary and every ready standby", func() {
			var dialed []string
			r := &ClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
				ConnectParameterServer: func(_ context.Context, cfg postgres.ConnectionConfig) (ParameterServer, error) {
					dialed = append(dialed, cfg.DialAddress)
					return &fakeParameterServer{}, nil
				}}
			Expect(r.reloadForParameters(ctx, getCluster(), pods)).To(Succeed())
			Expect(dialed).To(Equal([]string{"", testStandby1Addr, testStandby2Addr}))
		})
	})

	Context("review fixes", func() {
		It("keeps the Cluster ready and TLS verify-full while a standby is down or not serving TLS", func() {
			host := name + ".default.svc.cluster.local"
			data := newTestCA().issueFor(host)
			tlsSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: name + "-tls", Namespace: testReplicationNamespace},
				Type:       corev1.SecretTypeTLS,
				Data:       data,
			}
			Expect(k8sClient.Create(ctx, tlsSecret)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, tlsSecret) })
			c := newCluster(2)
			c.Spec.TLS = &postgresv1alpha1.ClusterTLSSpec{SecretName: name + "-tls"}
			create(c)

			r := newReconciler()
			standbyProbeErr := errors.New("connection refused")
			r.ProbeServerCertificate = func(_ context.Context, addr, _ string) ([]byte, error) {
				if strings.HasPrefix(addr, "10.0.0.11:") {
					return nil, standbyProbeErr
				}
				return leafDER(data), nil
			}
			r.ReloadServerConfig = func(context.Context, postgres.ConnectionConfig) error { return nil }
			reconcileOnce(r)
			markRolledOut()
			sts := getSTS()
			sts.Status.ReadyReplicas = 1 // only the primary
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
			ensureSTSPod(sts, 0, true)
			standby := createPod(1, false)

			check := func() {
				reconcileOnce(r)
				got := getCluster()
				Expect(got.Status.Ready).To(BeTrue())
				Expect(got.Status.ReadyInstances).To(Equal(int32(1)))
				Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionTypeAvailable)).To(BeTrue())
				Expect(meta.IsStatusConditionTrue(got.Status.Conditions, ConditionTypeTLSReady)).To(BeTrue())
				secret := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, key(name+"-credentials"), secret)).To(Succeed())
				Expect(string(secret.Data[SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
			}
			By("the standby is not ready (cloning, down)")
			check()
			By("the standby is ready but not serving TLS")
			ensureSTSPod(sts, 1, true)
			check()
			By("the primary goes down")
			ensureSTSPod(sts, 0, false)
			reconcileOnce(r)
			Expect(getCluster().Status.Ready).To(BeFalse())
			_ = standby
		})

		It("creates a standby's slot only once its pod exists and re-creates invalidated slots", func() {
			create(newCluster(3))
			r := newReconciler()
			reconcileOnce(r)
			createPod(0, true)
			createPod(1, false)
			reconcileOnce(r)
			Expect(fake.created).To(ConsistOf("pgop_replica_1"))

			By("an invalidated slot that is not in use is dropped and re-created")
			fake.slots[0].WALStatus = postgres.WALStatusLost
			recorder := events.NewFakeRecorder(10)
			r.Recorder = recorder
			reconcileOnce(r)
			Expect(fake.dropped).To(ConsistOf("pgop_replica_1"))
			Expect(fake.created).To(Equal([]string{"pgop_replica_1", "pgop_replica_1"}))
			Expect(fake.reserved).To(Equal([]bool{true, false}), "the replacement does not reserve WAL")
			Expect(condition().Message).To(ContainSubstring("re-clone"))
			Expect(recorder.Events).To(Receive(ContainSubstring("ReplicationSlotInvalidated")))

			By("an invalidated slot still in use is left alone")
			fake.slots[0].WALStatus = postgres.WALStatusLost
			fake.slots[0].Active = true
			reconcileOnce(r)
			Expect(fake.dropped).To(HaveLen(1))
		})

		It("skips slot drops when the PVC listing is incomplete", func() {
			f := &fakeReplicationServer{slots: []postgres.ReplicationSlot{{Name: "pgop_replica_3", Physical: true}}}
			r := newReconciler()
			_, err := r.reconcileReplicationSlots(ctx, newCluster(2), f, 2, map[int]bool{}, map[int]bool{}, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(f.dropped).To(BeEmpty())
			_, err = r.reconcileReplicationSlots(ctx, newCluster(2), f, 2, map[int]bool{}, map[int]bool{}, true)
			Expect(err).NotTo(HaveOccurred())
			Expect(f.dropped).To(ConsistOf("pgop_replica_3"))
		})

		It("keeps only streaming standbys in the read-only Service", func() {
			create(newCluster(3))
			r := newReconciler()
			reconcileOnce(r)
			createPod(0, true)
			createPod(1, true)
			createPod(2, true)
			fake.standbys = []postgres.StandbyStatus{{ApplicationName: name + "-1", State: walSenderStreaming},
				{ApplicationName: name + "-2", State: "catchup"}}
			reconcileOnce(r)

			ro, err := getService(name + "-ro")
			Expect(err).NotTo(HaveOccurred())
			Expect(ro.Spec.Selector).To(HaveKeyWithValue(LabelStreaming, "true"))
			label := func(pod string) string {
				p := &corev1.Pod{}
				Expect(k8sClient.Get(ctx, key(pod), p)).To(Succeed())
				return p.Labels[LabelStreaming]
			}
			Expect(label(name + "-1")).To(Equal("true"))
			Expect(label(name + "-2")).To(Equal("false"))
			Expect(label(name + "-0")).To(BeEmpty())

			fake.standbys = nil
			reconcileOnce(r)
			Expect(label(name + "-1")).To(Equal("false"))
		})

		It("refuses an empty primary once the Cluster held data", func() {
			create(newCluster(2))
			r := newReconciler()
			reconcileOnce(r)
			cm := func() *corev1.ConfigMap {
				got := &corev1.ConfigMap{}
				Expect(k8sClient.Get(ctx, key(name+"-hba"), got)).To(Succeed())
				return got
			}
			Expect(cm().Data).NotTo(HaveKey(initializedMarkerKey))
			init := withoutLayoutCheck(getSTS().Spec.Template.Spec.InitContainers)[0]
			Expect(init.VolumeMounts).To(ContainElement(HaveField("Name", hbaVolumeName)))
			Expect(bootstrapScript).To(ContainSubstring(`[ -e "$PGOP_INITIALIZED_MARKER" ]`))

			createPod(0, true)
			reconcileOnce(r)
			Expect(cm().Data).To(HaveKey(initializedMarkerKey))
			Expect(cm().Data).To(HaveKey(hbaFileName))
			reconcileOnce(r)
			Expect(cm().Data).To(HaveKey(initializedMarkerKey), "the marker is kept")

			By("the annotation allows starting over")
			c := getCluster()
			c.Annotations = map[string]string{AnnotationAllowPrimaryInit: labelValueTrue}
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			reconcileOnce(r)
			Expect(cm().Data).NotTo(HaveKey(initializedMarkerKey))
		})

		It("marks the Cluster initialized when standby volumes exist without the primary's", func() {
			createPVC(1)
			create(newCluster(2))
			reconcileOnce(newReconciler())
			got := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, key(name+"-hba"), got)).To(Succeed())
			Expect(got.Data).To(HaveKey(initializedMarkerKey))
		})

		It("restarts the standbys one at a time when the replication password changes", func() {
			create(newCluster(3))
			r := newReconciler()
			reconcileOnce(r)
			p0, p1, p2 := createPod(0, true), createPod(1, true), createPod(2, true)
			fake.standbys = []postgres.StandbyStatus{
				{ApplicationName: name + "-1", State: walSenderStreaming},
				{ApplicationName: name + "-2", State: walSenderStreaming},
			}
			reconcileOnce(r)
			Expect(fake.createdRole).To(HaveLen(1))
			gone := func(p *corev1.Pod) bool {
				got := &corev1.Pod{}
				err := k8sClient.Get(ctx, key(p.Name), got)
				return apierrors.IsNotFound(err) || (err == nil && got.UID != p.UID)
			}
			Expect(gone(p1)).To(BeFalse(), "creating the role does not restart standbys")
			secret := func() *corev1.Secret {
				s := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, key(name+"-credentials"), s)).To(Succeed())
				return s
			}
			// Pod creation times have a resolution of one second.
			time.Sleep(1100 * time.Millisecond)

			s := secret()
			s.Data[SecretKeyReplicationPassword] = []byte("rotated")
			Expect(k8sClient.Update(ctx, s)).To(Succeed())
			reconcileOnce(r)
			Expect(fake.createdRole).To(HaveLen(2))
			Expect(secret().Annotations).To(HaveKey(AnnotationReplicationPasswordRollout))
			Expect(gone(p0)).To(BeFalse())
			Expect(gone(p2)).To(BeTrue(), "the highest standby restarts first")
			Expect(gone(p1)).To(BeFalse(), "one standby at a time")

			By("the next standby waits until the restarted one streams again")
			time.Sleep(1100 * time.Millisecond)
			fake.standbys = fake.standbys[:1]
			newP2 := createPod(2, false)
			reconcileOnce(r)
			Expect(gone(p1)).To(BeFalse())
			Expect(fake.createdRole).To(HaveLen(2), "the password is not re-sent")

			ensureSTSPod(getSTS(), 2, true)
			fake.standbys = append(fake.standbys, postgres.StandbyStatus{ApplicationName: name + "-2", State: walSenderStreaming})
			reconcileOnce(r)
			Expect(gone(p1)).To(BeTrue())
			Expect(gone(newP2)).To(BeFalse())

			By("the rollout ends once every standby was restarted")
			createPod(1, true)
			reconcileOnce(r)
			Expect(secret().Annotations).NotTo(HaveKey(AnnotationReplicationPasswordRollout))
			Expect(gone(p0)).To(BeFalse())
		})

		It("retries restarting a primary that rejects the operator password, with a growing delay", func() {
			create(newCluster(2))
			r := newReconciler()
			now := time.Now()
			r.Now = func() time.Time { return now }
			loginFails := true
			connectErr := &pq.Error{Code: pqCodeInvalidPassword, Message: "password authentication failed"}
			r.ConnectReplicationServer = func(context.Context, postgres.ConnectionConfig) (ReplicationServer, error) {
				if loginFails {
					return nil, fmt.Errorf("failed to ping database: %w", connectErr)
				}
				return fake, nil
			}
			reconcileOnce(r)
			restarted := func(p *corev1.Pod) bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key(p.Name), &corev1.Pod{}))
			}
			record := func() string {
				s := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, key(name+"-credentials"), s)).To(Succeed())
				return s.Annotations[AnnotationPasswordSyncRestart]
			}

			By("28P01 while the restored primary is still paused in recovery: restart, still rejected")
			p0 := createPod(0, true)
			reconcileOnce(r)
			Eventually(func() bool { return restarted(p0) }).Should(BeTrue())
			Expect(condition().Reason).To(Equal(ReasonReplicationError))
			Expect(record()).To(HaveSuffix(fmt.Sprintf("/1/%d", now.Unix())), "an attempt, not 'done'")

			By("no immediate second restart")
			p0 = createPod(0, true)
			reconcileOnce(r)
			Consistently(func() bool { return restarted(p0) }, time.Second, 200*time.Millisecond).Should(BeFalse())

			By("after the delay (recovery resumed meanwhile) the primary is restarted again")
			now = now.Add(passwordSyncFirstBackoff + time.Second)
			reconcileOnce(r)
			Eventually(func() bool { return restarted(p0) }).Should(BeTrue())
			Expect(record()).To(ContainSubstring("/2/"))

			By("once the login works the record is cleared")
			loginFails = false
			createPod(0, true)
			reconcileOnce(r)
			Expect(record()).To(BeEmpty())
		})

		Context("single-instance operator password check", func() {
			var (
				r          *ClusterReconciler
				now        time.Time
				connects   int
				connectErr error
				lastCfg    postgres.ConnectionConfig
			)
			rejected := fmt.Errorf("failed to ping database: %w",
				&pq.Error{Code: pqCodeInvalidPassword, Message: "password authentication failed"})
			secret := func() *corev1.Secret {
				s := &corev1.Secret{}
				Expect(k8sClient.Get(ctx, key(name+"-credentials"), s)).To(Succeed())
				return s
			}
			record := func() passwordSyncRestart {
				return parsePasswordSyncRestart(secret().Annotations[AnnotationPasswordSyncRestart])
			}
			gone := func(p *corev1.Pod) bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key(p.Name), &corev1.Pod{}))
			}
			// check runs the password check alone (Reconcile also requeues
			// for the StatefulSet that never becomes ready in envtest).
			check := func() time.Duration {
				pods, err := r.listClusterPods(ctx, getCluster())
				Expect(err).NotTo(HaveOccurred())
				return r.checkOperatorLogin(ctx, getCluster(), secret(), pods)
			}
			// restartedNow creates a ready primary, runs the check and reports
			// whether the primary was restarted, with the returned recheck.
			restartedNow := func() (bool, time.Duration) {
				p0 := createPod(0, true)
				d := check()
				if gone(p0) {
					return true, d
				}
				Consistently(func() bool { return gone(p0) }, 300*time.Millisecond, 100*time.Millisecond).Should(BeFalse())
				return false, d
			}
			BeforeEach(func() {
				create(newCluster(1))
				r = newReconciler()
				// Whole seconds, as stored in the restart record and pod
				// conditions.
				now = time.Now().Truncate(time.Second)
				r.Now = func() time.Time { return now }
				connects = 0
				connectErr = rejected
				r.ConnectReplicationServer = func(_ context.Context, cfg postgres.ConnectionConfig) (ReplicationServer, error) {
					connects++
					lastCfg = cfg
					if connectErr != nil {
						return nil, connectErr
					}
					return fake, nil
				}
				reconcileOnce(r)
			})

			It("restarts the primary with a growing delay and a bounded number of attempts", func() {
				Expect(connects).To(BeZero(), "no login attempt before the primary is ready")

				By("28P01 after recovery ended: restart, recheck when the next attempt is allowed")
				p0 := createPod(0, true)
				reconcileOnce(r)
				Expect(connects).To(Equal(1))
				Expect(lastCfg.ConnectTimeout).To(Equal(operatorConnectTimeout), "a stalled connect must not block the controller")
				Eventually(func() bool { return gone(p0) }).Should(BeTrue())
				Expect(record().Attempts).To(Equal(1))
				Expect(record().Last.Unix()).To(Equal(now.Unix()))
				Expect(meta.FindStatusCondition(getCluster().Status.Conditions, ConditionTypeReplicationHealthy)).To(BeNil())

				By("within the delay: no restart, recheck at the end of the delay")
				now = now.Add(time.Minute)
				restarted, d := restartedNow()
				Expect(restarted).To(BeFalse())
				Expect(d).To(Equal(passwordSyncBackoff(1) - time.Minute))

				By("after the delay: restarted again")
				for attempt := 2; attempt <= passwordSyncMaxAttempts; attempt++ {
					now = now.Add(passwordSyncBackoff(attempt-1) + time.Second)
					restarted, d = restartedNow()
					Expect(restarted).To(BeTrue(), "attempt %d", attempt)
					Expect(record().Attempts).To(Equal(attempt))
					if attempt < passwordSyncMaxAttempts {
						Expect(d).To(Equal(passwordSyncBackoff(attempt)))
					} else {
						Expect(d).To(BeZero(), "no recheck after the last attempt")
					}
				}

				By("after the last attempt: no more restarts and no recheck")
				now = now.Add(24 * time.Hour)
				restarted, d = restartedNow()
				Expect(restarted).To(BeFalse())
				Expect(d).To(BeZero())
				Expect(record().Attempts).To(Equal(passwordSyncMaxAttempts))

				By("a changed password starts over")
				s := secret()
				s.Data[SecretKeyPassword] = []byte("a-new-password")
				Expect(k8sClient.Update(ctx, s)).To(Succeed())
				p0 = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name + "-0"}}
				Expect(check()).To(Equal(passwordSyncBackoff(1)))
				Eventually(func() bool { return gone(p0) }).Should(BeTrue())
				Expect(record().Attempts).To(Equal(1))

				By("once the login works the record is cleared")
				connectErr = nil
				createPod(0, true)
				Expect(check()).To(BeZero())
				Expect(secret().Annotations).NotTo(HaveKey(AnnotationPasswordSyncRestart))

				By("the pod template stays without the replication settings")
				Expect(withoutLayoutCheck(getSTS().Spec.Template.Spec.InitContainers)).To(BeEmpty())
			})

			It("does not log in to a primary that is not ready or is being deleted", func() {
				p0 := createPod(0, false)
				Expect(check()).To(BeZero())
				deleting := p0.DeepCopy()
				deleting.DeletionTimestamp = new(metav1.Now())
				deleting.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				Expect(r.checkOperatorLogin(ctx, getCluster(), secret(), []corev1.Pod{*deleting})).To(BeZero())
				Expect(connects).To(BeZero())
				Expect(gone(p0)).To(BeFalse())
			})

			It("does not restart a primary that just became ready", func() {
				p0 := createPod(0, true)
				p0.Status.Conditions[0].LastTransitionTime = metav1.NewTime(now.Add(-30 * time.Second))
				Expect(k8sClient.Status().Update(ctx, p0)).To(Succeed())
				Expect(check()).To(Equal(passwordSyncReadyGrace - 30*time.Second))
				Expect(gone(p0)).To(BeFalse())
				Expect(secret().Annotations).NotTo(HaveKey(AnnotationPasswordSyncRestart))

				now = now.Add(passwordSyncReadyGrace)
				Expect(check()).To(Equal(passwordSyncBackoff(1)))
				Eventually(func() bool { return gone(p0) }).Should(BeTrue())
			})

			It("does not restart the primary while a physical restore stopped the Cluster", func() {
				for _, ann := range []string{AnnotationRestoreInProgress, AnnotationRestoreInterrupted} {
					p0 := createPod(0, true)
					c := getCluster()
					c.Annotations = map[string]string{ann: "some-restore"}
					Expect(r.checkOperatorLogin(ctx, c, secret(), []corev1.Pod{*p0})).To(BeZero())
					Expect(connects).To(BeZero(), ann)
					Expect(gone(p0)).To(BeFalse(), ann)
				}
			})

			It("ignores other login failures and keeps the restart record", func() {
				s := secret()
				s.Annotations = map[string]string{AnnotationPasswordSyncRestart: "fp/1/1"}
				Expect(k8sClient.Update(ctx, s)).To(Succeed())
				connectErr = errors.New("dial tcp: connection refused")
				restarted, d := restartedNow()
				Expect(restarted).To(BeFalse())
				Expect(d).To(BeZero())
				Expect(connects).To(Equal(1))
				Expect(secret().Annotations).To(HaveKeyWithValue(AnnotationPasswordSyncRestart, "fp/1/1"))
			})
		})

		It("bounds the password-sync restarts per password", func() {
			state := passwordSyncRestart{Fingerprint: "fp", Attempts: passwordSyncMaxAttempts, Last: time.Unix(1, 0)}
			Expect(parsePasswordSyncRestart(state.String())).To(Equal(state))
			Expect(parsePasswordSyncRestart("legacy-value")).To(Equal(passwordSyncRestart{}))
			Expect(passwordSyncBackoff(1)).To(Equal(5 * time.Minute))
			Expect(passwordSyncBackoff(4)).To(Equal(40 * time.Minute))
		})
	})
})
