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
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	postgresv1alpha1 "github.com/ruckc/pgop/api/v1alpha1"
)

const londonStart = "DTSTART;TZID=Europe/London:20260105T021500\n" // a Monday

var _ = Describe("Backup schedule rules", func() {
	DescribeTable("translates a rule into a CronJob schedule",
		func(rule, cron, zone string) {
			s, err := parseScheduleRule(rule)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.cron).To(Equal(cron))
			Expect(*s.timeZone).To(Equal(zone))
		},
		Entry("daily at DTSTART's time", londonStart+"RRULE:FREQ=DAILY", "15 2 * * *", "Europe/London"),
		Entry("daily at listed hours", londonStart+"RRULE:FREQ=DAILY;BYHOUR=14,2;BYMINUTE=0", "0 2,14 * * *", "Europe/London"),
		Entry("daily on weekdays", londonStart+"RRULE:FREQ=DAILY;BYDAY=MO,TU,WE,TH,FR", "15 2 * * 1,2,3,4,5", "Europe/London"),
		Entry("hourly at DTSTART's minute", londonStart+"RRULE:FREQ=HOURLY", "15 * * * *", "Europe/London"),
		Entry("hourly in office hours", londonStart+"RRULE:FREQ=HOURLY;BYHOUR=9,10,11;BYMINUTE=30", "30 9,10,11 * * *", "Europe/London"),
		Entry("weekly on DTSTART's weekday", londonStart+"RRULE:FREQ=WEEKLY", "15 2 * * 1", "Europe/London"),
		Entry("weekly on Sundays", londonStart+"RRULE:FREQ=WEEKLY;BYDAY=SU;WKST=MO", "15 2 * * 0", "Europe/London"),
		Entry("monthly on DTSTART's day", londonStart+"RRULE:FREQ=MONTHLY", "15 2 5 * *", "Europe/London"),
		Entry("monthly on listed days", londonStart+"RRULE:FREQ=MONTHLY;BYMONTHDAY=1,15", "15 2 1,15 * *", "Europe/London"),
		Entry("monthly every Saturday", londonStart+"RRULE:FREQ=MONTHLY;BYDAY=SA", "15 2 * * 6", "Europe/London"),
		Entry("yearly on DTSTART's date", londonStart+"RRULE:FREQ=YEARLY", "15 2 5 1 *", "Europe/London"),
		Entry("yearly in listed months", londonStart+"RRULE:FREQ=YEARLY;BYMONTH=1,7", "15 2 5 1,7 *", "Europe/London"),
		Entry("daily in listed months", londonStart+"RRULE:FREQ=DAILY;BYMONTH=12", "15 2 * 12 *", "Europe/London"),
		Entry("UTC DTSTART", "DTSTART:20260105T030000Z\nRRULE:FREQ=DAILY", "0 3 * * *", "Etc/UTC"),
		Entry("lower case, CRLF and RRULE first", "rrule:freq=weekly;byday=fr\r\ndtstart;tzid=America/New_York:20260105T010000\r\n",
			"0 1 * * 5", "America/New_York"),
		Entry("INTERVAL=1 and BYSECOND=0", londonStart+"RRULE:FREQ=DAILY;INTERVAL=1;BYSECOND=0", "15 2 * * *", "Europe/London"),
		Entry("INTERVAL=01, BYSECOND=00 and a trailing semicolon", londonStart+"RRULE:FREQ=DAILY;INTERVAL=01;BYSECOND=00;", "15 2 * * *", "Europe/London"),
		Entry("folded lines", "DTSTART;TZID=Europe/London:2026\r\n 0105T021500\r\nRRULE:FREQ=WEEKLY;BYDAY=MO,\r\n\tTU", "15 2 * * 1,2", "Europe/London"),
		Entry("quoted TZID, lower-case t and z", "DTSTART;TZID=\"Europe/London\":20260105t021500\nRRULE:FREQ=DAILY", "15 2 * * *", "Europe/London"),
		Entry("lower-case UTC z", "DTSTART:20260105t030000z\nRRULE:FREQ=DAILY", "0 3 * * *", "Etc/UTC"),
		Entry("yearly on listed days of listed months", londonStart+"RRULE:FREQ=YEARLY;BYMONTH=6;BYMONTHDAY=1,15", "15 2 1,15 6 *", "Europe/London"),
		Entry("DTSTART in the repeated hour", "DTSTART;TZID=Europe/London:20261025T013000\nRRULE:FREQ=DAILY", "30 1 * * *", "Europe/London"),
	)

	DescribeTable("refuses rules a CronJob cannot run exactly",
		func(rule, message string) {
			_, err := parseScheduleRule(rule)
			Expect(err).To(MatchError(ContainSubstring(message)))
		},
		Entry("no DTSTART", "RRULE:FREQ=DAILY", "needs a DTSTART"),
		Entry("no RRULE", londonStart, "needs an RRULE"),
		Entry("floating DTSTART", "DTSTART:20260105T021500\nRRULE:FREQ=DAILY", "needs a time zone"),
		Entry("unknown zone", "DTSTART;TZID=Mars/Olympus:20260105T021500\nRRULE:FREQ=DAILY", "not a known IANA zone"),
		Entry("Local zone", "DTSTART;TZID=Local:20260105T021500\nRRULE:FREQ=DAILY", "not a known IANA zone"),
		Entry("TZID and Z", "DTSTART;TZID=Europe/London:20260105T021500Z\nRRULE:FREQ=DAILY", "both TZID and a UTC time"),
		Entry("a date", "DTSTART;VALUE=DATE:20260105\nRRULE:FREQ=DAILY", "must be a date-time"),
		Entry("seconds", "DTSTART;TZID=Europe/London:20260105T021530\nRRULE:FREQ=DAILY", "seconds must be 00"),
		Entry("bad date", "DTSTART;TZID=Europe/London:2026-01-05\nRRULE:FREQ=DAILY", "not YYYYMMDDTHHMMSS"),
		Entry("two RRULEs", londonStart+"RRULE:FREQ=DAILY\nRRULE:FREQ=WEEKLY", "more than one RRULE"),
		Entry("two DTSTARTs", londonStart+londonStart+"RRULE:FREQ=DAILY", "more than one DTSTART"),
		Entry("EXDATE", londonStart+"RRULE:FREQ=DAILY\nEXDATE:20260106T021500", "only DTSTART and RRULE"),
		Entry("no FREQ", londonStart+"RRULE:BYHOUR=2", "needs FREQ"),
		Entry("MINUTELY", londonStart+"RRULE:FREQ=MINUTELY", "FREQ=MINUTELY is not supported"),
		Entry("INTERVAL", londonStart+"RRULE:FREQ=DAILY;INTERVAL=2", "INTERVAL other than 1"),
		Entry("COUNT", londonStart+"RRULE:FREQ=DAILY;COUNT=3", "must not end"),
		Entry("UNTIL", londonStart+"RRULE:FREQ=DAILY;UNTIL=20270101T000000Z", "must not end"),
		Entry("BYSETPOS", londonStart+"RRULE:FREQ=MONTHLY;BYDAY=MO;BYSETPOS=1", "BYSETPOS is not supported"),
		Entry("ordinal BYDAY", londonStart+"RRULE:FREQ=MONTHLY;BYDAY=1MO", "without a number"),
		Entry("negative BYMONTHDAY", londonStart+"RRULE:FREQ=MONTHLY;BYMONTHDAY=-1", "whole numbers 1 to 31"),
		Entry("BYHOUR out of range", londonStart+"RRULE:FREQ=DAILY;BYHOUR=24", "whole numbers 0 to 23"),
		Entry("BYDAY with BYMONTHDAY", londonStart+"RRULE:FREQ=MONTHLY;BYDAY=FR;BYMONTHDAY=13", "BYDAY with BYMONTHDAY"),
		Entry("BYMONTHDAY with WEEKLY", londonStart+"RRULE:FREQ=WEEKLY;BYMONTHDAY=1", "not allowed with FREQ=WEEKLY"),
		Entry("a part twice", londonStart+"RRULE:FREQ=DAILY;BYHOUR=1;BYHOUR=2", "BYHOUR twice"),
		Entry("a rule that never runs", londonStart+"RRULE:FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=30", "never runs"),
		Entry("a malformed part", londonStart+"RRULE:FREQ=DAILY;BYHOUR", "not NAME=VALUE"),
		Entry("DTSTART in the skipped hour", "DTSTART;TZID=America/New_York:20260308T023000\nRRULE:FREQ=DAILY", "does not exist in America/New_York"),
		Entry("YEARLY with BYMONTHDAY, no BYMONTH", londonStart+"RRULE:FREQ=YEARLY;BYMONTHDAY=1", "needs BYMONTH"),
		Entry("YEARLY with BYDAY, no BYMONTH", londonStart+"RRULE:FREQ=YEARLY;BYDAY=MO", "needs BYMONTH"),
		Entry("INTERVAL=02", londonStart+"RRULE:FREQ=DAILY;INTERVAL=02", "INTERVAL other than 1"),
	)

	It("keeps cron schedules and the default as they were", func() {
		s, err := resolveSchedule("", "*/5 * * * *", defaultLogicalSchedule)
		Expect(err).NotTo(HaveOccurred())
		Expect(s).To(Equal(backupSchedule{cron: "*/5 * * * *"}))
		s, err = resolveSchedule("  ", "", defaultFullSchedule)
		Expect(err).NotTo(HaveOccurred())
		Expect(s).To(Equal(backupSchedule{cron: defaultFullSchedule}))
	})

	It("prefers the rule to the cron schedule", func() {
		s, err := resolveSchedule(londonStart+"RRULE:FREQ=DAILY", "*/5 * * * *", defaultLogicalSchedule)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.cron).To(Equal("15 2 * * *"))
	})

	It("finds the first run at or after DTSTART, in the rule's zone", func() {
		london, err := time.LoadLocation("Europe/London")
		Expect(err).NotTo(HaveOccurred())
		s, err := parseScheduleRule(londonStart + "RRULE:FREQ=WEEKLY;BYDAY=SU")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.first).To(BeTemporally("==", time.Date(2026, 1, 11, 2, 15, 0, 0, london)))

		s, err = parseScheduleRule(londonStart + "RRULE:FREQ=DAILY;BYHOUR=1")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.first).To(BeTemporally("==", time.Date(2026, 1, 6, 1, 15, 0, 0, london)))

		s, err = parseScheduleRule(londonStart + "RRULE:FREQ=DAILY")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.first).To(BeTemporally("==", s.start), "DTSTART itself is an occurrence")

		s, err = parseScheduleRule("DTSTART;TZID=Europe/London:20270301T000000\nRRULE:FREQ=YEARLY;BYMONTH=2;BYMONTHDAY=29")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.first).To(BeTemporally("==", time.Date(2028, 2, 29, 0, 0, 0, 0, london)))

		By("skipping a time the clocks skip")
		newYork, err := time.LoadLocation("America/New_York")
		Expect(err).NotTo(HaveOccurred())
		s, err = parseScheduleRule("DTSTART;TZID=America/New_York:20260307T030000\nRRULE:FREQ=DAILY;BYHOUR=2;BYMINUTE=30")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.cron).To(Equal("30 2 * * *"))
		Expect(s.first).To(BeTemporally("==", time.Date(2026, 3, 9, 2, 30, 0, 0, newYork)), "8 March 02:30 does not exist")
	})

	It("holds a schedule until its first run", func() {
		s, err := parseScheduleRule(londonStart + "RRULE:FREQ=WEEKLY;BYDAY=SU")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.holdUntil(s.start.Add(-time.Hour))).To(Equal(s.first))
		Expect(s.holdUntil(s.start.Add(time.Hour))).To(Equal(s.first), "DTSTART passed, the first run not yet")
		Expect(s.holdUntil(s.first)).To(Equal(s.first), "lifted a little after the first run, never before")
		Expect(s.holdUntil(s.first.Add(holdRelease))).To(BeZero())
		Expect(backupSchedule{cron: defaultLogicalSchedule}.holdUntil(time.Now())).To(BeZero())
	})

	Describe("holdCronJob", func() {
		until := time.Date(2030, 1, 1, 2, 0, 0, 0, time.UTC)

		It("suspends a CronJob and lifts only its own suspension", func() {
			cj := &batchv1.CronJob{}
			Expect(holdCronJob(cj, until)).To(BeTrue())
			Expect(*cj.Spec.Suspend).To(BeTrue())
			Expect(cj.Annotations).To(HaveKeyWithValue(annotationHeldUntil, "2030-01-01T02:00:00Z"))
			Expect(holdCronJob(cj, until)).To(BeFalse())
			Expect(holdCronJob(cj, time.Time{})).To(BeTrue())
			Expect(*cj.Spec.Suspend).To(BeFalse())
			Expect(cj.Annotations).NotTo(HaveKey(annotationHeldUntil))
			Expect(holdCronJob(cj, time.Time{})).To(BeFalse())
		})

		It("leaves a CronJob the user suspended alone", func() {
			cj := &batchv1.CronJob{Spec: batchv1.CronJobSpec{Suspend: new(true)}}
			Expect(holdCronJob(cj, until)).To(BeFalse())
			Expect(holdCronJob(cj, time.Time{})).To(BeFalse())
			Expect(*cj.Spec.Suspend).To(BeTrue())
		})

		It("does not suspend again a held CronJob the user resumed", func() {
			cj := &batchv1.CronJob{}
			holdCronJob(cj, until)
			cj.Spec.Suspend = new(false)
			Expect(holdCronJob(cj, until)).To(BeFalse())
			Expect(*cj.Spec.Suspend).To(BeFalse())
		})

		It("follows a moved first run", func() {
			cj := &batchv1.CronJob{}
			holdCronJob(cj, until)
			Expect(holdCronJob(cj, until.Add(time.Hour))).To(BeTrue())
			Expect(cj.Annotations).To(HaveKeyWithValue(annotationHeldUntil, "2030-01-01T03:00:00Z"))
		})
	})
})

var _ = Describe("CronJob spec hash", func() {
	It("does not change for cron schedules, which set no timeZone", func() {
		cj := &batchv1.CronJob{Spec: batchv1.CronJobSpec{Schedule: defaultLogicalSchedule, TimeZone: backupSchedule{cron: defaultLogicalSchedule}.timeZone}}
		b, err := json.Marshal(cj.Spec)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(b)).NotTo(ContainSubstring("timeZone"))
	})
})

var _ = Describe("Backup schedule rules (envtest)", func() {
	const ns = "default"
	var (
		ctx    context.Context
		suffix string
	)
	BeforeEach(func() {
		ctx = context.Background()
		suffix = fmt.Sprintf("%d", time.Now().UnixNano())
	})

	reconcileBackup := func(backup *postgresv1alpha1.Backup) (reconcile.Result, *metav1.Condition) {
		r := &BackupReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		req := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(backup)}
		res, err := r.Reconcile(ctx, req)
		Expect(err).NotTo(HaveOccurred())
		Expect(k8sClient.Get(ctx, req.NamespacedName, backup)).To(Succeed())
		return res, meta.FindStatusCondition(backup.Status.Conditions, ConditionTypeAvailable)
	}
	cronJob := func(name string) *batchv1.CronJob {
		cj := &batchv1.CronJob{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, cj)).To(Succeed())
		return cj
	}
	newBackup := func(prefix string, physical *postgresv1alpha1.PhysicalBackupConfig) *postgresv1alpha1.Backup {
		clusterName := prefix + "-" + suffix
		Expect(k8sClient.Create(ctx, &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage},
		})).To(Succeed())
		backup := &postgresv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: prefix + "-backup-" + suffix, Namespace: ns},
			Spec:       physicalBackupSpec(clusterName),
		}
		backup.Spec.Physical = physical
		Expect(k8sClient.Create(ctx, backup)).To(Succeed())
		return backup
	}

	It("schedules the CronJobs from the rules, in the rule's zone, next to a cron schedule", func() {
		backup := newBackup("rrule", &postgresv1alpha1.PhysicalBackupConfig{
			FullScheduleRule:    "DTSTART;TZID=America/Chicago:20260104T013000\nRRULE:FREQ=WEEKLY;BYDAY=SU",
			FullSchedule:        "0 5 * * *", // ignored: the rule wins
			IncrementalSchedule: "0 3 * * 1-6",
		})
		_, cond := reconcileBackup(backup)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(Equal("Backup CronJobs are scheduled"))

		full := cronJob(backup.Name + "-full")
		Expect(full.Spec.Schedule).To(Equal("30 1 * * 0"))
		Expect(full.Spec.TimeZone).To(HaveValue(Equal("America/Chicago")))
		Expect(full.Spec.Suspend).To(Or(BeNil(), HaveValue(BeFalse())))
		Expect(full.Annotations).NotTo(HaveKey(annotationHeldUntil))
		incr := cronJob(backup.Name + "-incremental")
		Expect(incr.Spec.Schedule).To(Equal("0 3 * * 1-6"))
		Expect(incr.Spec.TimeZone).To(BeNil())
	})

	It("keeps a CronJob suspended until the rule's first run", func() {
		backup := newBackup("rrulehold", &postgresv1alpha1.PhysicalBackupConfig{
			IncrementalScheduleRule: "DTSTART;TZID=Europe/Paris:20991231T230000\nRRULE:FREQ=DAILY",
		})
		res, cond := reconcileBackup(backup)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(ContainSubstring("suspended until the schedule rule's first run at 2099-12-31T22:00:00Z"))
		Expect(res.RequeueAfter).To(Equal(time.Minute))

		incr := cronJob(backup.Name + "-incremental")
		Expect(incr.Spec.Suspend).To(HaveValue(BeTrue()))
		Expect(incr.Annotations).To(HaveKeyWithValue(annotationHeldUntil, "2099-12-31T22:00:00Z"))
		Expect(cronJob(backup.Name + "-full").Spec.Suspend).To(Or(BeNil(), HaveValue(BeFalse())))

		By("lifting the hold once the first run is due")
		backup.Spec.Physical.IncrementalScheduleRule = "DTSTART;TZID=Europe/Paris:20260101T230000\nRRULE:FREQ=DAILY"
		Expect(k8sClient.Update(ctx, backup)).To(Succeed())
		_, cond = reconcileBackup(backup)
		Expect(cond.Message).To(Equal("Backup CronJobs are scheduled"))
		incr = cronJob(backup.Name + "-incremental")
		Expect(incr.Spec.Suspend).To(HaveValue(BeFalse()))
		Expect(incr.Annotations).NotTo(HaveKey(annotationHeldUntil))
		Expect(incr.Spec.Schedule).To(Equal("0 23 * * *"))
		Expect(incr.Spec.TimeZone).To(HaveValue(Equal("Europe/Paris")))
	})

	It("holds the logical CronJobs until the rule's first run and requeues for it", func() {
		first := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Minute)
		Expect(k8sClient.Create(ctx, &postgresv1alpha1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Name: "rrulelog-" + suffix, Namespace: ns},
			Spec:       postgresv1alpha1.ClusterSpec{Image: DefaultPostgresImage},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &postgresv1alpha1.Database{
			ObjectMeta: metav1.ObjectMeta{Name: "rrulelog-db-" + suffix, Namespace: ns},
			Spec: postgresv1alpha1.DatabaseSpec{
				ClusterRef: postgresv1alpha1.ClusterReference{Name: "rrulelog-" + suffix},
			},
		})).To(Succeed())
		backup := &postgresv1alpha1.Backup{
			ObjectMeta: metav1.ObjectMeta{Name: "rrulelog-backup-" + suffix, Namespace: ns},
			Spec: postgresv1alpha1.BackupSpec{
				Type:         postgresv1alpha1.BackupTypeLogical,
				DatabaseRef:  &postgresv1alpha1.ClusterReference{Name: "rrulelog-db-" + suffix},
				ScheduleRule: "DTSTART:" + first.Format("20060102T150405") + "Z\nRRULE:FREQ=DAILY",
				Destination:  physicalBackupSpec("unused").Destination,
			},
		}
		Expect(k8sClient.Create(ctx, backup)).To(Succeed())
		res, cond := reconcileBackup(backup)
		Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		Expect(cond.Message).To(ContainSubstring(first.Format(time.RFC3339)))
		Expect(res.RequeueAfter).To(BeNumerically("~", time.Until(first.Add(holdRelease)), 5*time.Second))
		for _, runType := range []string{"schema", "data"} {
			cj := cronJob(backup.Name + "-" + runType)
			Expect(cj.Spec.Schedule).To(Equal(fmt.Sprintf("%d %d * * *", first.Minute(), first.Hour())))
			Expect(cj.Spec.TimeZone).To(HaveValue(Equal("Etc/UTC")))
			Expect(cj.Spec.Suspend).To(HaveValue(BeTrue()))
			Expect(cj.Spec.JobTemplate.Spec.Template.Spec.AutomountServiceAccountToken).To(HaveValue(BeFalse()))
		}
	})

	It("reports a rule it cannot run as Invalid", func() {
		backup := newBackup("rrulebad", &postgresv1alpha1.PhysicalBackupConfig{
			FullScheduleRule: "DTSTART;TZID=Europe/London:20260101T020000\nRRULE:FREQ=DAILY;INTERVAL=2",
		})
		_, cond := reconcileBackup(backup)
		Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		Expect(cond.Reason).To(Equal(reasonInvalid))
		Expect(cond.Message).To(ContainSubstring("physical.fullScheduleRule: INTERVAL other than 1"))
		err := k8sClient.Get(ctx, types.NamespacedName{Name: backup.Name + "-full", Namespace: ns}, &batchv1.CronJob{})
		Expect(err).To(HaveOccurred())
	})
})
