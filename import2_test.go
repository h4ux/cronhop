package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestAgeConditions(t *testing.T) {
	old := time.Now().Add(-30 * time.Hour).UTC().Format(time.RFC3339Nano)
	fresh := time.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	ms := strconv.FormatInt(time.Now().Add(-3*24*time.Hour).UnixMilli(), 10)
	cases := []struct {
		op, value, field string
		found, want      bool
	}{
		{"older_than", "24h", old, true, true},
		{"older_than", "24h", fresh, true, false},
		{"newer_than", "24h", fresh, true, true},
		{"older_than", "2d", ms, true, true},   // unix milliseconds
		{"older_than", "24h", "", false, true}, // never synced: run
		{"newer_than", "24h", "", false, false},
		{"older_than", "24h", "not a date", true, false},
	}
	for _, c := range cases {
		w := &When{Target: "https://x", Path: "status.last.finished_at", Op: c.op, Value: c.value}
		if err := w.validate(); err != nil {
			t.Fatal(err)
		}
		if got, why := w.compare(c.field, c.found); got != c.want {
			t.Errorf("%s %s with %q: got %v (%s)", c.op, c.value, c.field, got, why)
		}
	}
	if (&When{Target: "https://x", Path: "a", Op: "older_than", Value: "soon"}).validate() == nil {
		t.Error("bad age accepted")
	}
}

func TestImportJobsFile(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := writeConfig(t, "[[job]]\nname=\"sync\"\nschedule=\"@daily\"\ncommand=\"x\"\n")
	file := filepath.Join(t.TempDir(), "jobs.toml")
	os.WriteFile(file, []byte(`
[[job]]
name = "sync"
schedule = "5 * * * *"
target = "https://api.example.com/sync?mode=full"
timeout = "1m"
[job.headers]
Authorization = "Bearer x"
[job.when]
target = "https://api.example.com/sync?status"
path = "status.last.finished_at"
op = "older_than"
value = "24h"
[job.when.headers]
Authorization = "Bearer x"

[[job]]
name = "broken"
schedule = "nope"
command = "x"
`), 0o600)
	if err := importCmd(path, file, ""); err != nil {
		t.Fatal(err)
	}
	jobs, err := loadConfig(path)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("after import: %v %d", err, len(jobs))
	}
	j := jobs[1]
	// the token in the file went to the secret store, not the config
	if v, _ := getSecret("EXAMPLE_COM_TOKEN"); v != "x" {
		t.Fatalf("secret %q", v)
	}
	if j.Name != "sync-2" || j.When == nil || j.When.Op != "older_than" || j.Headers["Authorization"] != "Bearer {{secret.EXAMPLE_COM_TOKEN}}" ||
		j.When.Headers["Authorization"] != "Bearer {{secret.EXAMPLE_COM_TOKEN}}" || j.Timeout != time.Minute || j.Paused {
		t.Fatalf("imported job lost settings: %+v when=%+v", j, j.When)
	}
	// crontab lines still work
	jobs, warns := parseImport([]byte("0 3 * * * /opt/b.sh\n"), "local", map[string]bool{})
	if len(jobs) != 1 || len(warns) != 0 {
		t.Fatalf("crontab import: %v %v", jobs, warns)
	}
}

func TestTodayConditions(t *testing.T) {
	nicosia, _ := time.LoadLocation("Asia/Nicosia")
	today := time.Now().In(nicosia).Format("2006-01-02")
	tomorrow := time.Now().In(nicosia).AddDate(0, 0, 1).Format("2006-01-02")
	nowRFC := time.Now().UTC().Format(time.RFC3339Nano)
	cases := []struct {
		op, field   string
		found, want bool
	}{
		{"is_today", today, true, true},
		{"is_today", tomorrow, true, false},
		{"is_today", nowRFC, true, true}, // a timestamp, read in the job's timezone
		{"is_today", "", false, false},   // no match listed
		{"not_today", tomorrow, true, true},
		{"not_today", "", false, true},
	}
	for _, c := range cases {
		j := &Job{Name: "t", Schedule: "@hourly", Command: "true", Timezone: "Asia/Nicosia",
			When: &When{Target: "https://x", Path: "matches.0.date", Op: c.op}}
		if err := j.validate(); err != nil {
			t.Fatal(err)
		}
		if got, why := j.When.compare(c.field, c.found); got != c.want {
			t.Errorf("%s %q: got %v (%s)", c.op, c.field, got, why)
		}
	}
}
