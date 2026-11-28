package main

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

// Rule is a smart schedule: on which days, and when on those days. A job can have several; they add up.
type Rule struct {
	Days    string   `toml:"days,omitempty" json:"days"`       // every-day (default), weekdays, weekends, mon..sun, first-of-month, last-of-month, 1..31; comma-separated
	Every   string   `toml:"every,omitempty" json:"every"`     // run every this long, e.g. 15m, 1h, 3h
	At      []string `toml:"at,omitempty" json:"at"`           // or at these times, e.g. ["09:00", "17:30"]
	From    string   `toml:"from,omitempty" json:"from"`       // with every: window start (default 00:00)
	To      string   `toml:"to,omitempty" json:"to"`           // with every: window end, inclusive (default 23:59)
	Command string   `toml:"command,omitempty" json:"command"` // optional: run this instead of the job's command

	weekdays [7]bool
	dom      [32]bool
	lastDay  bool
	times    []int // minutes after midnight, sorted
	loc      *time.Location
}

var weekdayNames = map[string]time.Weekday{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}

func parseClock(s string) (int, error) {
	t, err := time.Parse("15:04", strings.TrimSpace(s))
	if err != nil {
		return 0, fmt.Errorf("time %q: use HH:MM, like 09:30", s)
	}
	return t.Hour()*60 + t.Minute(), nil
}

func (r *Rule) parse(loc *time.Location) error {
	r.loc = loc
	r.weekdays, r.dom, r.lastDay, r.times = [7]bool{}, [32]bool{}, false, nil
	days := strings.ToLower(strings.TrimSpace(r.Days))
	if days == "" {
		days = "every-day"
	}
	for _, tok := range strings.Split(days, ",") {
		tok = strings.TrimSpace(tok)
		switch tok {
		case "every-day", "daily":
			r.weekdays = [7]bool{true, true, true, true, true, true, true}
		case "weekdays":
			for d := 1; d <= 5; d++ {
				r.weekdays[d] = true
			}
		case "weekends":
			r.weekdays[0], r.weekdays[6] = true, true
		case "first-of-month":
			r.dom[1] = true
		case "last-of-month":
			r.lastDay = true
		default:
			if wd, ok := weekdayNames[tok[:min(3, len(tok))]]; ok && (len(tok) == 3 || tok == strings.ToLower(wd.String())) {
				r.weekdays[wd] = true
			} else if n, err := strconv.Atoi(tok); err == nil && n >= 1 && n <= 31 {
				r.dom[n] = true
			} else {
				return fmt.Errorf("days: don't know %q (use every-day, weekdays, weekends, mon..sun, first-of-month, last-of-month or 1-31)", tok)
			}
		}
	}

	switch {
	case r.Every != "" && len(r.At) > 0:
		return errors.New("a rule takes either every or at, not both")
	case len(r.At) > 0:
		if r.From != "" || r.To != "" {
			return errors.New("from/to only apply with every")
		}
		seen := map[int]bool{}
		for _, a := range r.At {
			m, err := parseClock(a)
			if err != nil {
				return err
			}
			if !seen[m] {
				seen[m] = true
				r.times = append(r.times, m)
			}
		}
		sort.Ints(r.times)
	case r.Every != "":
		d, err := time.ParseDuration(r.Every)
		if err != nil || d < time.Minute || d > 24*time.Hour || d%time.Minute != 0 {
			return fmt.Errorf("every %q: use whole minutes from 1m to 24h, like 15m or 3h", r.Every)
		}
		from, to := 0, 24*60-1
		if r.From != "" {
			if from, err = parseClock(r.From); err != nil {
				return err
			}
		}
		if r.To != "" {
			if to, err = parseClock(r.To); err != nil {
				return err
			}
		}
		if to < from {
			return errors.New("to must be later than from")
		}
		for m := from; m <= to; m += int(d / time.Minute) {
			r.times = append(r.times, m)
		}
	default:
		return errors.New("a rule needs every (like 1h) or at (like 09:00)")
	}
	return nil
}

func (r *Rule) matchesDay(d time.Time) bool {
	return r.weekdays[d.Weekday()] || r.dom[d.Day()] || r.lastDay && d.AddDate(0, 0, 1).Day() == 1
}

// Next returns the first run time after t, or the zero time if there's none within ~13 months.
func (r *Rule) Next(t time.Time) time.Time {
	lt := t.In(r.loc)
	for d := 0; d <= 400; d++ {
		day := time.Date(lt.Year(), lt.Month(), lt.Day()+d, 12, 0, 0, 0, r.loc) // noon: safe from DST edges
		if !r.matchesDay(day) {
			continue
		}
		for _, m := range r.times {
			c := time.Date(day.Year(), day.Month(), day.Day(), m/60, m%60, 0, 0, r.loc)
			if c.After(t) {
				return c
			}
		}
	}
	return time.Time{}
}

func (r *Rule) fires(t time.Time) bool { return r.Next(t.Add(-time.Second)).Equal(t) }

func (r *Rule) describe() string {
	days := strings.ReplaceAll(strings.TrimSpace(r.Days), "-", " ")
	if days == "" {
		days = "every day"
	}
	s := days
	if r.Every != "" {
		s += " every " + r.Every
		if r.From != "" || r.To != "" {
			s += " " + orDefault(r.From, "00:00") + "–" + orDefault(r.To, "23:59")
		}
	} else {
		s += " at " + strings.Join(r.At, ", ")
	}
	if r.Command != "" {
		s += " (own command)"
	}
	return s
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

// multiSchedule combines a cron expression (optional) and rules: it fires at the earliest of them.
type multiSchedule struct {
	cron  cron.Schedule
	rules []*Rule
}

func (m multiSchedule) Next(t time.Time) time.Time {
	var best time.Time
	consider := func(n time.Time) {
		if !n.IsZero() && (best.IsZero() || n.Before(best)) {
			best = n
		}
	}
	if m.cron != nil {
		consider(m.cron.Next(t))
	}
	for _, r := range m.rules {
		consider(r.Next(t))
	}
	return best
}

// commandAt is the command to run for the run scheduled at t: the first rule firing then decides.
func (j *Job) commandAt(t time.Time) string {
	for _, r := range j.Rules {
		if r.fires(t) && r.Command != "" {
			return r.Command
		} else if r.fires(t) {
			return j.Command
		}
	}
	return j.Command
}

// scheduleText is a short human description of when the job runs.
func (j *Job) scheduleText() string {
	var parts []string
	if j.Schedule != "" {
		parts = append(parts, j.Schedule)
	}
	for _, r := range j.Rules {
		parts = append(parts, r.describe())
	}
	return strings.Join(parts, "; ")
}
