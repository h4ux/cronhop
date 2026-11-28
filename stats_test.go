package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestComputeStats(t *testing.T) {
	now := time.Now()
	at := func(h int) time.Time { return now.Add(-time.Duration(h) * time.Hour) }
	runs := []Run{
		{Job: "a", Start: at(40 * 24), End: at(40 * 24), OK: false},               // older than 30 days: not counted
		{Job: "a", Start: at(10 * 24), End: at(10 * 24), OK: false},               // 30d only
		{Job: "a", Start: at(3 * 24), End: at(3 * 24).Add(time.Second), OK: true}, // 7d and 30d
		{Job: "a", Start: at(5), End: at(5).Add(2 * time.Second), OK: true},
		{Job: "a", Start: at(4), End: at(4), OK: false},
		{Job: "a", Start: at(3), End: at(3), OK: true, Skipped: true}, // not for or against uptime
		{Job: "b", Start: at(1), End: at(1), OK: false},               // another job
	}
	st := computeStats(runs, "a", now)
	want := map[string]float64{"24h": 50, "7d": 66.67, "30d": 50}
	for k, v := range want {
		if st.Uptime[k] == nil || *st.Uptime[k] != v {
			t.Errorf("uptime %s = %v, want %v", k, st.Uptime[k], v)
		}
	}
	if st.Runs != 5 || st.OK != 2 || st.Failed != 2 || st.Skipped != 1 || len(st.Bars) != 6 {
		t.Fatalf("counts: %+v", st)
	}
	if st.AvgMs != 750 || st.LastOK == nil || !st.LastOK.Equal(at(5)) || st.LastFail == nil || !st.LastFail.Equal(at(4)) {
		t.Fatalf("avg/last: %d %v %v", st.AvgMs, st.LastOK, st.LastFail)
	}
	if empty := computeStats(nil, "a", now); empty.Uptime["24h"] != nil || len(empty.Bars) != 0 {
		t.Fatal("no runs should mean no uptime figure")
	}
}

func TestPruneHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir := filepath.Join(stateDir(), "logs", "a")
	os.MkdirAll(dir, 0o700)
	now := time.Now()
	for i, age := range []int{40, 20, 1} { // days
		start := now.AddDate(0, 0, -age)
		log := filepath.Join(dir, start.Format("20060102-150405.000")+".log")
		os.WriteFile(log, []byte(strings.Repeat("x", 300<<10)), 0o600) // 300 KB each
		os.Chtimes(log, start, start)
		appendRun(Run{Job: "a", Start: start, End: start, OK: i%2 == 0, Log: log})
	}
	// a run whose output file has a recent date (copied, restored) still loses its output with the run
	os.Chtimes(filepath.Join(dir, now.AddDate(0, 0, -40).Format("20060102-150405.000")+".log"), now, now)
	// by age: the 40-day-old run and its output go
	n, err := pruneHistory(30, 0)
	if err != nil || n != 2 {
		t.Fatalf("age prune removed %d (%v)", n, err)
	}
	runs, _ := readRuns()
	if len(runs) != 2 || historyStats().Logs != 2 {
		t.Fatalf("after age prune: %d runs, %+v", len(runs), historyStats())
	}
	// by size: 1 MB limit with 600 KB of logs fits; nothing goes
	if n, _ := pruneHistory(0, 1); n != 0 {
		t.Fatalf("size prune under the limit removed %d", n)
	}
	// add more output so it's over 1 MB: oldest outputs go first, runs stay
	big := filepath.Join(dir, now.Format("20060102-150405.000")+"-2.log")
	os.WriteFile(big, []byte(strings.Repeat("y", 600<<10)), 0o600)
	pruneHistory(0, 1)
	u := historyStats()
	if u.Bytes > 1<<20 || u.Runs != 2 {
		t.Fatalf("after size prune: %+v", u)
	}
	if _, err := os.Stat(big); err != nil {
		t.Fatal("the newest output should be kept")
	}
	// limits come from the config, with defaults
	path := writeConfig(t, "history_days = 7\nhistory_mb = 0\n")
	if d, mb := historyLimits(path); d != 7 || mb != 0 {
		t.Fatalf("limits %d %d", d, mb)
	}
	if d, mb := historyLimits(writeConfig(t, "")); d != defaultHistoryDays || mb != defaultHistoryMB {
		t.Fatalf("defaults %d %d", d, mb)
	}
}
