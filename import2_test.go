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
		{"older_than", "2d", ms, true, true},  // unix milliseconds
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
	if j.Name != "sync-2" || j.When == nil || j.When.Op != "older_than" || j.Headers["Authorization"] != "Bearer x" ||
		j.When.Headers["Authorization"] != "Bearer x" || j.Timeout != time.Minute || j.Paused {
		t.Fatalf("imported job lost settings: %+v when=%+v", j, j.When)
	}
	// crontab lines still work
	jobs, warns := parseImport([]byte("0 3 * * * /opt/b.sh\n"), "local", map[string]bool{})
	if len(jobs) != 1 || len(warns) != 0 {
		t.Fatalf("crontab import: %v %v", jobs, warns)
	}
}
