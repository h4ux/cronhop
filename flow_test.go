package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRules(t *testing.T) {
	utc := time.UTC
	at := func(s string) time.Time { tm, _ := time.ParseInLocation("2006-01-02 15:04", s, utc); return tm }
	parse := func(r *Rule) *Rule {
		if err := r.parse(utc); err != nil {
			t.Fatal(err)
		}
		return r
	}
	// 2026-11-27 is a Friday; 2026-11-30 is the last day of November (a Monday)
	cases := []struct {
		rule *Rule
		from string
		want []string
	}{
		{&Rule{Days: "weekdays", Every: "1h"}, "2026-11-27 22:30", []string{"2026-11-27 23:00", "2026-11-30 00:00"}},
		{&Rule{Days: "weekends", Every: "3h"}, "2026-11-27 22:30", []string{"2026-11-28 00:00", "2026-11-28 03:00"}},
		{&Rule{Days: "last-of-month", Every: "3h", From: "08:00", To: "20:00"}, "2026-11-27 00:00", []string{"2026-11-30 08:00", "2026-11-30 11:00"}},
		{&Rule{Days: "mon,friday", At: []string{"17:30", "09:00"}}, "2026-11-27 10:00", []string{"2026-11-27 17:30", "2026-11-30 09:00"}},
		{&Rule{Days: "1,15", At: []string{"06:00"}}, "2026-11-27 10:00", []string{"2026-12-01 06:00", "2026-12-15 06:00"}},
		{&Rule{Days: "last-of-month", At: []string{"23:00"}}, "2027-02-01 00:00", []string{"2027-02-28 23:00", "2027-03-31 23:00"}},
	}
	for _, c := range cases {
		parse(c.rule)
		tm := at(c.from)
		for _, w := range c.want {
			tm = c.rule.Next(tm)
			if !tm.Equal(at(w)) {
				t.Errorf("%s from %s: got %s, want %s", c.rule.describe(), c.from, tm.Format("2006-01-02 15:04"), w)
				break
			}
		}
	}
	for _, bad := range []*Rule{{Every: "90s"}, {Every: "1h", At: []string{"09:00"}}, {}, {Days: "someday", Every: "1h"},
		{Every: "1h", From: "20:00", To: "08:00"}, {At: []string{"25:00"}}, {Days: "monxyz", Every: "1h"}} {
		if bad.parse(utc) == nil {
			t.Errorf("rule %+v should be rejected", bad)
		}
	}
}

func TestRulesInJob(t *testing.T) {
	jobs, err := loadConfig(writeConfig(t, `
[[job]]
name = "smart"
command = "echo weekday"
timezone = "UTC"
[[job.rule]]
days = "weekdays"
every = "1h"
[[job.rule]]
days = "weekends"
every = "3h"
command = "echo weekend"
`))
	if err != nil {
		t.Fatal(err)
	}
	j := jobs[0]
	sat := time.Date(2026, 11, 28, 3, 0, 0, 0, time.UTC)
	fri := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
	if j.commandAt(sat) != "echo weekend" || j.commandAt(fri) != "echo weekday" {
		t.Fatalf("commandAt: %q %q", j.commandAt(sat), j.commandAt(fri))
	}
	if n := j.sched.Next(time.Date(2026, 11, 27, 23, 30, 0, 0, time.UTC)); !n.Equal(time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("next: %v", n)
	}
	if !strings.Contains(j.scheduleText(), "weekends every 3h (own command)") {
		t.Fatal(j.scheduleText())
	}
	// round trip through the saver
	path := writeConfig(t, "")
	if err := saveConfig(path, globals{}, jobs); err != nil {
		t.Fatal(err)
	}
	again, err := loadConfig(path)
	if err != nil || len(again[0].Rules) != 2 || again[0].Rules[1].Command != "echo weekend" {
		b, _ := os.ReadFile(path)
		t.Fatalf("round trip: %v\n%s", err, b)
	}
	if _, err := loadConfig(writeConfig(t, "[[job]]\nname=\"x\"\ncommand=\"x\"\n")); err == nil {
		t.Fatal("a job with no schedule and no rules must be rejected")
	}
}

func TestFlow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	state := "building"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"build":{"state":"` + state + `","version":"1.2.3"},"items":[{"n":5}],"note":"it's; rm -rf /"}`))
	}))
	defer srv.Close()

	j := &Job{Name: "deploy", Schedule: "@hourly", Command: "echo deploying {{version}} {{note}} n={{n}}",
		When: &When{Target: srv.URL, Path: "build.state", Op: "equals", Value: "ready",
			Vars: map[string]string{"version": "build.version", "note": "note", "n": "items.0.n"}}}
	if err := j.validate(); err != nil {
		t.Fatal(err)
	}
	r := runJob(context.Background(), j, nil)
	if !r.OK || !r.Skipped {
		t.Fatalf("not ready: should be skipped, got %+v", r)
	}
	state = "ready"
	r = runJob(context.Background(), j, nil)
	b, _ := os.ReadFile(r.Log)
	if !r.OK || r.Skipped || !strings.Contains(string(b), "deploying 1.2.3 it's; rm -rf / n=5") {
		t.Fatalf("ready: should run with variables (safely quoted), got %+v\n%s", r, b)
	}

	// conditions and edge cases
	check := func(w *When, wantMet bool) {
		t.Helper()
		jj := &Job{Name: "c", Schedule: "@hourly", Command: "true", When: w}
		if err := jj.validate(); err != nil {
			t.Fatal(err)
		}
		res, err := runCheck(context.Background(), jj)
		if err != nil {
			t.Fatal(err)
		}
		if res.Met != wantMet {
			t.Errorf("%s: met=%v (%s)", w.describe(), res.Met, res.Why)
		}
	}
	check(&When{Target: srv.URL, Path: "items.0.n", Op: "gt", Value: "4"}, true)
	check(&When{Target: srv.URL, Path: "items.0.n", Op: "lte", Value: "4"}, false)
	check(&When{Target: srv.URL, Path: "build.missing", Op: "exists"}, false)
	check(&When{Target: srv.URL, Path: "build.missing", Op: "not_exists"}, true)
	check(&When{Target: srv.URL, Path: "@status", Op: "equals", Value: "200"}, true)
	check(&When{Target: srv.URL, Op: "contains", Value: "1.2.3"}, true)
	check(&When{Target: srv.URL, Path: "build.version", Op: "matches", Value: `^1\.\d+`}, true)
	check(&When{Target: "local", Command: "echo hello; exit 3", Path: "@status", Op: "equals", Value: "3"}, true)
	check(&When{Target: "local", Command: "echo hello", Op: "equals", Value: "hello"}, true)

	// a check that can't run fails the run (and alerts), it isn't silently skipped
	bad := &Job{Name: "bad", Schedule: "@hourly", Command: "true", When: &When{Target: "http://127.0.0.1:1/x", Op: "exists", Path: "a"}}
	bad.validate()
	if r := runJob(context.Background(), bad, nil); r.OK {
		t.Fatal("unreachable check should fail the run")
	}
	for _, w := range []*When{{Target: srv.URL, Op: "gt", Value: "abc"}, {Target: srv.URL, Op: "nope"}, {Target: "local"},
		{Target: srv.URL, Vars: map[string]string{"status": "x"}}, {Target: srv.URL, Op: "matches", Value: "("}} {
		if w.validate() == nil {
			t.Errorf("when %+v should be rejected", w)
		}
	}
}
