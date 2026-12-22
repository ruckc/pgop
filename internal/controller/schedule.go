package controller

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// backupSchedule is what a Backup schedule becomes on a CronJob.
type backupSchedule struct {
	// cron is the CronJob spec.schedule.
	cron string
	// timeZone is the CronJob spec.timeZone; nil keeps the
	// kube-controller-manager's zone (the behaviour of the cron fields).
	timeZone *string
	// start is the rule's DTSTART; zero for a cron schedule. No Job runs
	// before it.
	start time.Time
	// first is the rule's first occurrence (at or after start).
	first time.Time
}

// cronFields are the five cron fields as sorted value lists; nil is "*".
type cronFields [5][]int

func (f cronFields) String() string {
	out := make([]string, len(f))
	for i, values := range f {
		out[i] = cronField(values)
	}
	return strings.Join(out, " ")
}

func matches(values []int, v int) bool {
	return values == nil || slices.Contains(values, v)
}

// firstRun is the first time at or after from (in loc) the fields match, or
// false if there is none within eight years (the longest gap between 29
// Februaries). Never both day-of-month and weekday are restricted. A wall
// time the clocks skip (daylight saving) is not a match: time.Date would
// move it to another hour, which the CronJob does not run at.
func (f cronFields) firstRun(from time.Time) (time.Time, bool) {
	minutes, hours := orAll(f[0], 60), orAll(f[1], 24)
	day := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, from.Location())
	for range 8*366 + 1 {
		if matches(f[2], day.Day()) && matches(f[3], int(day.Month())) && matches(f[4], int(day.Weekday())) {
			for _, h := range hours {
				for _, m := range minutes {
					t := time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, day.Location())
					if t.Hour() != h || t.Minute() != m || t.Day() != day.Day() {
						continue
					}
					if !t.Before(from) {
						return t, true
					}
				}
			}
		}
		day = day.AddDate(0, 0, 1)
	}
	return time.Time{}, false
}

func orAll(values []int, n int) []int {
	if values != nil {
		return values
	}
	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	return all
}

// resolveSchedule picks a Backup schedule: the RFC 5545 rule when one is set,
// else the (deprecated) cron expression, else the default cron expression.
func resolveSchedule(rule, cron, defaultCron string) (backupSchedule, error) {
	if strings.TrimSpace(rule) != "" {
		return parseScheduleRule(rule)
	}
	return backupSchedule{cron: defaultString(cron, defaultCron)}, nil
}

var weekdayCodes = map[string]int{"SU": 0, "MO": 1, "TU": 2, "WE": 3, "TH": 4, "FR": 5, "SA": 6}

// parseScheduleRule translates an RFC 5545 recurrence ("DTSTART;TZID=Zone:
// YYYYMMDDTHHMMSS" or "DTSTART:YYYYMMDDTHHMMSSZ", then "RRULE:...", on
// separate lines) into a CronJob schedule in the rule's time zone. Only the
// rules a CronJob runs exactly are accepted: INTERVAL=1, FREQ HOURLY to
// YEARLY, BYMINUTE, BYHOUR, BYDAY (no ordinals), BYMONTHDAY (positive),
// BYMONTH and WKST; never BYDAY together with BYMONTHDAY (a CronJob would
// run on either, the rule only on both). COUNT and UNTIL are refused, since a
// backup schedule that ends silently is a trap.
func parseScheduleRule(text string) (backupSchedule, error) {
	var dtstart, rrule string
	// RFC 5545 3.1: a line break followed by a space or tab continues the line.
	text = strings.NewReplacer("\r\n ", "", "\r\n\t", "", "\n ", "", "\n\t", "").Replace(text)
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		name, _, _ = strings.Cut(name, ";")
		switch strings.ToUpper(name) {
		case "DTSTART":
			if dtstart != "" {
				return backupSchedule{}, errors.New("schedule rule has more than one DTSTART")
			}
			dtstart = line
		case "RRULE":
			if rrule != "" {
				return backupSchedule{}, errors.New("schedule rule has more than one RRULE; use one Backup per rule")
			}
			_, rrule, _ = strings.Cut(line, ":")
			rrule = strings.TrimSuffix(rrule, ";")
		default:
			return backupSchedule{}, fmt.Errorf("schedule rule line %q is not supported (only DTSTART and RRULE)", line)
		}
	}
	if dtstart == "" {
		return backupSchedule{}, errors.New("schedule rule needs a DTSTART line, for example DTSTART;TZID=Europe/London:20260101T020000")
	}
	if rrule == "" {
		return backupSchedule{}, errors.New("schedule rule needs an RRULE line, for example RRULE:FREQ=DAILY")
	}
	start, zone, err := parseDTSTART(dtstart)
	if err != nil {
		return backupSchedule{}, err
	}
	fields, err := rruleToCron(rrule, start)
	if err != nil {
		return backupSchedule{}, err
	}
	first, ok := fields.firstRun(start)
	if !ok {
		return backupSchedule{}, errors.New("schedule rule never runs (no date matches it)")
	}
	return backupSchedule{cron: fields.String(), timeZone: &zone, start: start, first: first}, nil
}

// parseDTSTART reads "DTSTART;TZID=Area/City:YYYYMMDDTHHMMSS" or
// "DTSTART:YYYYMMDDTHHMMSSZ". A floating time (no zone) is refused: which
// zone it means would be the controller's guess.
func parseDTSTART(line string) (time.Time, string, error) {
	head, value, ok := strings.Cut(line, ":")
	if !ok {
		return time.Time{}, "", fmt.Errorf("DTSTART %q has no value", line)
	}
	zone := ""
	for param := range strings.SplitSeq(head, ";") {
		key, val, _ := strings.Cut(param, "=")
		switch strings.ToUpper(key) {
		case "DTSTART":
		case "TZID":
			zone = strings.Trim(val, "\"")
		case "VALUE":
			if !strings.EqualFold(val, "DATE-TIME") {
				return time.Time{}, "", fmt.Errorf("DTSTART must be a date-time, not %s", val)
			}
		default:
			return time.Time{}, "", fmt.Errorf("DTSTART parameter %q is not supported", param)
		}
	}
	value = strings.ToUpper(value)
	utc := strings.HasSuffix(value, "Z")
	switch {
	case utc && zone != "":
		return time.Time{}, "", errors.New("DTSTART has both TZID and a UTC time (Z); give one")
	case utc:
		zone = "Etc/UTC"
		value = strings.TrimSuffix(value, "Z")
	case zone == "":
		return time.Time{}, "", errors.New("DTSTART needs a time zone: DTSTART;TZID=Area/City:YYYYMMDDTHHMMSS, or a UTC time ending in Z")
	}
	loc, err := time.LoadLocation(zone)
	if err != nil || zone == "Local" {
		return time.Time{}, "", fmt.Errorf("DTSTART time zone %q is not a known IANA zone", zone)
	}
	start, err := time.ParseInLocation("20060102T150405", value, loc)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("DTSTART %q is not YYYYMMDDTHHMMSS", value)
	}
	if start.Second() != 0 {
		return time.Time{}, "", errors.New("DTSTART seconds must be 00: a CronJob runs on whole minutes")
	}
	if start.Format("20060102T150405") != value {
		// time.ParseInLocation moved a wall time the clocks skip; the rule's
		// times of day come from DTSTART, so that would shift every run.
		return time.Time{}, "", fmt.Errorf("DTSTART %s does not exist in %s (the clocks skip it for daylight saving); pick another time", value, zone)
	}
	return start, zone, nil
}

// rruleParts are the RRULE fields a CronJob can express.
type rruleParts struct {
	freq                                     string
	minutes, hours, monthDays, months, wdays []int
}

func parseRRULE(rule string) (rruleParts, error) {
	var p rruleParts
	seen := map[string]bool{}
	for part := range strings.SplitSeq(rule, ";") {
		key, val, ok := strings.Cut(part, "=")
		key = strings.ToUpper(strings.TrimSpace(key))
		if !ok || val == "" {
			return p, fmt.Errorf("RRULE part %q is not NAME=VALUE", part)
		}
		if seen[key] {
			return p, fmt.Errorf("RRULE has %s twice", key)
		}
		seen[key] = true
		var err error
		switch key {
		case "FREQ":
			p.freq = strings.ToUpper(val)
		case "INTERVAL":
			if n, convErr := strconv.Atoi(val); convErr != nil || n != 1 {
				err = errors.New("INTERVAL other than 1 is not supported: a CronJob cannot count periods from DTSTART; list the hours or days instead")
			}
		case "WKST":
			_, ok := weekdayCodes[strings.ToUpper(val)]
			if !ok {
				err = fmt.Errorf("WKST %q is not a weekday", val)
			}
		case "BYMINUTE":
			p.minutes, err = intList(key, val, 0, 59)
		case "BYHOUR":
			p.hours, err = intList(key, val, 0, 23)
		case "BYMONTHDAY":
			p.monthDays, err = intList(key, val, 1, 31)
		case "BYMONTH":
			p.months, err = intList(key, val, 1, 12)
		case "BYDAY":
			p.wdays, err = weekdayList(val)
		case "COUNT", "UNTIL":
			err = fmt.Errorf("%s is not supported: a backup schedule must not end; delete or suspend the Backup instead", key)
		case "BYSECOND":
			if n, convErr := strconv.Atoi(val); convErr != nil || n != 0 {
				err = errors.New("BYSECOND is not supported: a CronJob runs on whole minutes")
			}
		default:
			err = fmt.Errorf("RRULE part %s is not supported (supported: FREQ, INTERVAL=1, BYMINUTE, BYHOUR, BYDAY, BYMONTHDAY, BYMONTH, WKST)", key)
		}
		if err != nil {
			return p, err
		}
	}
	return p, nil
}

// rruleToCron gives the cron fields that run exactly the occurrences of the
// RRULE (from DTSTART on).
func rruleToCron(rule string, start time.Time) (cronFields, error) {
	p, err := parseRRULE(rule)
	if err != nil {
		return cronFields{}, err
	}
	if len(p.wdays) > 0 && len(p.monthDays) > 0 {
		return cronFields{}, errors.New("BYDAY with BYMONTHDAY is not supported: the rule needs both to match, a CronJob runs when either does")
	}
	minute := []int{start.Minute()}
	hour := []int{start.Hour()}
	var monthDay, month, wday []int // nil is "*"
	switch p.freq {
	case "HOURLY":
		hour = nil
	case "DAILY":
	case "WEEKLY":
		if len(p.monthDays) > 0 {
			return cronFields{}, errors.New("BYMONTHDAY is not allowed with FREQ=WEEKLY (RFC 5545)")
		}
		wday = []int{int(start.Weekday())}
	case "MONTHLY":
		if len(p.wdays) == 0 {
			monthDay = []int{start.Day()}
		}
	case "YEARLY":
		if len(p.months) == 0 && (len(p.wdays) > 0 || len(p.monthDays) > 0) {
			// RFC 5545 expands BYDAY and BYMONTHDAY over the whole year here
			// (every month), which readers rarely expect from YEARLY.
			return cronFields{}, errors.New("FREQ=YEARLY with BYDAY or BYMONTHDAY needs BYMONTH; for every month use FREQ=MONTHLY or FREQ=WEEKLY")
		}
		if len(p.wdays) == 0 && len(p.monthDays) == 0 {
			monthDay = []int{start.Day()}
			if len(p.months) == 0 {
				month = []int{int(start.Month())}
			}
		}
	case "":
		return cronFields{}, errors.New("RRULE needs FREQ")
	default:
		return cronFields{}, fmt.Errorf("FREQ=%s is not supported (HOURLY, DAILY, WEEKLY, MONTHLY or YEARLY)", p.freq)
	}
	fields := cronFields{
		orList(p.minutes, minute), orList(p.hours, hour), orList(p.monthDays, monthDay),
		orList(p.months, month), orList(p.wdays, wday),
	}
	for i := range fields {
		fields[i] = normalize(fields[i])
	}
	return fields, nil
}

func orList(set, fallback []int) []int {
	if len(set) > 0 {
		return set
	}
	return fallback
}

func normalize(values []int) []int {
	if values == nil {
		return nil
	}
	s := slices.Clone(values)
	slices.Sort(s)
	return slices.Compact(s)
}

func cronField(values []int) string {
	if len(values) == 0 {
		return "*"
	}
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.Itoa(v)
	}
	return strings.Join(out, ",")
}

func intList(key, val string, low, high int) ([]int, error) {
	var out []int
	for item := range strings.SplitSeq(val, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(item))
		if err != nil || n < low || n > high {
			return nil, fmt.Errorf("%s value %q is not supported (whole numbers %d to %d)", key, item, low, high)
		}
		out = append(out, n)
	}
	return out, nil
}

func weekdayList(val string) ([]int, error) {
	var out []int
	for item := range strings.SplitSeq(val, ",") {
		d, ok := weekdayCodes[strings.ToUpper(strings.TrimSpace(item))]
		if !ok {
			return nil, fmt.Errorf("BYDAY value %q is not supported (SU, MO, TU, WE, TH, FR or SA, without a number)", item)
		}
		out = append(out, d)
	}
	return out, nil
}

// holdRelease is how long after the first run the hold is lifted. Lifting it
// late is harmless (the CronJob controller runs the first occurrence as a
// missed schedule); lifting it early, by clock skew between the operator
// and the kube-controller-manager, would run an occurrence before DTSTART.
const holdRelease = 10 * time.Second

// holdUntil is the rule's first occurrence (at or after DTSTART) while the
// hold on its CronJobs lasts, that is until holdRelease after it, else zero.
// Until then the CronJobs are kept suspended (see holdCronJob).
func (s backupSchedule) holdUntil(now time.Time) time.Time {
	if s.first.IsZero() || !now.Before(s.first.Add(holdRelease)) {
		return time.Time{}
	}
	return s.first
}
